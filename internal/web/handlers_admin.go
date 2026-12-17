package web

import (
	"context"
	"errors"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"imap-sync/internal/crypto"
	"imap-sync/internal/model"
	"imap-sync/internal/store"

	"github.com/gin-gonic/gin"
)

type systemInfoResponse struct {
	model.SystemInfo
	GoVersion     string `json:"go_version"`
	OS            string `json:"os"`
	Arch          string `json:"arch"`
	ActiveWorkers int    `json:"active_workers"`
}

func (s *Server) handleGetStats(ctx *gin.Context) {
	var domainID *int64
	if rawDom := strings.TrimSpace(ctx.Query("domain_id")); rawDom != "" && !strings.EqualFold(rawDom, "all") {
		if id, err := parsePositiveID(rawDom); err == nil {
			domainID = &id
		}
	}

	stats, err := s.store.GetDashboardStats(ctx.Request.Context(), domainID)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ctx.JSON(http.StatusOK, stats)
}

func (s *Server) handleGetSettings(ctx *gin.Context) {
	sc, err := s.store.GetSettingsCompat(ctx.Request.Context())
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ctx.JSON(http.StatusOK, sc)
}

func (s *Server) handleUpdateSettings(ctx *gin.Context) {
	var sc model.SettingsCompat
	if err := ctx.ShouldBindJSON(&sc); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if strings.ContainsAny(sc.SourceServer+sc.SourceAccountPrefix+sc.DestinationServer+sc.DestinationAccountPrefix, "\r\n\x00") {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "control characters are not allowed"})
		return
	}

	if err := s.store.UpdateSettingsCompat(ctx.Request.Context(), &sc); err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if sess := getSessionInfo(ctx); sess != nil {
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "settings_updated", "Updated active domain settings via legacy endpoint", ctx.ClientIP())
	}
	ctx.JSON(http.StatusOK, gin.H{"ok": true})
}

func (s *Server) handleGetSystemInfo(ctx *gin.Context) {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	imapsyncAvail, imapsyncVer := detectImapsyncVersion(ctx.Request.Context())
	activeWorkers := 0
	if res, err := s.store.ListTasks(ctx.Request.Context(), model.TaskFilter{
		Status:   string(model.TaskStatusInProgress),
		Page:     1,
		PageSize: 1,
	}); err == nil && res != nil {
		activeWorkers = res.Total
	}

	username := ""
	if sess := getSessionInfo(ctx); sess != nil {
		username = sess.User
	}

	resp := systemInfoResponse{
		SystemInfo: model.SystemInfo{
			Version:              s.version,
			Uptime:               formatUptime(time.Since(s.startTime)),
			Goroutines:           runtime.NumGoroutine(),
			MemoryAllocMB:        mem.Alloc / 1024 / 1024,
			MemoryTotalMB:        mem.TotalAlloc / 1024 / 1024,
			MemorySysMB:          mem.Sys / 1024 / 1024,
			NumCPU:               runtime.NumCPU(),
			ImapsyncAvailable:    imapsyncAvail,
			ImapsyncVersion:      imapsyncVer,
			EncryptionConfigured: crypto.IsEncryptionConfigured(),
			DefaultAdminActive:   s.store.IsDefaultAdminActive(ctx.Request.Context(), username),
		},
		GoVersion:     runtime.Version(),
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		ActiveWorkers: activeWorkers,
	}
	ctx.JSON(http.StatusOK, resp)
}

func detectImapsyncVersion(ctx context.Context) (bool, string) {
	path, err := exec.LookPath("imapsync")
	if err != nil || path == "" {
		return false, ""
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, path, "--version").CombinedOutput()
	if err != nil {
		return true, ""
	}
	ver := strings.TrimSpace(string(out))
	if idx := strings.IndexByte(ver, '\n'); idx >= 0 {
		ver = strings.TrimSpace(ver[:idx])
	}
	return true, ver
}

func (s *Server) handleGetAudit(ctx *gin.Context) {
	limit := 100
	if raw := strings.TrimSpace(ctx.Query("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}

	entries, err := s.store.ListAudit(ctx.Request.Context(), limit)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ctx.JSON(http.StatusOK, gin.H{"entries": entries})
}

func (s *Server) handleListSessions(ctx *gin.Context) {
	var currentID int64
	if sess := getSessionInfo(ctx); sess != nil {
		currentID = sess.ID
	}

	sessions, err := s.store.ListSessions(ctx.Request.Context(), currentID)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ctx.JSON(http.StatusOK, gin.H{"sessions": sessions})
}

func (s *Server) handleTerminateSession(ctx *gin.Context) {
	id, err := parsePositiveID(ctx.Param("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "invalid session id"})
		return
	}

	if err := s.store.TerminateSession(ctx.Request.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ctx.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
			return
		}
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if sess := getSessionInfo(ctx); sess != nil {
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "session_terminated", "Terminated session #"+strconv.FormatInt(id, 10), ctx.ClientIP())
	}
	ctx.JSON(http.StatusOK, gin.H{"ok": true})
}

func (s *Server) handleTerminateAllSessions(ctx *gin.Context) {
	includeCurrent := strings.EqualFold(ctx.Query("include_current"), "true") || ctx.Query("include_current") == "1"
	var body struct {
		IncludeCurrent bool `json:"include_current"`
	}
	if ctx.Request.ContentLength > 0 {
		if err := ctx.ShouldBindJSON(&body); err == nil && body.IncludeCurrent {
			includeCurrent = true
		}
	}

	sess := getSessionInfo(ctx)
	var err error
	if includeCurrent || sess == nil {
		err = s.store.TerminateAllSessions(ctx.Request.Context())
	} else {
		err = s.store.TerminateOtherSessions(ctx.Request.Context(), sess.User, sess.ID)
	}
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if sess != nil {
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "sessions_terminated_all", "Revoked active sessions", ctx.ClientIP())
	}
	ctx.JSON(http.StatusOK, gin.H{"ok": true})
}
