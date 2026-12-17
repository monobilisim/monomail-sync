package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"imap-sync/config"
	"imap-sync/internal/crypto"
	"imap-sync/internal/imap"
	"imap-sync/internal/store"
	"imap-sync/internal/syncer"
	"imap-sync/internal/web"
	"imap-sync/logger"

	"github.com/gin-gonic/gin"
)

//go:embed templates static favicon.ico
var embeddedAssets embed.FS

var (
	configPath = flag.String("config", "/etc/monomail-sync.yml", "Path of the configuration file in YAML format")
	appVersion = "2.0.0"
)

func main() {
	flag.Parse()

	config.SetConfigPath(*configPath)
	config.ParseConfig()
	logger.SetupLogger()
	log := logger.Log

	if !crypto.IsEncryptionConfigured() {
		log.Warn("MONOMAIL_SYNC_ENCRYPTION_KEY is not configured (32-byte raw or base64 key required to encrypt task credentials)")
	}
	if config.IsDefaultAdminCredentials() {
		log.Warn("Default admin credentials (admin/admin) are configured; change the password in /admin or config file")
	}

	st, err := store.Open(config.Conf.DatabaseInfo.DatabasePath)
	if err != nil {
		log.Fatalf("Failed to open database: %v", err)
	}

	tmplFS, err := fs.Sub(embeddedAssets, "templates")
	if err != nil {
		_ = st.Close()
		log.Fatalf("Failed to load embedded templates: %v", err)
	}
	staticFS, err := fs.Sub(embeddedAssets, "static")
	if err != nil {
		_ = st.Close()
		log.Fatalf("Failed to load embedded static assets: %v", err)
	}
	faviconBytes, _ := embeddedAssets.ReadFile("favicon.ico")

	runner := syncer.NewImapsyncRunner(syncer.DefaultLogDir)
	notifier := syncer.NewSMTPNotifier()
	syncManager := syncer.NewManager(
		st,
		runner,
		config.Conf.Server.MaxConcurrentSyncs,
		syncer.DefaultLogDir,
		syncer.WithNotifier(notifier),
		syncer.WithLanguage(config.Conf.Language),
	)
	syncManager.Start()

	gin.SetMode(gin.ReleaseMode)
	router, err := web.NewRouter(web.Options{
		TemplateFS:     tmplFS,
		StaticFS:       staticFS,
		Favicon:        faviconBytes,
		Store:          st,
		Manager:        syncManager,
		Validator:      imap.NewValidator(),
		LogDir:         syncer.DefaultLogDir,
		TrustedProxies: config.Conf.TrustedProxies,
		RateLimit:      config.Conf.RateLimit,
		Version:        appVersion,
	})
	if err != nil {
		_ = syncManager.Shutdown(context.Background())
		_ = st.Close()
		log.Fatalf("Failed to initialize web router: %v", err)
	}

	httpSrv := &http.Server{
		Addr:              ":" + config.Conf.Port,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Duration(config.Conf.Server.ReadTimeoutSeconds) * time.Second,
		WriteTimeout:      time.Duration(config.Conf.Server.WriteTimeoutSeconds) * time.Second,
		IdleTimeout:       time.Duration(config.Conf.Server.IdleTimeoutSeconds) * time.Second,
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Infof("Monomail-Sync %s listening on :%s", appVersion, config.Conf.Port)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case srvErr := <-errCh:
		if srvErr != nil {
			log.Errorf("HTTP server error: %v", srvErr)
		}
	case <-sigCtx.Done():
		log.Info("Shutdown signal received, draining HTTP server and sync workers...")
	}

	syncManager.CloseSubscribers()

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Warnf("HTTP server shutdown error: %v", err)
	}
	cancelShutdown()

	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 15*time.Second)
	if err := syncManager.Shutdown(drainCtx); err != nil {
		log.Warnf("Sync manager drain error: %v", err)
	}
	cancelDrain()

	if err := st.Close(); err != nil {
		log.Warnf("Database close error: %v", err)
	}
	log.Info("Shutdown complete")
}
