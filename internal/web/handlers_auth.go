package web

import (
	"context"
	"net/http"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	"imap-sync/internal/i18n"
	"imap-sync/internal/store"

	"github.com/gin-gonic/gin"
)

type loginRequest struct {
	Username  string `json:"username" form:"username"`
	Password  string `json:"password" form:"password"`
	CSRFToken string `json:"csrf_token" form:"csrf_token"`
}

type changePasswordRequest struct {
	CurrentPassword string `json:"current_password" form:"current_password"`
	NewPassword     string `json:"new_password" form:"new_password"`
	ConfirmPassword string `json:"confirm_password" form:"confirm_password"`
}

func (s *Server) handleHealth(ctx *gin.Context) {
	dbStatus := "healthy"
	httpStatus := http.StatusOK
	status := "healthy"

	pingCtx, cancel := context.WithTimeout(ctx.Request.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.DB().PingContext(pingCtx); err != nil {
		dbStatus = "unhealthy"
		status = "unhealthy"
		httpStatus = http.StatusServiceUnavailable
	}

	_, imapsyncErr := exec.LookPath("imapsync")
	ctx.JSON(httpStatus, gin.H{
		"status":             status,
		"version":            s.version,
		"db_status":          dbStatus,
		"uptime":             formatUptime(time.Since(s.startTime)),
		"imapsync_available": imapsyncErr == nil,
	})
}

func (s *Server) handleLogin(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	var req loginRequest
	if err := ctx.ShouldBind(&req); err != nil {
		s.loginErrorResponse(ctx, http.StatusBadRequest, lang, i18n.T(lang, "login.invalid_credentials"))
		return
	}

	providedCSRF := strings.TrimSpace(ctx.GetHeader("X-CSRF-Token"))
	if providedCSRF == "" {
		providedCSRF = strings.TrimSpace(req.CSRFToken)
	}
	cookieCSRF, _ := ctx.Cookie(csrfCookieName)
	if !constantTimeEqual(cookieCSRF, providedCSRF) {
		s.loginErrorResponse(ctx, http.StatusForbidden, lang, i18n.T(lang, "login.csrf_error"))
		return
	}

	username := strings.TrimSpace(req.Username)
	auditUser := username
	if utf8.RuneCountInString(auditUser) > 64 {
		auditUser = string([]rune(auditUser)[:64])
	}
	clientIP := ctx.ClientIP()

	if !s.limiter.Allow(clientIP, username) {
		_ = s.store.AddAudit(ctx.Request.Context(), auditUser, "login_rate_limited", "Too many login attempts", clientIP)
		s.loginErrorResponse(ctx, http.StatusTooManyRequests, lang, i18n.T(lang, "login.rate_limited"))
		return
	}

	ok, err := s.store.AuthenticateUser(ctx.Request.Context(), username, req.Password)
	if err != nil || !ok {
		_ = s.store.AddAudit(ctx.Request.Context(), auditUser, "login_failed", "Authentication failed", clientIP)
		s.loginErrorResponse(ctx, http.StatusUnauthorized, lang, i18n.T(lang, "login.invalid_credentials"))
		return
	}

	rawToken, _, _, err := s.store.CreateSession(ctx.Request.Context(), username, clientIP, ctx.Request.UserAgent())
	if err != nil {
		s.loginErrorResponse(ctx, http.StatusInternalServerError, lang, "Failed to create session")
		return
	}

	_ = s.store.AddAudit(ctx.Request.Context(), username, "login_success", "Administrator signed in", clientIP)

	secure := isSecureRequest(ctx, s.trustedProxies)
	setAppCookie(ctx, sessionCookieName, rawToken, int(store.SessionAbsoluteTTL.Seconds()), true, secure)
	setAppCookie(ctx, csrfCookieName, "", -1, true, secure)

	if wantsJSON(ctx) {
		ctx.JSON(http.StatusOK, gin.H{"redirect": "/"})
		return
	}
	ctx.Redirect(http.StatusSeeOther, "/")
}

func (s *Server) loginErrorResponse(ctx *gin.Context, status int, lang, errMsg string) {
	if wantsJSON(ctx) {
		ctx.JSON(status, gin.H{"error": errMsg})
		return
	}
	csrfTok := s.ensureDoubleSubmitCSRF(ctx)
	data := s.buildLoginPageData(ctx, lang, csrfTok, errMsg)
	ctx.HTML(status, "login.html", data)
}

func (s *Server) handleLogout(ctx *gin.Context) {
	sess := getSessionInfo(ctx)
	if sess != nil {
		_ = s.store.TerminateSession(ctx.Request.Context(), sess.ID)
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "logout", "Administrator signed out", ctx.ClientIP())
	}

	secure := isSecureRequest(ctx, s.trustedProxies)
	setAppCookie(ctx, sessionCookieName, "", -1, true, secure)

	if wantsJSON(ctx) {
		ctx.JSON(http.StatusOK, gin.H{"redirect": "/login"})
		return
	}
	ctx.Redirect(http.StatusSeeOther, "/login")
}

func (s *Server) handleChangePassword(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	sess := getSessionInfo(ctx)
	if sess == nil {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	var req changePasswordRequest
	if err := ctx.ShouldBind(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": i18n.T(lang, "index.missing_field")})
		return
	}

	if req.ConfirmPassword != "" && req.NewPassword != req.ConfirmPassword {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": i18n.T(lang, "admin.password_mismatch")})
		return
	}
	if utf8.RuneCountInString(req.NewPassword) < 8 {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": i18n.T(lang, "admin.password_too_short")})
		return
	}
	if len([]byte(req.NewPassword)) > 72 {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": i18n.T(lang, "admin.password_too_long")})
		return
	}

	ok, err := s.store.AuthenticateUser(ctx.Request.Context(), sess.User, req.CurrentPassword)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "failed to verify current password"})
		return
	}
	if !ok {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": i18n.T(lang, "admin.password_wrong_current")})
		return
	}

	if err := s.store.UpdateUserPassword(ctx.Request.Context(), sess.User, req.NewPassword); err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if err := s.store.TerminateOtherSessions(ctx.Request.Context(), sess.User, sess.ID); err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	newToken, newCSRF, _, err := s.store.RotateSession(ctx.Request.Context(), sess.ID)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "password_changed", "Administrator password updated and other sessions revoked", ctx.ClientIP())

	secure := isSecureRequest(ctx, s.trustedProxies)
	setAppCookie(ctx, sessionCookieName, newToken, int(store.SessionAbsoluteTTL.Seconds()), true, secure)

	ctx.JSON(http.StatusOK, gin.H{
		"ok":         true,
		"csrf_token": newCSRF,
		"message":    i18n.T(lang, "admin.password_changed"),
	})
}

func formatUptime(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	minutes := int(d.Minutes()) % 60

	if days > 0 {
		return strings.TrimSpace(formatInt(days) + "d " + formatInt(hours) + "h " + formatInt(minutes) + "m")
	}
	if hours > 0 {
		return strings.TrimSpace(formatInt(hours) + "h " + formatInt(minutes) + "m")
	}
	return formatInt(minutes) + "m"
}

func formatInt(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
