package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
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
	"imap-sync/internal/syncer"

	"github.com/gin-gonic/gin"
)

const (
	maxBulkTaskActionIDs     = 200
	maxValidateConcurrency   = 5
	perItemValidationTimeout = 30 * time.Second
)

type validateStepRequest struct {
	Side               string        `json:"side" form:"side"`
	DomainID           *int64        `json:"domain_id" form:"domain_id"`
	Account            string        `json:"account" form:"account"`
	Password           string        `json:"password" form:"password"`
	Server             string        `json:"server" form:"server"`
	Port               int           `json:"port" form:"port"`
	TLSMode            model.TLSMode `json:"tls_mode" form:"tls_mode"`
	SkipTLSVerify      *bool         `json:"skip_tls_verify" form:"skip_tls_verify"`
	SourceAccount      string        `json:"source_account" form:"source_account"`
	SourcePassword     string        `json:"source_password" form:"source_password"`
	SourceServer       string        `json:"source_server" form:"source_server"`
	SourcePort         int           `json:"source_port" form:"source_port"`
	SourceTLSMode      model.TLSMode `json:"source_tls_mode" form:"source_tls_mode"`
	SourceSkipTLS      *bool         `json:"source_skip_tls_verify" form:"source_skip_tls_verify"`
	DestinationAccount string        `json:"destination_account" form:"destination_account"`
	DestinationPass    string        `json:"destination_password" form:"destination_password"`
	DestinationServer  string        `json:"destination_server" form:"destination_server"`
	DestinationPort    int           `json:"dest_port" form:"dest_port"`
	DestTLSMode        model.TLSMode `json:"dest_tls_mode" form:"dest_tls_mode"`
	DestSkipTLS        *bool         `json:"dest_skip_tls_verify" form:"dest_skip_tls_verify"`
	SyncMail           *bool         `json:"sync_mail" form:"sync_mail"`
	SyncCalendar       bool          `json:"sync_calendar" form:"sync_calendar"`
	SyncContacts       bool          `json:"sync_contacts" form:"sync_contacts"`
	DestDAVURL         string        `json:"dest_dav_url" form:"dest_dav_url"`
}

type taskCreateRequest struct {
	DomainID            *int64        `json:"domain_id" form:"domain_id"`
	SourceAccount       string        `json:"source_account" form:"source_account"`
	SourcePassword      string        `json:"source_password" form:"source_password"`
	SourceServer        string        `json:"source_server" form:"source_server"`
	SourcePort          int           `json:"source_port" form:"source_port"`
	SourceTLSMode       model.TLSMode `json:"source_tls_mode" form:"source_tls_mode"`
	SourceSkipTLSVerify *bool         `json:"source_skip_tls_verify" form:"source_skip_tls_verify"`
	DestinationAccount  string        `json:"destination_account" form:"destination_account"`
	DestinationPassword string        `json:"destination_password" form:"destination_password"`
	DestinationServer   string        `json:"destination_server" form:"destination_server"`
	DestinationPort     int           `json:"dest_port" form:"dest_port"`
	DestTLSMode         model.TLSMode `json:"dest_tls_mode" form:"dest_tls_mode"`
	DestSkipTLSVerify   *bool         `json:"dest_skip_tls_verify" form:"dest_skip_tls_verify"`
	SyncMail            *bool         `json:"sync_mail" form:"sync_mail"`
	SyncCalendar        bool          `json:"sync_calendar" form:"sync_calendar"`
	SyncContacts        bool          `json:"sync_contacts" form:"sync_contacts"`
	DestDAVURL          string        `json:"dest_dav_url" form:"dest_dav_url"`
}

func resolveSyncScope(syncMailPtr *bool, syncCalendar, syncContacts bool) (bool, bool, bool) {
	syncMail := true
	if syncMailPtr != nil {
		syncMail = *syncMailPtr
	}
	return syncMail, syncCalendar, syncContacts
}

func validateSyncScopeAndDAV(lang string, sourceTLSMode model.TLSMode, syncMail, syncCalendar, syncContacts bool, rawDAVURL string) (string, error) {
	if !syncMail && !syncCalendar && !syncContacts {
		return "", errors.New(i18n.T(lang, "index.scope_required_error"))
	}
	if sourceTLSMode != model.TLSModeEWS && (syncCalendar || syncContacts) {
		return "", errors.New(i18n.T(lang, "index.scope_ews_only_error"))
	}
	davURL, err := store.ValidateDAVURL(rawDAVURL)
	if err != nil {
		return "", err
	}
	return davURL, nil
}

func normalizeAccountWithSuffix(account, suffix string) string {
	acc := strings.TrimSpace(account)
	suf := strings.TrimSpace(suffix)
	if acc == "" || suf == "" {
		return acc
	}
	if strings.Contains(acc, "@") {
		return acc
	}
	if !strings.HasPrefix(suf, "@") {
		suf = "@" + suf
	}
	return acc + suf
}

func (s *Server) resolveDomain(ctx context.Context, domainID *int64) *model.Domain {
	if domainID != nil && *domainID > 0 {
		if d, err := s.store.GetDomain(ctx, *domainID); err == nil {
			return d
		}
	}
	if d, err := s.store.GetActiveDomain(ctx); err == nil {
		return d
	}
	return nil
}

func buildSideEndpoint(dom *model.Domain, side, server string, port int, tlsMode model.TLSMode, skipTLS *bool, account, password string) imap.Endpoint {
	isSource := side == "source"
	ep := imap.Endpoint{
		Server:   strings.TrimSpace(server),
		Port:     port,
		TLSMode:  tlsMode,
		Password: password,
	}

	hasExplicitPort := false
	if ep.Server != "" {
		if _, pStr, err := net.SplitHostPort(ep.Server); err == nil && pStr != "" {
			hasExplicitPort = true
		}
	}

	var suffix string
	if dom != nil {
		if isSource {
			if ep.Server == "" {
				ep.Server = dom.SourceServer
			}
			if ep.Port <= 0 && !hasExplicitPort {
				ep.Port = dom.SourcePort
			}
			if !ep.TLSMode.Valid() {
				ep.TLSMode = dom.SourceTLSMode
			}
			if skipTLS == nil {
				ep.SkipTLSVerify = dom.SourceSkipTLSVerify
			}
			suffix = dom.SourceDomainSuffix
		} else {
			if ep.Server == "" {
				ep.Server = dom.DestServer
			}
			if ep.Port <= 0 && !hasExplicitPort {
				ep.Port = dom.DestPort
			}
			if !ep.TLSMode.Valid() {
				ep.TLSMode = dom.DestTLSMode
			}
			if skipTLS == nil {
				ep.SkipTLSVerify = dom.DestSkipTLSVerify
			}
			suffix = dom.DestDomainSuffix
		}
	}

	if skipTLS != nil {
		ep.SkipTLSVerify = *skipTLS
	}
	if !ep.TLSMode.Valid() {
		ep.TLSMode = model.TLSModeTLS
	}
	if ep.Port <= 0 && !hasExplicitPort {
		ep.Port = model.DefaultPortForTLSMode(ep.TLSMode)
	}
	ep.Account = normalizeAccountWithSuffix(account, suffix)
	return ep
}

func (s *Server) handleValidateStep(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	var req validateStepRequest
	if err := ctx.ShouldBind(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"valid": false, "success": false, "error": err.Error()})
		return
	}

	side := strings.ToLower(strings.TrimSpace(req.Side))
	if side == "" {
		side = strings.ToLower(strings.TrimSpace(ctx.Query("side")))
	}
	if side != "source" && side != "destination" {
		ctx.JSON(http.StatusBadRequest, gin.H{"valid": false, "success": false, "error": "side must be source or destination"})
		return
	}

	dom := s.resolveDomain(ctx.Request.Context(), req.DomainID)
	syncMail, syncCalendar, syncContacts := resolveSyncScope(req.SyncMail, req.SyncCalendar, req.SyncContacts)
	if !syncMail && !syncCalendar && !syncContacts {
		ctx.JSON(http.StatusBadRequest, gin.H{"valid": false, "success": false, "error": i18n.T(lang, "index.scope_required_error")})
		return
	}

	srcMode := req.SourceTLSMode
	if side == "source" && req.TLSMode.Valid() {
		srcMode = req.TLSMode
	}
	if !srcMode.Valid() && dom != nil {
		srcMode = dom.SourceTLSMode
	}
	if !srcMode.Valid() {
		srcMode = model.TLSModeTLS
	}
	if srcMode != model.TLSModeEWS && (syncCalendar || syncContacts) {
		ctx.JSON(http.StatusBadRequest, gin.H{"valid": false, "success": false, "error": i18n.T(lang, "index.scope_ews_only_error")})
		return
	}

	var ep imap.Endpoint
	if side == "source" {
		acc := firstNonEmpty(req.Account, req.SourceAccount)
		pass := firstNonEmpty(req.Password, req.SourcePassword)
		srv := firstNonEmpty(req.Server, req.SourceServer)
		port := firstPositive(req.Port, req.SourcePort)
		mode := req.TLSMode
		if !mode.Valid() {
			mode = req.SourceTLSMode
		}
		skip := req.SkipTLSVerify
		if skip == nil {
			skip = req.SourceSkipTLS
		}
		ep = buildSideEndpoint(dom, "source", srv, port, mode, skip, acc, pass)
	} else {
		acc := firstNonEmpty(req.Account, req.DestinationAccount)
		pass := firstNonEmpty(req.Password, req.DestinationPass)
		srv := firstNonEmpty(req.Server, req.DestinationServer)
		port := firstPositive(req.Port, req.DestinationPort)
		mode := req.TLSMode
		if !mode.Valid() {
			mode = req.DestTLSMode
		}
		skip := req.SkipTLSVerify
		if skip == nil {
			skip = req.DestSkipTLS
		}
		ep = buildSideEndpoint(dom, "destination", srv, port, mode, skip, acc, pass)
	}

	var overrideDestServer string
	if side == "destination" {
		overrideDestServer = firstNonEmpty(req.Server, req.DestinationServer)
	}
	davURL := strings.TrimSpace(req.DestDAVURL)
	if davURL == "" && side == "destination" && store.ShouldInheritDomainDAVURL(overrideDestServer, dom) {
		davURL = dom.DestDAVURL
	}
	cleanDAVURL, davURLErr := store.ValidateDAVURL(davURL)
	if davURLErr != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{
			"valid":      false,
			"success":    false,
			"error_type": "invalid",
			"error":      davURLErr.Error(),
		})
		return
	}

	needIMAP := side == "source" || syncMail || cleanDAVURL == ""
	needDAV := side == "destination" && (syncCalendar || syncContacts)

	if needIMAP {
		if err := imap.ValidateCredentialInput(ep.Server, ep.Account, ep.Password); err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{
				"valid":      false,
				"success":    false,
				"error_type": "invalid",
				"error":      err.Error(),
			})
			return
		}
	} else {
		if err := validateAccountPasswordInput(ep.Account, ep.Password); err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{
				"valid":      false,
				"success":    false,
				"error_type": "invalid",
				"error":      err.Error(),
			})
			return
		}
	}

	valCtx, cancel := context.WithTimeout(ctx.Request.Context(), perItemValidationTimeout)
	defer cancel()

	if side == "source" {
		if err := s.validator.ValidateCredentials(valCtx, ep); err != nil {
			errType := classifyIMAPValidationErr(err)
			msg := friendlyValidationError(lang, errType, err)
			ctx.JSON(http.StatusOK, gin.H{
				"valid":      false,
				"success":    false,
				"side":       side,
				"account":    ep.Account,
				"error_type": errType,
				"error":      msg,
				"message":    msg,
			})
			return
		}

		resp := gin.H{
			"valid":   true,
			"success": true,
			"side":    side,
			"account": ep.Account,
		}
		if ep.TLSMode == model.TLSModeEWS && (syncCalendar || syncContacts) {
			calCount, contactsCount := queryEWSScopeCounts(valCtx, ep, syncCalendar, syncContacts)
			if calCount != nil {
				resp["calendar_count"] = *calCount
			}
			if contactsCount != nil {
				resp["contacts_count"] = *contactsCount
			}
		}
		ctx.JSON(http.StatusOK, resp)
		return
	}

	imapErr, davErr := s.validateDestinationEndpoint(valCtx, ep, cleanDAVURL, syncMail, needDAV)

	valid := true
	var errType, errMsg, davErrMsg string
	if syncMail && imapErr != nil {
		valid = false
		errType = classifyIMAPValidationErr(imapErr)
		errMsg = friendlyValidationError(lang, errType, imapErr)
	}
	if needDAV && davErr != nil {
		valid = false
		davErrType := classifyDAVValidationErr(davErr)
		davErrMsg = friendlyDAVValidationError(lang, davErrType, davErr)
		if errMsg == "" {
			errType = davErrType
			errMsg = davErrMsg
		} else {
			errMsg = errMsg + " | DAV: " + davErrMsg
		}
	}

	resp := gin.H{
		"valid":   valid,
		"success": valid,
		"side":    side,
		"account": ep.Account,
	}
	if needDAV {
		resp["dav_valid"] = davErr == nil
		if davErr != nil {
			resp["dav_error"] = davErrMsg
		}
	}
	if !valid {
		resp["error_type"] = errType
		resp["error"] = errMsg
		resp["message"] = errMsg
	}
	ctx.JSON(http.StatusOK, resp)
}

func (s *Server) handleValidateStats(ctx *gin.Context) {
	var req taskCreateRequest
	if err := ctx.ShouldBind(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	dom := s.resolveDomain(ctx.Request.Context(), req.DomainID)
	srcEP := buildSideEndpoint(dom, "source", req.SourceServer, req.SourcePort, req.SourceTLSMode, req.SourceSkipTLSVerify, req.SourceAccount, req.SourcePassword)
	dstEP := buildSideEndpoint(dom, "destination", req.DestinationServer, req.DestinationPort, req.DestTLSMode, req.DestSkipTLSVerify, req.DestinationAccount, req.DestinationPassword)

	if err := imap.ValidateCredentialInput(srcEP.Server, srcEP.Account, srcEP.Password); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := imap.ValidateCredentialInput(dstEP.Server, dstEP.Account, dstEP.Password); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	rc := http.NewResponseController(ctx.Writer)
	_ = rc.SetWriteDeadline(time.Now().Add(imap.DefaultStatsTimeout + 10*time.Second))

	statsCtx, cancel := context.WithTimeout(ctx.Request.Context(), imap.DefaultStatsTimeout)
	defer cancel()

	res, _ := s.validator.CompareFolders(statsCtx, srcEP, dstEP)
	if res == nil {
		res = &imap.CompareResult{Folders: []model.FolderComparison{}}
	}
	ctx.JSON(http.StatusOK, res)
}

func (s *Server) handleListTasks(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	var filter model.TaskFilter
	if rawDom := strings.TrimSpace(ctx.Query("domain_id")); rawDom != "" && !strings.EqualFold(rawDom, "all") {
		if id, err := parsePositiveID(rawDom); err == nil {
			filter.DomainID = &id
		}
	}
	filter.Status = strings.TrimSpace(ctx.Query("status"))
	filter.Query = strings.TrimSpace(ctx.Query("q"))
	if p, err := strconv.Atoi(ctx.Query("page")); err == nil && p > 0 {
		filter.Page = p
	}
	if ps, err := strconv.Atoi(ctx.Query("page_size")); err == nil && ps > 0 {
		filter.PageSize = ps
	}

	res, err := s.store.ListTasks(ctx.Request.Context(), filter)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if s.manager != nil {
		for i := range res.Tasks {
			if res.Tasks[i].Status == model.TaskStatusInProgress {
				if live := s.manager.GetLiveProgress(res.Tasks[i].ID); live != nil {
					res.Tasks[i].Phase = live.Phase
					res.Tasks[i].ProgressPercent = live.Percent
					res.Tasks[i].CurrentFolder = live.CurrentFolder
					res.Tasks[i].FoldersDone = live.FoldersDone
					res.Tasks[i].FoldersTotal = live.FoldersTotal
					res.Tasks[i].MsgsDone = live.MsgsDone
					res.Tasks[i].MsgsTotal = live.MsgsTotal
					res.Tasks[i].Speed = live.Speed
					res.Tasks[i].BytesCopied = live.BytesCopied
					res.Tasks[i].EtaSeconds = live.EtaSeconds
					if len(live.Steps) > 0 {
						res.Tasks[i].Steps = live.Steps
					}
				}
			}
			localizeTask(&res.Tasks[i], lang)
		}
	} else {
		for i := range res.Tasks {
			localizeTask(&res.Tasks[i], lang)
		}
	}

	stats, _ := s.store.GetDashboardStats(ctx.Request.Context(), filter.DomainID)
	ctx.JSON(http.StatusOK, gin.H{
		"tasks":       res.Tasks,
		"total":       res.Total,
		"page":        res.Page,
		"page_size":   res.PageSize,
		"total_pages": res.TotalPages,
		"stats":       stats,
	})
}

func (s *Server) handleCreateTask(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	var req taskCreateRequest
	if err := ctx.ShouldBind(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	dom := s.resolveDomain(ctx.Request.Context(), req.DomainID)
	srcEP := buildSideEndpoint(dom, "source", req.SourceServer, req.SourcePort, req.SourceTLSMode, req.SourceSkipTLSVerify, req.SourceAccount, req.SourcePassword)
	dstEP := buildSideEndpoint(dom, "destination", req.DestinationServer, req.DestinationPort, req.DestTLSMode, req.DestSkipTLSVerify, req.DestinationAccount, req.DestinationPassword)

	syncMail, syncCalendar, syncContacts := resolveSyncScope(req.SyncMail, req.SyncCalendar, req.SyncContacts)
	rawDAVURL := req.DestDAVURL
	if strings.TrimSpace(rawDAVURL) == "" && store.ShouldInheritDomainDAVURL(req.DestinationServer, dom) {
		rawDAVURL = dom.DestDAVURL
	}
	destDAVURL, err := validateSyncScopeAndDAV(lang, srcEP.TLSMode, syncMail, syncCalendar, syncContacts, rawDAVURL)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	task := model.Task{
		SourceAccount:       srcEP.Account,
		SourceServer:        srcEP.Server,
		SourcePort:          srcEP.Port,
		SourceTLSMode:       srcEP.TLSMode,
		SourceSkipTLSVerify: srcEP.SkipTLSVerify,
		SourcePassword:      srcEP.Password,
		DestinationAccount:  dstEP.Account,
		DestinationServer:   dstEP.Server,
		DestinationPort:     dstEP.Port,
		DestTLSMode:         dstEP.TLSMode,
		DestSkipTLSVerify:   dstEP.SkipTLSVerify,
		DestinationPassword: dstEP.Password,
		SyncMail:            syncMail,
		SyncCalendar:        syncCalendar,
		SyncContacts:        syncContacts,
		DestDAVURL:          destDAVURL,
	}
	if dom != nil {
		did := dom.ID
		task.DomainID = &did
		task.DomainName = dom.Name
	}

	if err := syncer.ValidateTaskInputs(task); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	var created *model.Task
	if s.manager != nil {
		created, err = s.manager.EnqueueTask(ctx.Request.Context(), &task)
	} else {
		if task.SourceTLSMode == model.TLSModeEWS {
			task.Steps = syncer.NewInitialStepsForScope(lang, task.SyncMail, task.SyncCalendar, task.SyncContacts)
		} else {
			task.Steps = syncer.NewInitialSteps(lang)
		}
		created, err = s.store.CreateTask(ctx.Request.Context(), &task)
	}
	if err != nil {
		if errors.Is(err, syncer.ErrManagerClosed) {
			ctx.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
			return
		}
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	created.SourcePassword = ""
	created.DestinationPassword = ""
	localizeTask(created, s.resolveLang(ctx))
	if sess := getSessionInfo(ctx); sess != nil {
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "task_created", fmt.Sprintf("Created sync task #%d (%s -> %s)", created.ID, created.SourceAccount, created.DestinationAccount), ctx.ClientIP())
	}
	ctx.JSON(http.StatusCreated, gin.H{"task": created})
}

func (s *Server) handleCancelTask(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	id, err := parsePositiveID(ctx.Param("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "invalid task id"})
		return
	}

	reason := i18n.StepLabel(lang, "cancelled")
	if s.manager != nil {
		err = s.manager.CancelTask(ctx.Request.Context(), id, reason)
	} else {
		err = s.store.CancelTask(ctx.Request.Context(), id, reason)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ctx.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
			return
		}
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if sess := getSessionInfo(ctx); sess != nil {
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "task_cancelled", "Cancelled task #"+strconv.FormatInt(id, 10), ctx.ClientIP())
	}
	ctx.JSON(http.StatusOK, gin.H{"ok": true})
}

func (s *Server) handleRetryTask(ctx *gin.Context) {
	id, err := parsePositiveID(ctx.Param("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "invalid task id"})
		return
	}

	var retried *model.Task
	if s.manager != nil {
		retried, err = s.manager.RetryTask(ctx.Request.Context(), id)
	} else {
		retried, err = s.store.RetryTask(ctx.Request.Context(), id)
	}
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			ctx.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
		case errors.Is(err, store.ErrTaskInProgress):
			ctx.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		case errors.Is(err, syncer.ErrManagerClosed):
			ctx.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
		default:
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		}
		return
	}

	retried.SourcePassword = ""
	retried.DestinationPassword = ""
	localizeTask(retried, s.resolveLang(ctx))
	if sess := getSessionInfo(ctx); sess != nil {
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "task_retried", "Retried task #"+strconv.FormatInt(id, 10), ctx.ClientIP())
	}
	ctx.JSON(http.StatusOK, gin.H{"task": retried})
}

func (s *Server) handleDeleteTask(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	id, err := parsePositiveID(ctx.Param("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "invalid task id"})
		return
	}

	if s.manager != nil {
		err = s.manager.DeleteTask(ctx.Request.Context(), id)
	} else {
		err = s.store.DeleteTask(ctx.Request.Context(), id)
	}
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			ctx.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
		case errors.Is(err, store.ErrTaskInProgress):
			ctx.JSON(http.StatusConflict, gin.H{"error": i18n.T(lang, "index.bulk_delete_running_error")})
		default:
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		}
		return
	}

	if sess := getSessionInfo(ctx); sess != nil {
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "task_deleted", "Deleted task #"+strconv.FormatInt(id, 10), ctx.ClientIP())
	}
	ctx.JSON(http.StatusOK, gin.H{"ok": true})
}

func (s *Server) handleBulkTaskAction(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	var req model.BulkActionRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "retry", "cancel", "delete", "validate":
	default:
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "action must be retry, cancel, delete, or validate"})
		return
	}

	if len(req.TaskIDs) == 0 {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "task_ids cannot be empty"})
		return
	}
	if len(req.TaskIDs) > maxBulkTaskActionIDs {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("task_ids exceeds maximum of %d", maxBulkTaskActionIDs)})
		return
	}

	seen := make(map[int64]struct{}, len(req.TaskIDs))
	ids := make([]int64, 0, len(req.TaskIDs))
	for _, id := range req.TaskIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "no valid task_ids provided"})
		return
	}

	var results []model.BulkActionItemResult
	if action == "validate" {
		rc := http.NewResponseController(ctx.Writer)
		_ = rc.SetWriteDeadline(time.Now().Add(5 * time.Minute))
		results = s.bulkValidateExistingTasks(ctx.Request.Context(), lang, ids)
	} else {
		results = make([]model.BulkActionItemResult, len(ids))
		reason := i18n.StepLabel(lang, "cancelled")
		for i, id := range ids {
			var err error
			switch action {
			case "retry":
				if s.manager != nil {
					_, err = s.manager.RetryTask(ctx.Request.Context(), id)
				} else {
					_, err = s.store.RetryTask(ctx.Request.Context(), id)
				}
			case "cancel":
				if s.manager != nil {
					err = s.manager.CancelTask(ctx.Request.Context(), id, reason)
				} else {
					err = s.store.CancelTask(ctx.Request.Context(), id, reason)
				}
			case "delete":
				if s.manager != nil {
					err = s.manager.DeleteTask(ctx.Request.Context(), id)
				} else {
					err = s.store.DeleteTask(ctx.Request.Context(), id)
				}
			}
			item := model.BulkActionItemResult{ID: id, OK: err == nil}
			if err != nil {
				if errors.Is(err, store.ErrTaskInProgress) {
					item.Error = i18n.T(lang, "index.bulk_delete_running_error")
				} else {
					item.Error = err.Error()
				}
			}
			results[i] = item
		}
	}

	if sess := getSessionInfo(ctx); sess != nil {
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "tasks_bulk_"+action, fmt.Sprintf("Bulk %s on %d tasks", action, len(ids)), ctx.ClientIP())
	}
	ctx.JSON(http.StatusOK, model.BulkActionResult{
		Action:  action,
		Results: results,
	})
}

func (s *Server) bulkValidateExistingTasks(ctx context.Context, lang string, ids []int64) []model.BulkActionItemResult {
	results := make([]model.BulkActionItemResult, len(ids))
	sem := make(chan struct{}, maxValidateConcurrency)
	var wg sync.WaitGroup

	for i, id := range ids {
		wg.Add(1)
		go func(idx int, taskID int64) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			item := model.BulkActionItemResult{ID: taskID}
			t, err := s.store.GetTask(ctx, taskID)
			if err != nil {
				item.Error = err.Error()
				results[idx] = item
				return
			}

			itemCtx, cancel := context.WithTimeout(ctx, perItemValidationTimeout)
			defer cancel()

			srcEP := imap.Endpoint{
				Server:        t.SourceServer,
				Port:          t.SourcePort,
				TLSMode:       t.SourceTLSMode,
				SkipTLSVerify: t.SourceSkipTLSVerify,
				Account:       t.SourceAccount,
				Password:      t.SourcePassword,
			}
			dstEP := imap.Endpoint{
				Server:        t.DestinationServer,
				Port:          t.DestinationPort,
				TLSMode:       t.DestTLSMode,
				SkipTLSVerify: t.DestSkipTLSVerify,
				Account:       t.DestinationAccount,
				Password:      t.DestinationPassword,
			}

			needIMAP := t.SyncMail || (!t.SyncCalendar && !t.SyncContacts)
			needDAV := t.SyncCalendar || t.SyncContacts

			var srcErr, dstIMAPErr, dstDAVErr error
			var sideWg sync.WaitGroup
			sideWg.Add(2)
			go func() {
				defer sideWg.Done()
				srcErr = s.validator.ValidateCredentials(itemCtx, srcEP)
			}()
			go func() {
				defer sideWg.Done()
				dstIMAPErr, dstDAVErr = s.validateDestinationEndpoint(itemCtx, dstEP, t.DestDAVURL, needIMAP, needDAV)
			}()
			sideWg.Wait()

			srcOK := srcErr == nil
			dstOK := dstIMAPErr == nil && dstDAVErr == nil
			item.SourceValid = &srcOK
			item.DestValid = &dstOK
			item.OK = srcOK && dstOK

			var errParts []string
			if srcErr != nil {
				errParts = append(errParts, i18n.T(lang, "index.source_label")+": "+srcErr.Error())
			}
			if dstIMAPErr != nil {
				errParts = append(errParts, i18n.T(lang, "index.dest_label")+": "+dstIMAPErr.Error())
			}
			if dstDAVErr != nil {
				errParts = append(errParts, i18n.T(lang, "index.dest_label")+" (DAV): "+dstDAVErr.Error())
			}
			item.Error = strings.Join(errParts, "; ")
			results[idx] = item
		}(i, id)
	}
	wg.Wait()
	return results
}

func (s *Server) handleGetTaskLog(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	id, err := parsePositiveID(ctx.Param("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "invalid task id"})
		return
	}

	task, err := s.store.GetTask(ctx.Request.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ctx.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
			return
		}
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	logText := ""
	if strings.TrimSpace(task.LogFile) != "" {
		txt, readErr := syncer.ReadTaskLog(s.logDir, task.LogFile, syncer.DefaultMaxLogBytes)
		if readErr != nil {
			if !errors.Is(readErr, os.ErrNotExist) {
				msg := strings.ToLower(readErr.Error())
				if strings.Contains(msg, "traversal") || strings.Contains(msg, "escapes") || strings.Contains(msg, "symlink") || strings.Contains(msg, "invalid") {
					ctx.JSON(http.StatusBadRequest, gin.H{"error": readErr.Error()})
					return
				}
			}
		} else {
			logText = txt
		}
	}

	if s.manager != nil && task.Status == model.TaskStatusInProgress {
		if live := s.manager.GetLiveProgress(task.ID); live != nil && len(live.Steps) > 0 {
			task.Steps = live.Steps
		}
	}
	localizeTask(task, lang)

	ctx.JSON(http.StatusOK, gin.H{
		"id":             task.ID,
		"log_file":       task.LogFile,
		"log":            logText,
		"status":         task.Status,
		"phase":          task.Phase,
		"steps":          task.Steps,
		"error_category": task.ErrorCategory,
		"error_detail":   task.ErrorDetail,
		"error_hint":     task.ErrorHint,
	})
}

func (s *Server) handleGetTaskProgress(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	id, err := parsePositiveID(ctx.Query("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "valid id required"})
		return
	}

	if s.manager != nil {
		if live := s.manager.GetLiveProgress(id); live != nil {
			steps := localizeSteps(live.Steps, live.Phase, lang)
			ctx.JSON(http.StatusOK, gin.H{
				"active":         true,
				"task_id":        live.TaskID,
				"phase":          live.Phase,
				"percent":        live.Percent,
				"current_folder": live.CurrentFolder,
				"folders_done":   live.FoldersDone,
				"folders_total":  live.FoldersTotal,
				"msgs_done":      live.MsgsDone,
				"msgs_total":     live.MsgsTotal,
				"speed":          live.Speed,
				"bytes_copied":   live.BytesCopied,
				"eta_seconds":    live.EtaSeconds,
				"steps":          steps,
			})
			return
		}
	}

	task, err := s.store.GetTask(ctx.Request.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ctx.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
			return
		}
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	localizeTask(task, lang)
	ctx.JSON(http.StatusOK, gin.H{
		"active":         task.Status == model.TaskStatusInProgress,
		"task_id":        task.ID,
		"status":         task.Status,
		"phase":          task.Phase,
		"percent":        task.ProgressPercent,
		"current_folder": task.CurrentFolder,
		"folders_done":   task.FoldersDone,
		"folders_total":  task.FoldersTotal,
		"msgs_done":      task.MsgsDone,
		"msgs_total":     task.MsgsTotal,
		"speed":          task.Speed,
		"bytes_copied":   task.BytesCopied,
		"eta_seconds":    task.EtaSeconds,
		"steps":          task.Steps,
	})
}

func (s *Server) handleSSEEvents(ctx *gin.Context) {
	h := ctx.Writer.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")

	rc := http.NewResponseController(ctx.Writer)
	_ = rc.SetWriteDeadline(time.Time{})

	flusher, hasFlusher := ctx.Writer.(http.Flusher)

	var (
		ch    <-chan syncer.SSEEvent
		unsub func()
	)
	if s.manager != nil {
		_, ch, unsub = s.manager.Subscribe()
		defer unsub()
	}

	ctx.Status(http.StatusOK)
	_, _ = ctx.Writer.Write([]byte(": connected\n\n"))
	if hasFlusher {
		flusher.Flush()
	}

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	reqDone := ctx.Request.Context().Done()
	for {
		select {
		case <-reqDone:
			return
		case <-ticker.C:
			if _, err := ctx.Writer.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			if hasFlusher {
				flusher.Flush()
			}
		case evt, ok := <-ch:
			if !ok {
				return
			}
			payload, err := json.Marshal(evt.Data)
			if err != nil {
				continue
			}
			frame := fmt.Sprintf("event: %s\ndata: %s\n\n", evt.Type, payload)
			if _, err := ctx.Writer.Write([]byte(frame)); err != nil {
				return
			}
			if hasFlusher {
				flusher.Flush()
			}
		}
	}
}

func classifyIMAPValidationErr(err error) string {
	switch {
	case errors.Is(err, imap.ErrAuthFailed):
		return "auth"
	case errors.Is(err, imap.ErrTLSFailed):
		return "tls"
	case errors.Is(err, imap.ErrConnectionFailed):
		return "connection"
	case errors.Is(err, imap.ErrInvalidInput):
		return "invalid"
	default:
		return "unknown"
	}
}

func friendlyValidationError(lang, errType string, err error) string {
	switch errType {
	case "auth":
		return i18n.T(lang, "index.auth_failed") + " (" + err.Error() + ")"
	case "connection", "tls":
		return i18n.T(lang, "index.connection_failed") + " (" + err.Error() + ")"
	default:
		return err.Error()
	}
}

func classifyDAVValidationErr(err error) string {
	switch {
	case errors.Is(err, dav.ErrAuthFailed):
		return "auth"
	case errors.Is(err, dav.ErrTLSFailed):
		return "tls"
	case errors.Is(err, dav.ErrConnectionFailed), errors.Is(err, dav.ErrNotFound), errors.Is(err, dav.ErrForbidden), errors.Is(err, dav.ErrConflict):
		return "connection"
	case errors.Is(err, dav.ErrInvalidInput):
		return "invalid"
	default:
		return "unknown"
	}
}

func friendlyDAVValidationError(lang, errType string, err error) string {
	if errType == "auth" {
		return i18n.T(lang, "index.auth_failed") + " (" + err.Error() + ")"
	}
	return err.Error()
}

func validateAccountPasswordInput(account, password string) error {
	if strings.TrimSpace(account) == "" || password == "" {
		return fmt.Errorf("%w: account and password are required", imap.ErrInvalidInput)
	}
	if strings.ContainsAny(account, "\r\n\x00 \t\v\f") || strings.ContainsAny(password, "\r\n\x00") {
		return fmt.Errorf("%w: invalid characters in credentials", imap.ErrInvalidInput)
	}
	if strings.HasPrefix(account, "-") {
		return fmt.Errorf("%w: account cannot start with '-'", imap.ErrInvalidInput)
	}
	return nil
}

func queryEWSScopeCounts(ctx context.Context, ep imap.Endpoint, wantCal, wantContacts bool) (*int, *int) {
	if !wantCal && !wantContacts {
		return nil, nil
	}
	countCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	cli, err := ews.NewClient(ews.Config{
		Server:        ep.Server,
		Port:          ep.Port,
		SkipTLSVerify: ep.SkipTLSVerify,
		Username:      ep.Account,
		Password:      ep.Password,
		Timeout:       8 * time.Second,
	})
	if err != nil {
		return nil, nil
	}
	defer cli.Close()

	var (
		calCount      *int
		contactsCount *int
		wg            sync.WaitGroup
	)
	if wantCal {
		wg.Add(1)
		go func() {
			defer wg.Done()
			folders, fErr := cli.ListCalendarFolders(countCtx)
			if fErr != nil {
				return
			}
			total := 0
			for _, f := range folders {
				if f.TotalCount > 0 {
					total += f.TotalCount
				}
			}
			calCount = &total
		}()
	}
	if wantContacts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			folders, fErr := cli.ListContactFolders(countCtx)
			if fErr != nil {
				return
			}
			total := 0
			for _, f := range folders {
				if f.TotalCount > 0 {
					total += f.TotalCount
				}
			}
			contactsCount = &total
		}()
	}
	wg.Wait()
	return calCount, contactsCount
}

func (s *Server) validateDestinationEndpoint(ctx context.Context, ep imap.Endpoint, davURL string, needIMAP, needDAV bool) (imapErr error, davErr error) {
	var wg sync.WaitGroup
	if needIMAP {
		wg.Add(1)
		go func() {
			defer wg.Done()
			imapErr = s.validator.ValidateCredentials(ctx, ep)
		}()
	}
	if needDAV {
		wg.Add(1)
		go func() {
			defer wg.Done()
			davErr = validateDestinationDAV(ctx, davURL, ep)
		}()
	}
	wg.Wait()
	return imapErr, davErr
}

func validateDestinationDAV(ctx context.Context, davURL string, ep imap.Endpoint) error {
	cli, err := dav.NewClient(dav.Config{
		BaseURL:       davURL,
		DestServer:    ep.Server,
		Username:      ep.Account,
		Password:      ep.Password,
		SkipTLSVerify: ep.SkipTLSVerify,
		Timeout:       perItemValidationTimeout,
	})
	if err != nil {
		return err
	}
	defer cli.Close()
	_, err = cli.Discover(ctx)
	return err
}

func localizeTask(t *model.Task, lang string) {
	if t == nil {
		return
	}
	normLang := i18n.NormalizeLang(lang)
	t.Steps = localizeSteps(t.Steps, t.Phase, normLang)
	if t.ErrorCategory != "" {
		t.ErrorHint = i18n.ErrorHint(normLang, string(t.ErrorCategory))
	}
}

func localizeSteps(steps []model.TaskStep, phase model.TaskPhase, lang string) []model.TaskStep {
	if len(steps) == 0 {
		return steps
	}
	normLang := i18n.NormalizeLang(lang)
	out := make([]model.TaskStep, len(steps))
	copy(out, steps)
	for i := range out {
		key := out[i].Key
		if key == "result" {
			switch phase {
			case model.TaskPhaseCompleted, model.TaskPhaseFailed, model.TaskPhaseCancelled:
				out[i].Label = i18n.StepLabel(normLang, string(phase))
			default:
				if normLang == "tr" {
					out[i].Label = "Sonuç"
				} else {
					out[i].Label = "Result"
				}
			}
		} else if key != "" {
			out[i].Label = i18n.StepLabel(normLang, key)
		}
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func firstPositive(a, b int) int {
	if a > 0 {
		return a
	}
	return b
}
