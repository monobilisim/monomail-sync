package web

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"imap-sync/internal/dav"
	"imap-sync/internal/ews"
	"imap-sync/internal/i18n"
	"imap-sync/internal/imap"
	"imap-sync/internal/model"
	"imap-sync/internal/store"

	"github.com/gin-gonic/gin"
)

type domainTestRequest struct {
	SourceServer        string        `json:"source_server"`
	SourcePort          int           `json:"source_port"`
	SourceTLSMode       model.TLSMode `json:"source_tls_mode"`
	SourceSkipTLSVerify *bool         `json:"source_skip_tls_verify"`
	DestServer          string        `json:"dest_server"`
	DestPort            int           `json:"dest_port"`
	DestTLSMode         model.TLSMode `json:"dest_tls_mode"`
	DestSkipTLSVerify   *bool         `json:"dest_skip_tls_verify"`
	DestDAVURL          string        `json:"dest_dav_url"`
}

type davReachabilityResult struct {
	Reachable bool   `json:"reachable"`
	URL       string `json:"url,omitempty"`
	LatencyMs int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

func (s *Server) handleListDomains(ctx *gin.Context) {
	domains, err := s.store.ListDomains(ctx.Request.Context())
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	var activeID int64
	for _, d := range domains {
		if d.IsActive {
			activeID = d.ID
			break
		}
	}
	ctx.JSON(http.StatusOK, gin.H{
		"domains":          domains,
		"active_domain_id": activeID,
		"providers":        model.Providers,
	})
}

func (s *Server) handleCreateDomain(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	var req model.Domain
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if err := validateDomainPayload(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	created, err := s.store.CreateDomain(ctx.Request.Context(), &req)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrInvalidInput) {
			status = http.StatusBadRequest
		}
		ctx.JSON(status, gin.H{"error": err.Error()})
		return
	}

	if sess := getSessionInfo(ctx); sess != nil {
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "domain_created", "Created domain "+created.Name, ctx.ClientIP())
	}
	_ = lang
	ctx.JSON(http.StatusCreated, gin.H{"domain": created})
}

func (s *Server) handleUpdateDomain(ctx *gin.Context) {
	id, err := parsePositiveID(ctx.Param("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "invalid domain id"})
		return
	}

	var req model.Domain
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	req.ID = id

	if err := validateDomainPayload(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	updated, err := s.store.UpdateDomain(ctx.Request.Context(), &req)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			ctx.JSON(http.StatusNotFound, gin.H{"error": "domain not found"})
		case errors.Is(err, store.ErrInvalidInput):
			ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		default:
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		}
		return
	}

	if sess := getSessionInfo(ctx); sess != nil {
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "domain_updated", "Updated domain "+updated.Name, ctx.ClientIP())
	}
	ctx.JSON(http.StatusOK, gin.H{"domain": updated})
}

func (s *Server) handleDeleteDomain(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	id, err := parsePositiveID(ctx.Param("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "invalid domain id"})
		return
	}

	err = s.store.DeleteDomain(ctx.Request.Context(), id)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			ctx.JSON(http.StatusNotFound, gin.H{"error": "domain not found"})
		case errors.Is(err, store.ErrLastDomain):
			ctx.JSON(http.StatusConflict, gin.H{"error": i18n.T(lang, "domains.delete_last_error")})
		case errors.Is(err, store.ErrDomainHasActiveTasks):
			ctx.JSON(http.StatusConflict, gin.H{"error": i18n.T(lang, "domains.delete_active_tasks_error")})
		default:
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		}
		return
	}

	if sess := getSessionInfo(ctx); sess != nil {
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "domain_deleted", "Deleted domain id="+strconv.FormatInt(id, 10), ctx.ClientIP())
	}
	ctx.JSON(http.StatusOK, gin.H{"ok": true})
}

func (s *Server) handleActivateDomain(ctx *gin.Context) {
	id, err := parsePositiveID(ctx.Param("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "invalid domain id"})
		return
	}

	activated, err := s.store.ActivateDomain(ctx.Request.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ctx.JSON(http.StatusNotFound, gin.H{"error": "domain not found"})
			return
		}
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if sess := getSessionInfo(ctx); sess != nil {
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "domain_activated", "Activated domain "+activated.Name, ctx.ClientIP())
	}
	ctx.JSON(http.StatusOK, gin.H{"domain": activated})
}

func (s *Server) handleTestDomain(ctx *gin.Context) {
	id, err := parsePositiveID(ctx.Param("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "invalid domain id"})
		return
	}

	dom, err := s.store.GetDomain(ctx.Request.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ctx.JSON(http.StatusNotFound, gin.H{"error": "domain not found"})
			return
		}
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	var req domainTestRequest
	if ctx.Request.ContentLength > 0 {
		_ = ctx.ShouldBindJSON(&req)
	}

	srcServer := dom.SourceServer
	if strings.TrimSpace(req.SourceServer) != "" {
		srcServer = strings.TrimSpace(req.SourceServer)
	}
	srcPort := dom.SourcePort
	if req.SourcePort > 0 {
		srcPort = req.SourcePort
	}
	srcMode := dom.SourceTLSMode
	if req.SourceTLSMode.Valid() {
		srcMode = req.SourceTLSMode
	}
	srcSkip := dom.SourceSkipTLSVerify
	if req.SourceSkipTLSVerify != nil {
		srcSkip = *req.SourceSkipTLSVerify
	}

	dstServer := dom.DestServer
	if strings.TrimSpace(req.DestServer) != "" {
		dstServer = strings.TrimSpace(req.DestServer)
	}
	dstPort := dom.DestPort
	if req.DestPort > 0 {
		dstPort = req.DestPort
	}
	dstMode := dom.DestTLSMode
	if req.DestTLSMode.Valid() {
		dstMode = req.DestTLSMode
	}
	dstSkip := dom.DestSkipTLSVerify
	if req.DestSkipTLSVerify != nil {
		dstSkip = *req.DestSkipTLSVerify
	}
	dstDAVURL := dom.DestDAVURL
	if strings.TrimSpace(req.DestDAVURL) != "" {
		dstDAVURL = strings.TrimSpace(req.DestDAVURL)
	}
	testDAV := srcMode == model.TLSModeEWS || strings.TrimSpace(dstDAVURL) != ""

	probeCtx, cancel := context.WithTimeout(ctx.Request.Context(), 30*time.Second)
	defer cancel()

	var (
		srcRes imap.ReachabilityResult
		dstRes imap.ReachabilityResult
		davRes *davReachabilityResult
		wg     sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		srcRes = s.validator.TestReachability(probeCtx, srcServer, srcPort, srcMode, srcSkip)
	}()
	go func() {
		defer wg.Done()
		dstRes = s.validator.TestReachability(probeCtx, dstServer, dstPort, dstMode, dstSkip)
	}()
	if testDAV {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cleanDAVURL, vErr := store.ValidateDAVURL(dstDAVURL)
			if vErr != nil {
				davRes = &davReachabilityResult{
					Reachable: false,
					Error:     vErr.Error(),
				}
				return
			}
			cli, cErr := dav.NewClient(dav.Config{
				BaseURL:       cleanDAVURL,
				DestServer:    dstServer,
				SkipTLSVerify: dstSkip,
				Timeout:       15 * time.Second,
			})
			if cErr != nil {
				davRes = &davReachabilityResult{
					Reachable: false,
					Error:     cErr.Error(),
				}
				return
			}
			defer cli.Close()
			lat, rErr := cli.CheckReachability(probeCtx)
			res := &davReachabilityResult{
				Reachable: rErr == nil,
				URL:       cli.BaseURL(),
				LatencyMs: lat.Milliseconds(),
			}
			if rErr != nil {
				res.Error = rErr.Error()
			}
			davRes = res
		}()
	}
	wg.Wait()

	ok := srcRes.Reachable && dstRes.Reachable
	if strings.TrimSpace(dstDAVURL) != "" && davRes != nil && !davRes.Reachable {
		ok = false
	}
	resp := gin.H{
		"ok":          ok,
		"source":      srcRes,
		"destination": dstRes,
	}
	if davRes != nil {
		resp["dav"] = davRes
	}
	ctx.JSON(http.StatusOK, resp)
}

func validateDomainPayload(d *model.Domain) error {
	for _, field := range []string{
		d.Name, d.DisplayName, d.SourceProvider, d.SourceServer, d.SourceDomainSuffix,
		d.DestProvider, d.DestServer, d.DestDomainSuffix, d.DestDAVURL,
	} {
		if strings.ContainsAny(field, "\r\n\x00") {
			return errors.New("control characters are not allowed")
		}
	}
	if strings.TrimSpace(d.Name) == "" {
		return errors.New("domain name is required")
	}
	if d.SourcePort < 0 || d.SourcePort > 65535 {
		return errors.New("source port must be between 1 and 65535")
	}
	if d.DestPort < 0 || d.DestPort > 65535 {
		return errors.New("destination port must be between 1 and 65535")
	}
	if d.SourceTLSMode != "" && !d.SourceTLSMode.Valid() {
		return errors.New("invalid source_tls_mode")
	}
	if d.DestTLSMode != "" && (!d.DestTLSMode.Valid() || d.DestTLSMode == model.TLSModeEWS) {
		return errors.New("invalid dest_tls_mode")
	}
	srcSrv := strings.TrimSpace(d.SourceServer)
	if srcSrv == "" {
		return errors.New("source_server is required")
	}
	srcDefPort := model.DefaultPortForTLSMode(d.SourceTLSMode)
	if d.SourcePort > 0 {
		srcDefPort = d.SourcePort
	}
	if d.SourceTLSMode == model.TLSModeEWS {
		if _, err := ews.BuildEndpointURL(srcSrv, srcDefPort); err != nil {
			return err
		}
	} else if _, _, err := imap.ValidateServerAddress(srcSrv, srcDefPort); err != nil {
		return err
	}

	dstSrv := strings.TrimSpace(d.DestServer)
	if dstSrv == "" {
		return errors.New("dest_server is required")
	}
	dstDefPort := model.DefaultPortForTLSMode(d.DestTLSMode)
	if d.DestPort > 0 {
		dstDefPort = d.DestPort
	}
	if _, _, err := imap.ValidateServerAddress(dstSrv, dstDefPort); err != nil {
		return err
	}
	davURL, err := store.ValidateDAVURL(d.DestDAVURL)
	if err != nil {
		return err
	}
	d.DestDAVURL = davURL
	return nil
}

func parsePositiveID(raw string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid id")
	}
	return id, nil
}
