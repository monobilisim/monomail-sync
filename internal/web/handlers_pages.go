package web

import (
	"net/http"
	"strings"

	"imap-sync/config"
	"imap-sync/internal/i18n"
	"imap-sync/internal/model"

	"github.com/gin-gonic/gin"
)

type PageData struct {
	Lang             string
	T                map[string]string
	Sections         map[string]map[string]string
	CSRFToken        string
	ActiveDomain     *model.Domain
	Domains          []model.Domain
	Providers        []model.ProviderPreset
	IsDefaultAdmin   bool
	CurrentPath      string
	Username         string
	Version          string
	SetupPlaceholder bool
	Error            string
}

type languageRequest struct {
	Lang      string `json:"lang" form:"lang"`
	CSRFToken string `json:"csrf_token" form:"csrf_token"`
}

func (s *Server) resolveLang(ctx *gin.Context) string {
	if q := strings.ToLower(strings.TrimSpace(ctx.Query("lang"))); q == "tr" || q == "en" {
		return q
	}
	if c, err := ctx.Cookie(langCookieName); err == nil {
		c = strings.ToLower(strings.TrimSpace(c))
		if c == "tr" || c == "en" {
			return c
		}
	}
	return i18n.NormalizeLang(config.Conf.Language)
}

func (s *Server) ensureDoubleSubmitCSRF(ctx *gin.Context) string {
	if existing, err := ctx.Cookie(csrfCookieName); err == nil && strings.TrimSpace(existing) != "" {
		return existing
	}
	tok, err := generateCSRFToken()
	if err != nil {
		return ""
	}
	setAppCookie(ctx, csrfCookieName, tok, 3600, true, isSecureRequest(ctx, s.trustedProxies))
	return tok
}

func (s *Server) buildLoginPageData(ctx *gin.Context, lang, csrfTok, errMsg string) PageData {
	adminName := strings.TrimSpace(config.Conf.DatabaseInfo.AdminName)
	if adminName == "" {
		adminName = "admin"
	}
	return PageData{
		Lang:           lang,
		T:              i18n.Map(lang),
		Sections:       i18n.Sections(lang),
		CSRFToken:      csrfTok,
		IsDefaultAdmin: s.store.IsDefaultAdminActive(ctx.Request.Context(), adminName),
		CurrentPath:    "/login",
		Version:        s.version,
		Error:          errMsg,
	}
}

func (s *Server) buildAuthPageData(ctx *gin.Context, currentPath string) PageData {
	lang := s.resolveLang(ctx)
	sess := getSessionInfo(ctx)
	username := ""
	if sess != nil {
		username = sess.User
	}

	domains, _ := s.store.ListDomains(ctx.Request.Context())
	activeDomain, _ := s.store.GetActiveDomain(ctx.Request.Context())
	if domains == nil {
		domains = []model.Domain{}
	}

	placeholder := false
	if activeDomain != nil {
		if strings.EqualFold(activeDomain.SourceServer, "imap.example.com") ||
			strings.EqualFold(activeDomain.DestServer, "imap.example.com") {
			placeholder = true
		}
	}

	return PageData{
		Lang:             lang,
		T:                i18n.Map(lang),
		Sections:         i18n.Sections(lang),
		CSRFToken:        getSessionCSRF(ctx),
		ActiveDomain:     activeDomain,
		Domains:          domains,
		Providers:        model.Providers,
		IsDefaultAdmin:   s.store.IsDefaultAdminActive(ctx.Request.Context(), username),
		CurrentPath:      currentPath,
		Username:         username,
		Version:          s.version,
		SetupPlaceholder: placeholder,
	}
}

func (s *Server) handleLoginPage(ctx *gin.Context) {
	if rawToken, err := ctx.Cookie(sessionCookieName); err == nil && strings.TrimSpace(rawToken) != "" {
		if sess, _, err := s.store.ValidateAndTouchSession(ctx.Request.Context(), rawToken); err == nil && sess != nil {
			ctx.Redirect(http.StatusSeeOther, "/")
			return
		}
	}

	lang := s.resolveLang(ctx)
	if q := strings.ToLower(strings.TrimSpace(ctx.Query("lang"))); q == "tr" || q == "en" {
		setAppCookie(ctx, langCookieName, q, 365*24*3600, true, isSecureRequest(ctx, s.trustedProxies))
	}
	csrfTok := s.ensureDoubleSubmitCSRF(ctx)
	ctx.HTML(http.StatusOK, "login.html", s.buildLoginPageData(ctx, lang, csrfTok, ""))
}

func (s *Server) handleIndexPage(ctx *gin.Context) {
	ctx.HTML(http.StatusOK, "index.html", s.buildAuthPageData(ctx, "/"))
}

func (s *Server) handleDomainsPage(ctx *gin.Context) {
	ctx.HTML(http.StatusOK, "domains.html", s.buildAuthPageData(ctx, "/domains"))
}

func (s *Server) handleAdminPage(ctx *gin.Context) {
	ctx.HTML(http.StatusOK, "admin.html", s.buildAuthPageData(ctx, "/admin"))
}

func (s *Server) handleGetI18n(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	ctx.JSON(http.StatusOK, gin.H{
		"lang":     lang,
		"strings":  i18n.Map(lang),
		"sections": i18n.Sections(lang),
	})
}

func (s *Server) handleSetLanguage(ctx *gin.Context) {
	var req languageRequest
	if err := ctx.ShouldBind(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}

	providedCSRF := strings.TrimSpace(ctx.GetHeader("X-CSRF-Token"))
	if providedCSRF == "" {
		providedCSRF = strings.TrimSpace(req.CSRFToken)
	}

	// Authenticate CSRF against active session if present, else double-submit CSRF cookie.
	csrfOK := false
	if rawToken, err := ctx.Cookie(sessionCookieName); err == nil && strings.TrimSpace(rawToken) != "" {
		if _, sessCSRF, valErr := s.store.ValidateAndTouchSession(ctx.Request.Context(), rawToken); valErr == nil {
			csrfOK = constantTimeEqual(sessCSRF, providedCSRF)
		}
	}
	if !csrfOK {
		if cookieCSRF, err := ctx.Cookie(csrfCookieName); err == nil {
			csrfOK = constantTimeEqual(cookieCSRF, providedCSRF)
		}
	}
	if !csrfOK {
		lang := s.resolveLang(ctx)
		ctx.JSON(http.StatusForbidden, gin.H{"error": i18n.T(lang, "login.csrf_error")})
		return
	}

	normLang := i18n.NormalizeLang(req.Lang)
	setAppCookie(ctx, langCookieName, normLang, 365*24*3600, true, isSecureRequest(ctx, s.trustedProxies))

	ctx.JSON(http.StatusOK, gin.H{
		"ok":   true,
		"lang": normLang,
	})
}
