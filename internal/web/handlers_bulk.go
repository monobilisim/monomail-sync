package web

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"imap-sync/internal/i18n"
	"imap-sync/internal/model"
	"imap-sync/internal/store"
	"imap-sync/internal/syncer"

	"github.com/gin-gonic/gin"
)

const maxBulkInputAccounts = 500

type bulkRowInput struct {
	Index               int    `json:"index"`
	SourceAccount       string `json:"source_account"`
	SourcePassword      string `json:"source_password"`
	DestinationAccount  string `json:"destination_account"`
	DestinationPassword string `json:"destination_password"`
}

type bulkPreviewRequest struct {
	DomainID *int64 `json:"domain_id" form:"domain_id"`
	Accounts string `json:"accounts" form:"accounts"`
}

type bulkRequest struct {
	Name                string         `json:"name"`
	DomainID            *int64         `json:"domain_id"`
	Accounts            string         `json:"accounts"`
	Rows                []bulkRowInput `json:"rows"`
	SourceServer        string         `json:"source_server"`
	SourcePort          int            `json:"source_port"`
	SourceTLSMode       model.TLSMode  `json:"source_tls_mode"`
	SourceSkipTLSVerify *bool          `json:"source_skip_tls_verify"`
	DestinationServer   string         `json:"destination_server"`
	DestinationPort     int            `json:"dest_port"`
	DestTLSMode         model.TLSMode  `json:"dest_tls_mode"`
	DestSkipTLSVerify   *bool          `json:"dest_skip_tls_verify"`
	SyncMail            *bool          `json:"sync_mail"`
	SyncCalendar        bool           `json:"sync_calendar"`
	SyncContacts        bool           `json:"sync_contacts"`
	DestDAVURL          string         `json:"dest_dav_url"`
}

type bulkValidateItemResult struct {
	Index              int    `json:"index"`
	SourceAccount      string `json:"source_account"`
	DestinationAccount string `json:"destination_account"`
	Valid              bool   `json:"valid"`
	SourceValid        bool   `json:"source_valid"`
	DestValid          bool   `json:"dest_valid"`
	SourceError        string `json:"source_error,omitempty"`
	DestError          string `json:"dest_error,omitempty"`
}

func (s *Server) handleBulkPreview(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	var domainID *int64
	var rawText string

	ct := strings.ToLower(ctx.ContentType())
	if strings.Contains(ct, "multipart/form-data") {
		rawText = ctx.PostForm("accounts")
		if rawDom := strings.TrimSpace(ctx.PostForm("domain_id")); rawDom != "" {
			if id, err := parsePositiveID(rawDom); err == nil {
				domainID = &id
			}
		}
		if fh, err := ctx.FormFile("file"); err == nil && fh != nil {
			f, openErr := fh.Open()
			if openErr == nil {
				data, readErr := io.ReadAll(io.LimitReader(f, 2*1024*1024))
				_ = f.Close()
				if readErr == nil {
					if rawText != "" {
						rawText += "\n"
					}
					rawText += string(data)
				}
			}
		}
	} else {
		var req bulkPreviewRequest
		if err := ctx.ShouldBind(&req); err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		domainID = req.DomainID
		rawText = req.Accounts
	}

	dom := s.resolveDomain(ctx.Request.Context(), domainID)
	rows := parseBulkPreviewRows(rawText, dom, lang)

	validCount := 0
	invalidCount := 0
	for _, r := range rows {
		if r.Valid {
			validCount++
		} else {
			invalidCount++
		}
	}

	ctx.JSON(http.StatusOK, gin.H{
		"rows":          rows,
		"valid_count":   validCount,
		"invalid_count": invalidCount,
		"total":         len(rows),
	})
}

func (s *Server) handleBulkValidate(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	var req bulkRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	dom := s.resolveDomain(ctx.Request.Context(), req.DomainID)
	rows := collectBulkRows(req, dom, lang)
	if len(rows) == 0 {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": i18n.T(lang, "index.preview_empty")})
		return
	}
	if len(rows) > maxBulkInputAccounts {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("maximum %d accounts per batch", maxBulkInputAccounts)})
		return
	}

	syncMail, syncCalendar, syncContacts := resolveSyncScope(req.SyncMail, req.SyncCalendar, req.SyncContacts)
	probeSrcEP := buildSideEndpoint(dom, "source", req.SourceServer, req.SourcePort, req.SourceTLSMode, req.SourceSkipTLSVerify, "", "")
	rawDAVURL := req.DestDAVURL
	if strings.TrimSpace(rawDAVURL) == "" && store.ShouldInheritDomainDAVURL(req.DestinationServer, dom) {
		rawDAVURL = dom.DestDAVURL
	}
	destDAVURL, scopeErr := validateSyncScopeAndDAV(lang, probeSrcEP.TLSMode, syncMail, syncCalendar, syncContacts, rawDAVURL)
	if scopeErr != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": scopeErr.Error()})
		return
	}
	needDAV := syncCalendar || syncContacts

	rc := http.NewResponseController(ctx.Writer)
	_ = rc.SetWriteDeadline(time.Now().Add(5 * time.Minute))

	results := make([]bulkValidateItemResult, len(rows))
	sem := make(chan struct{}, maxValidateConcurrency)
	var wg sync.WaitGroup

	for i, row := range rows {
		wg.Add(1)
		go func(pos int, r model.BulkPreviewRow) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			item := bulkValidateItemResult{
				Index:              r.Index,
				SourceAccount:      r.SourceAccount,
				DestinationAccount: r.DestinationAccount,
			}

			if !r.Valid {
				item.SourceError = r.Error
				item.DestError = r.Error
				results[pos] = item
				return
			}

			srcEP := buildSideEndpoint(dom, "source", req.SourceServer, req.SourcePort, req.SourceTLSMode, req.SourceSkipTLSVerify, r.SourceAccount, r.SourcePassword)
			dstEP := buildSideEndpoint(dom, "destination", req.DestinationServer, req.DestinationPort, req.DestTLSMode, req.DestSkipTLSVerify, r.DestinationAccount, r.DestinationPassword)

			itemCtx, cancel := context.WithTimeout(ctx.Request.Context(), perItemValidationTimeout)
			defer cancel()

			var srcErr, dstIMAPErr, dstDAVErr error
			var sideWg sync.WaitGroup
			sideWg.Add(2)
			go func() {
				defer sideWg.Done()
				srcErr = s.validator.ValidateCredentials(itemCtx, srcEP)
			}()
			go func() {
				defer sideWg.Done()
				dstIMAPErr, dstDAVErr = s.validateDestinationEndpoint(itemCtx, dstEP, destDAVURL, syncMail, needDAV)
			}()
			sideWg.Wait()

			item.SourceValid = srcErr == nil
			item.DestValid = dstIMAPErr == nil && dstDAVErr == nil
			item.Valid = item.SourceValid && item.DestValid
			if srcErr != nil {
				item.SourceError = srcErr.Error()
			}
			var dstErrParts []string
			if dstIMAPErr != nil {
				dstErrParts = append(dstErrParts, dstIMAPErr.Error())
			}
			if dstDAVErr != nil {
				dstErrParts = append(dstErrParts, "DAV: "+dstDAVErr.Error())
			}
			item.DestError = strings.Join(dstErrParts, "; ")
			results[pos] = item
		}(i, row)
	}
	wg.Wait()

	ctx.JSON(http.StatusOK, gin.H{"results": results})
}

func (s *Server) handleBulkStart(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	var req bulkRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	dom := s.resolveDomain(ctx.Request.Context(), req.DomainID)
	rows := collectBulkRows(req, dom, lang)
	if len(rows) == 0 {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": i18n.T(lang, "index.preview_empty")})
		return
	}
	if len(rows) > maxBulkInputAccounts {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("maximum %d accounts per batch", maxBulkInputAccounts)})
		return
	}

	syncMail, syncCalendar, syncContacts := resolveSyncScope(req.SyncMail, req.SyncCalendar, req.SyncContacts)
	probeSrcEP := buildSideEndpoint(dom, "source", req.SourceServer, req.SourcePort, req.SourceTLSMode, req.SourceSkipTLSVerify, "", "")
	rawDAVURL := req.DestDAVURL
	if strings.TrimSpace(rawDAVURL) == "" && store.ShouldInheritDomainDAVURL(req.DestinationServer, dom) {
		rawDAVURL = dom.DestDAVURL
	}
	destDAVURL, scopeErr := validateSyncScopeAndDAV(lang, probeSrcEP.TLSMode, syncMail, syncCalendar, syncContacts, rawDAVURL)
	if scopeErr != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": scopeErr.Error()})
		return
	}

	tasks := make([]model.Task, 0, len(rows))
	for _, r := range rows {
		if !r.Valid {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("row %d: %s", r.Index, r.Error)})
			return
		}
		srcEP := buildSideEndpoint(dom, "source", req.SourceServer, req.SourcePort, req.SourceTLSMode, req.SourceSkipTLSVerify, r.SourceAccount, r.SourcePassword)
		dstEP := buildSideEndpoint(dom, "destination", req.DestinationServer, req.DestinationPort, req.DestTLSMode, req.DestSkipTLSVerify, r.DestinationAccount, r.DestinationPassword)

		t := model.Task{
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
			t.DomainID = &did
			t.DomainName = dom.Name
		}
		if err := syncer.ValidateTaskInputs(t); err != nil {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("row %d: %v", r.Index, err)})
			return
		}
		tasks = append(tasks, t)
	}

	username := ""
	if sess := getSessionInfo(ctx); sess != nil {
		username = sess.User
	}

	job := model.BulkJob{
		Name:      strings.TrimSpace(req.Name),
		CreatedBy: username,
	}
	if dom != nil {
		did := dom.ID
		job.DomainID = &did
		job.DomainName = dom.Name
	}

	var (
		created *model.BulkJob
		err     error
	)
	if s.manager != nil {
		created, err = s.manager.EnqueueBulkJob(ctx.Request.Context(), &job, tasks)
	} else {
		for i := range tasks {
			if tasks[i].SourceTLSMode == model.TLSModeEWS {
				tasks[i].Steps = syncer.NewInitialStepsForScope(lang, tasks[i].SyncMail, tasks[i].SyncCalendar, tasks[i].SyncContacts)
			} else {
				tasks[i].Steps = syncer.NewInitialSteps(lang)
			}
		}
		created, err = s.store.CreateBulkJob(ctx.Request.Context(), &job, tasks)
	}
	if err != nil {
		if errors.Is(err, syncer.ErrManagerClosed) {
			ctx.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
			return
		}
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if sess := getSessionInfo(ctx); sess != nil {
		_ = s.store.AddAudit(ctx.Request.Context(), sess.User, "bulk_job_created", fmt.Sprintf("Started bulk job #%d (%d accounts)", created.ID, len(created.Tasks)), ctx.ClientIP())
	}

	for i := range created.Tasks {
		localizeTask(&created.Tasks[i], lang)
	}

	ctx.JSON(http.StatusCreated, gin.H{
		"job":            created,
		"id":             created.ID,
		"migration_id":   created.ID,
		"total_accounts": len(created.Tasks),
	})
}

func (s *Server) handleListBulkJobs(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	var domainID *int64
	if rawDom := strings.TrimSpace(ctx.Query("domain_id")); rawDom != "" && !strings.EqualFold(rawDom, "all") {
		if id, err := parsePositiveID(rawDom); err == nil {
			domainID = &id
		}
	}
	limit := 20
	if l, err := strconv.Atoi(ctx.Query("limit")); err == nil && l > 0 {
		limit = l
	}

	jobs, err := s.store.ListBulkJobs(ctx.Request.Context(), domainID, limit)
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	for i := range jobs {
		for j := range jobs[i].Tasks {
			localizeTask(&jobs[i].Tasks[j], lang)
		}
	}
	ctx.JSON(http.StatusOK, gin.H{"jobs": jobs})
}

func (s *Server) handleBulkStatus(ctx *gin.Context) {
	lang := s.resolveLang(ctx)
	id, err := parsePositiveID(ctx.Query("id"))
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "valid id required"})
		return
	}

	job, err := s.store.GetBulkJob(ctx.Request.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			ctx.JSON(http.StatusNotFound, gin.H{"error": "bulk job not found"})
			return
		}
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if s.manager != nil {
		for i := range job.Tasks {
			if job.Tasks[i].Status == model.TaskStatusInProgress {
				if live := s.manager.GetLiveProgress(job.Tasks[i].ID); live != nil {
					job.Tasks[i].Phase = live.Phase
					job.Tasks[i].ProgressPercent = live.Percent
					job.Tasks[i].CurrentFolder = live.CurrentFolder
					job.Tasks[i].FoldersDone = live.FoldersDone
					job.Tasks[i].FoldersTotal = live.FoldersTotal
					job.Tasks[i].MsgsDone = live.MsgsDone
					job.Tasks[i].MsgsTotal = live.MsgsTotal
					job.Tasks[i].Speed = live.Speed
					job.Tasks[i].BytesCopied = live.BytesCopied
					job.Tasks[i].EtaSeconds = live.EtaSeconds
					if len(live.Steps) > 0 {
						job.Tasks[i].Steps = live.Steps
					}
				}
			}
			localizeTask(&job.Tasks[i], lang)
		}
	} else {
		for i := range job.Tasks {
			localizeTask(&job.Tasks[i], lang)
		}
	}

	ctx.JSON(http.StatusOK, job)
}

func collectBulkRows(req bulkRequest, dom *model.Domain, lang string) []model.BulkPreviewRow {
	if len(req.Rows) > 0 {
		rows := make([]model.BulkPreviewRow, 0, len(req.Rows))
		seen := make(map[string]struct{}, len(req.Rows))
		for i, item := range req.Rows {
			idx := item.Index
			if idx <= 0 {
				idx = i + 1
			}
			row := buildValidatedBulkRow(idx, item.SourceAccount, item.SourcePassword, item.DestinationAccount, item.DestinationPassword, dom, lang, seen)
			rows = append(rows, row)
		}
		return rows
	}
	return parseBulkPreviewRows(req.Accounts, dom, lang)
}

func parseBulkPreviewRows(raw string, dom *model.Domain, lang string) []model.BulkPreviewRow {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")

	rows := make([]model.BulkPreviewRow, 0)
	seen := make(map[string]struct{})
	idx := 0

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		fields := splitBulkLine(trimmed)
		if idx == 0 && isLikelyBulkHeader(fields) {
			continue
		}
		idx++

		if len(fields) < 4 {
			rows = append(rows, model.BulkPreviewRow{
				Index:              idx,
				SourceAccount:      strings.TrimSpace(safeField(fields, 0)),
				DestinationAccount: strings.TrimSpace(safeField(fields, 2)),
				Valid:              false,
				Error:              i18n.T(lang, "index.row_missing_fields"),
			})
			continue
		}

		row := buildValidatedBulkRow(idx, fields[0], fields[1], fields[2], fields[3], dom, lang, seen)
		rows = append(rows, row)
	}
	return rows
}

func buildValidatedBulkRow(idx int, srcAcc, srcPass, dstAcc, dstPass string, dom *model.Domain, lang string, seen map[string]struct{}) model.BulkPreviewRow {
	var srcSuffix, dstSuffix string
	if dom != nil {
		srcSuffix = dom.SourceDomainSuffix
		dstSuffix = dom.DestDomainSuffix
	}

	normSrc := normalizeAccountWithSuffix(srcAcc, srcSuffix)
	normDst := normalizeAccountWithSuffix(dstAcc, dstSuffix)

	row := model.BulkPreviewRow{
		Index:               idx,
		SourceAccount:       normSrc,
		SourcePassword:      srcPass,
		DestinationAccount:  normDst,
		DestinationPassword: dstPass,
		Valid:               true,
	}

	if strings.ContainsAny(normSrc+srcPass+normDst+dstPass, "\r\n\x00") {
		row.Valid = false
		row.Error = i18n.T(lang, "index.row_invalid_chars")
		return row
	}
	if normSrc == "" || srcPass == "" || normDst == "" || dstPass == "" {
		row.Valid = false
		row.Error = i18n.T(lang, "index.row_missing_fields")
		return row
	}
	if strings.HasPrefix(normSrc, "-") || strings.ContainsAny(normSrc, " \t\v\f") ||
		strings.HasPrefix(normDst, "-") || strings.ContainsAny(normDst, " \t\v\f") {
		row.Valid = false
		row.Error = i18n.T(lang, "index.row_invalid")
		return row
	}

	key := strings.ToLower(normSrc)
	if _, dup := seen[key]; dup {
		row.Warnings = append(row.Warnings, i18n.T(lang, "index.row_duplicate"))
	} else {
		seen[key] = struct{}{}
	}
	return row
}

func splitBulkLine(line string) []string {
	if strings.Contains(line, ",") {
		if fields, err := parseCSVLine(line, ','); err == nil {
			return fields
		}
	}
	if strings.Contains(line, ";") {
		if fields, err := parseCSVLine(line, ';'); err == nil {
			return fields
		}
	}
	if strings.Contains(line, ":") {
		return strings.Split(line, ":")
	}
	return []string{line}
}

func parseCSVLine(line string, sep rune) ([]string, error) {
	r := csv.NewReader(strings.NewReader(line))
	r.Comma = sep
	r.LazyQuotes = true
	r.TrimLeadingSpace = true
	return r.Read()
}

func isLikelyBulkHeader(fields []string) bool {
	if len(fields) < 4 {
		return false
	}
	f0 := strings.ToLower(strings.TrimSpace(fields[0]))
	f1 := strings.ToLower(strings.TrimSpace(fields[1]))
	return (f0 == "source_user" || f0 == "source_account" || f0 == "source") &&
		(f1 == "source_pass" || f1 == "source_password" || f1 == "password")
}

func safeField(fields []string, idx int) string {
	if idx < 0 || idx >= len(fields) {
		return ""
	}
	return fields[idx]
}
