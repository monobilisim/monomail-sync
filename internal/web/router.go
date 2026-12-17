package web

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"imap-sync/config"
	"imap-sync/internal/i18n"
	"imap-sync/internal/imap"
	"imap-sync/internal/model"
	"imap-sync/internal/store"
	"imap-sync/internal/syncer"
	"imap-sync/logger"

	"github.com/gin-gonic/gin"
)

const (
	sessionCookieName = "mms_session"
	csrfCookieName    = "mms_csrf"
	langCookieName    = "mms_lang"

	ctxSessionKey = "mms_session_info"
	ctxCSRFKey    = "mms_session_csrf"

	defaultVersion   = "2.0.0"
	defaultCSPHeader = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'"
)

type Options struct {
	TemplateFS     fs.FS
	StaticFS       fs.FS
	Favicon        []byte
	Store          *store.Store
	Manager        *syncer.Manager
	Validator      imap.Validator
	LogDir         string
	TrustedProxies []string
	RateLimit      config.RateLimitConfig
	Version        string
}

type Server struct {
	store          *store.Store
	manager        *syncer.Manager
	validator      imap.Validator
	logDir         string
	trustedProxies []string
	limiter        *LoginRateLimiter
	version        string
	startTime      time.Time
}

func NewRouter(opts Options) (*gin.Engine, error) {
	if opts.Store == nil {
		return nil, errors.New("web router: Store is required")
	}
	if opts.TemplateFS == nil {
		return nil, errors.New("web router: TemplateFS is required")
	}

	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = defaultVersion
	}
	logDir := strings.TrimSpace(opts.LogDir)
	if logDir == "" {
		logDir = syncer.DefaultLogDir
	}
	validator := opts.Validator
	if validator == nil {
		validator = imap.NewValidator()
	}

	tmpl, err := template.New("").Funcs(templateFuncs()).ParseFS(opts.TemplateFS, "*.html")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}

	srv := &Server{
		store:          opts.Store,
		manager:        opts.Manager,
		validator:      validator,
		logDir:         logDir,
		trustedProxies: opts.TrustedProxies,
		limiter:        NewLoginRateLimiter(opts.RateLimit),
		version:        version,
		startTime:      time.Now(),
	}

	router := gin.New()
	if err := router.SetTrustedProxies(opts.TrustedProxies); err != nil {
		return nil, fmt.Errorf("set trusted proxies: %w", err)
	}
	router.SetHTMLTemplate(tmpl)
	router.Use(gin.Recovery(), structuredLoggerMiddleware(), securityHeadersMiddleware(), maxBodySizeMiddleware(4<<20))

	if opts.StaticFS != nil {
		fileServer := http.StripPrefix("/static/", http.FileServer(http.FS(opts.StaticFS)))
		router.Match([]string{http.MethodGet, http.MethodHead}, "/static/*filepath", gin.WrapH(fileServer))
	}

	router.GET("/favicon.ico", func(ctx *gin.Context) {
		if len(opts.Favicon) == 0 {
			ctx.Status(http.StatusNotFound)
			return
		}
		ctx.Data(http.StatusOK, "image/x-icon", opts.Favicon)
	})

	router.GET("/health", srv.handleHealth)
	router.GET("/login", srv.handleLoginPage)
	router.POST("/auth/login", srv.handleLogin)
	router.GET("/api/i18n", srv.handleGetI18n)
	router.POST("/api/language", srv.handleSetLanguage)

	pages := router.Group("/")
	pages.Use(srv.requireSession(true))
	pages.GET("/", srv.handleIndexPage)
	pages.GET("/domains", srv.handleDomainsPage)
	pages.GET("/admin", srv.handleAdminPage)

	authMut := router.Group("/auth")
	authMut.Use(srv.requireSession(false), srv.requireSessionCSRF())
	authMut.POST("/logout", srv.handleLogout)
	authMut.POST("/password", srv.handleChangePassword)

	api := router.Group("/api")
	api.Use(srv.requireSession(false))

	api.GET("/domains", srv.handleListDomains)
	api.GET("/tasks", srv.handleListTasks)
	api.GET("/tasks/:id/log", srv.handleGetTaskLog)
	api.GET("/task/progress", srv.handleGetTaskProgress)
	api.GET("/bulk/jobs", srv.handleListBulkJobs)
	api.GET("/bulk/status", srv.handleBulkStatus)
	api.GET("/events", srv.handleSSEEvents)
	api.GET("/stats", srv.handleGetStats)
	api.GET("/settings", srv.handleGetSettings)
	api.GET("/system", srv.handleGetSystemInfo)
	api.GET("/audit", srv.handleGetAudit)
	api.GET("/sessions", srv.handleListSessions)

	apiMut := api.Group("")
	apiMut.Use(srv.requireSessionCSRF())
	apiMut.POST("/domains", srv.handleCreateDomain)
	apiMut.PUT("/domains/:id", srv.handleUpdateDomain)
	apiMut.DELETE("/domains/:id", srv.handleDeleteDomain)
	apiMut.POST("/domains/:id/activate", srv.handleActivateDomain)
	apiMut.POST("/domains/:id/test", srv.handleTestDomain)

	apiMut.POST("/validate/step", srv.handleValidateStep)
	apiMut.POST("/validate/stats", srv.handleValidateStats)

	apiMut.POST("/tasks", srv.handleCreateTask)
	apiMut.POST("/tasks/:id/cancel", srv.handleCancelTask)
	apiMut.POST("/tasks/:id/retry", srv.handleRetryTask)
	apiMut.DELETE("/tasks/:id", srv.handleDeleteTask)
	apiMut.POST("/tasks/bulk", srv.handleBulkTaskAction)

	apiMut.POST("/bulk/preview", srv.handleBulkPreview)
	apiMut.POST("/bulk/validate", srv.handleBulkValidate)
	apiMut.POST("/bulk", srv.handleBulkStart)

	apiMut.PUT("/settings", srv.handleUpdateSettings)
	apiMut.POST("/sessions/:id/terminate", srv.handleTerminateSession)
	apiMut.POST("/sessions/terminate-all", srv.handleTerminateAllSessions)

	return router, nil
}

func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"t": func(dict map[string]string, key string) string {
			if dict == nil {
				return key
			}
			if val, ok := dict[key]; ok {
				return val
			}
			return key
		},
		"add": func(a, b int) int { return a + b },
		"sub": func(a, b int) int { return a - b },
		"formatTime": func(ts int64) string {
			if ts <= 0 {
				return "-"
			}
			return time.Unix(ts, 0).Local().Format("2006-01-02 15:04:05")
		},
		"tlsLabel": func(dict map[string]string, mode model.TLSMode) string {
			key := "common.tls_mode_tls"
			switch mode {
			case model.TLSModeStartTLS:
				key = "common.tls_mode_starttls"
			case model.TLSModeNone:
				key = "common.tls_mode_none"
			case model.TLSModeEWS:
				key = "common.tls_mode_ews"
			}
			if dict != nil {
				if val, ok := dict[key]; ok {
					return val
				}
			}
			return string(mode)
		},
	}
}

func securityHeadersMiddleware() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		h := ctx.Writer.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Content-Security-Policy", defaultCSPHeader)
		ctx.Next()
	}
}

func structuredLoggerMiddleware() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		start := time.Now()
		path := ctx.Request.URL.Path
		method := ctx.Request.Method
		clientIP := ctx.ClientIP()

		ctx.Next()

		status := ctx.Writer.Status()
		latency := time.Since(start)
		if path == "/health" && status == http.StatusOK {
			return
		}
		logger.Log.Infof("http method=%s path=%s status=%d ip=%s latency=%s", method, path, status, clientIP, latency.Round(time.Millisecond))
	}
}

func (s *Server) requireSession(redirectOnFail bool) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		rawToken, err := ctx.Cookie(sessionCookieName)
		if err != nil || strings.TrimSpace(rawToken) == "" {
			s.rejectUnauthenticated(ctx, redirectOnFail)
			return
		}

		sess, csrfToken, err := s.store.ValidateAndTouchSession(ctx.Request.Context(), rawToken)
		if err != nil || sess == nil {
			s.rejectUnauthenticated(ctx, redirectOnFail)
			return
		}

		ctx.Set(ctxSessionKey, sess)
		ctx.Set(ctxCSRFKey, csrfToken)
		ctx.Next()
	}
}

func (s *Server) rejectUnauthenticated(ctx *gin.Context, redirectOnFail bool) {
	if redirectOnFail {
		ctx.Redirect(http.StatusSeeOther, "/login")
		ctx.Abort()
		return
	}
	ctx.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
}

func (s *Server) requireSessionCSRF() gin.HandlerFunc {
	return func(ctx *gin.Context) {
		expected := getSessionCSRF(ctx)
		provided := extractCSRFToken(ctx)
		if expected == "" || !constantTimeEqual(expected, provided) {
			lang := s.resolveLang(ctx)
			ctx.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": i18n.T(lang, "login.csrf_error")})
			return
		}
		ctx.Next()
	}
}

func getSessionInfo(ctx *gin.Context) *model.SessionInfo {
	v, ok := ctx.Get(ctxSessionKey)
	if !ok {
		return nil
	}
	sess, _ := v.(*model.SessionInfo)
	return sess
}

func getSessionCSRF(ctx *gin.Context) string {
	v, ok := ctx.Get(ctxCSRFKey)
	if !ok {
		return ""
	}
	tok, _ := v.(string)
	return tok
}

func extractCSRFToken(ctx *gin.Context) string {
	if tok := strings.TrimSpace(ctx.GetHeader("X-CSRF-Token")); tok != "" {
		return tok
	}
	ct := strings.ToLower(ctx.ContentType())
	if strings.Contains(ct, "application/x-www-form-urlencoded") || strings.Contains(ct, "multipart/form-data") {
		return strings.TrimSpace(ctx.PostForm("csrf_token"))
	}
	return ""
}

func constantTimeEqual(a, b string) bool {
	if a == "" || b == "" || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func generateCSRFToken() (string, error) {
	b := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func maxBodySizeMiddleware(limit int64) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		if ctx.Request.Body != nil {
			ctx.Request.Body = http.MaxBytesReader(ctx.Writer, ctx.Request.Body, limit)
		}
		ctx.Next()
	}
}

func isTrustedProxyPeer(remoteAddr string, trustedProxies []string) bool {
	if len(trustedProxies) == 0 || strings.TrimSpace(remoteAddr) == "" {
		return false
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	peerIP, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return false
	}
	peerIP = peerIP.Unmap()
	for _, entry := range trustedProxies {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if pfx, err := netip.ParsePrefix(entry); err == nil {
			if pfx.Contains(peerIP) {
				return true
			}
			continue
		}
		if ip, err := netip.ParseAddr(entry); err == nil {
			if ip.Unmap() == peerIP {
				return true
			}
		}
	}
	return false
}

func isSecureRequest(ctx *gin.Context, trustedProxies []string) bool {
	if ctx.Request.TLS != nil {
		return true
	}
	if isTrustedProxyPeer(ctx.Request.RemoteAddr, trustedProxies) && strings.EqualFold(ctx.GetHeader("X-Forwarded-Proto"), "https") {
		return true
	}
	return false
}

func setAppCookie(ctx *gin.Context, name, value string, maxAge int, httpOnly, secure bool) {
	http.SetCookie(ctx.Writer, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: httpOnly,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func wantsJSON(ctx *gin.Context) bool {
	accept := strings.ToLower(ctx.GetHeader("Accept"))
	ct := strings.ToLower(ctx.ContentType())
	return strings.Contains(accept, "application/json") || strings.Contains(ct, "application/json")
}
