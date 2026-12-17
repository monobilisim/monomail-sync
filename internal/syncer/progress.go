package syncer

import (
	"bufio"
	"context"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"imap-sync/config"
	"imap-sync/internal/i18n"
	"imap-sync/internal/model"
)

var stepOrder = []string{
	"queued",
	"connecting",
	"scanning",
	"syncing",
	"verifying",
	"result",
}

var (
	reConnectingLine    = regexp.MustCompile(`(?i)(Host[12]:\s*connecting|Connecting to host|Using Mail::IMAPClient|Host[12]:\s*SSL default mode|Host[12]\s+connected)`)
	reScanningLine      = regexp.MustCompile(`(?i)(Host[12]:\s*found\s+\d+\s+folders|Host[12]\s+Nb\s+messages:|Host[12]\s+Nb\s+folders:|Calculating|Checking folders|Listing folders)`)
	reFoldersFound      = regexp.MustCompile(`Host1:\s*found\s+(\d+)\s+folders`)
	reHost1FolderSizing = regexp.MustCompile(`^Host1\s+folder\s+(\d+)/(\d+)\s+\[(.+?)\]`)
	reTotalMsgs         = regexp.MustCompile(`Host1\s+Nb\s+messages:\s+(\d+)\s+messages`)
	reFolderLine        = regexp.MustCompile(`^Folder\s+(\d+)/(\d+)\s+\[(.+?)\]`)
	reMsgsLeft          = regexp.MustCompile(`(\d+)/(\d+)\s+msgs left`)
	reSpeed             = regexp.MustCompile(`([\d.]+)\s+msgs/s`)
	reCopied            = regexp.MustCompile(`([\d.]+)\s+(B|KiB|MiB|GiB|TiB)\s+copied`)
	reEtaSecs           = regexp.MustCompile(`\s+(\d+)\s+s\s+\d+/\d+\s+msgs left`)
	reMsgCopied         = regexp.MustCompile(`^\s*msg\s+\S+\s+copied\s+to`)
	reVerifyingLine     = regexp.MustCompile(`(?i)(Statistics|Messages transferred\s*:|Total bytes transferred\s*:|The sync is finished|Exiting with return value\s+0\b)`)
	reStatsMsgs         = regexp.MustCompile(`Messages transferred\s*:\s*(\d+)`)
	reStatsBytes        = regexp.MustCompile(`Total bytes transferred\s*:\s*(\d+)`)
	reErrorLine         = regexp.MustCompile(`(?i)(Host[12]\s+failure:|ERR_[A-Z0-9_]+|Error login on|AUTHENTICATIONFAILED|Invalid credentials|Can not go to tls|can not open imap connection|OVERQUOTA|Quota limit|Mailbox is full|could not append|could not fetch|certificate verify failed|SSL connect attempt failed|Connection refused|timed out|no such host|x509:)`)
)

func stepLabel(normLang, key string) string {
	if key == "result" {
		if normLang == "tr" {
			return "Sonuç"
		}
		return "Result"
	}
	lbl := i18n.StepLabel(normLang, key)
	if lbl != key {
		return lbl
	}
	switch key {
	case "sync_mail":
		if normLang == "tr" {
			return "E-posta Aktarımı"
		}
		return "Mail Sync"
	case "sync_calendar":
		if normLang == "tr" {
			return "Takvim Aktarımı"
		}
		return "Calendar Sync"
	case "sync_contacts":
		if normLang == "tr" {
			return "Kişiler Aktarımı"
		}
		return "Contacts Sync"
	default:
		return key
	}
}

func buildStepsFromOrder(lang string, order []string) []model.TaskStep {
	if lang == "" {
		lang = config.Conf.Language
	}
	normLang := i18n.NormalizeLang(lang)
	now := time.Now().Unix()
	steps := make([]model.TaskStep, 0, len(order))
	for _, key := range order {
		status := "pending"
		var ts int64
		if key == "queued" {
			status = "running"
			ts = now
		}
		steps = append(steps, model.TaskStep{
			Key:       key,
			Label:     stepLabel(normLang, key),
			Status:    status,
			Timestamp: ts,
		})
	}
	return steps
}

func NewInitialSteps(lang string) []model.TaskStep {
	return buildStepsFromOrder(lang, stepOrder)
}

func NewInitialStepsForScope(lang string, syncMail, syncCalendar, syncContacts bool) []model.TaskStep {
	order := make([]string, 0, 8)
	order = append(order, "queued", "connecting", "scanning")
	if syncMail {
		order = append(order, "sync_mail")
	}
	if syncCalendar {
		order = append(order, "sync_calendar")
	}
	if syncContacts {
		order = append(order, "sync_contacts")
	}
	order = append(order, "verifying", "result")
	return buildStepsFromOrder(lang, order)
}

func cloneSteps(steps []model.TaskStep) []model.TaskStep {
	out := make([]model.TaskStep, len(steps))
	copy(out, steps)
	return out
}

func advanceStepsToPhase(steps []model.TaskStep, targetKey, detail string, now int64) []model.TaskStep {
	out := cloneSteps(steps)
	targetIdx := -1
	for i, s := range out {
		if s.Key == targetKey {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return out
	}

	for i := range out {
		if i < targetIdx {
			if out[i].Status == "failed" {
				continue
			}
			if out[i].Status == "pending" || out[i].Status == "running" {
				out[i].Status = "completed"
				if out[i].Timestamp == 0 {
					out[i].Timestamp = now
				}
			}
		} else if i == targetIdx {
			if out[i].Status == "completed" || out[i].Status == "failed" {
				continue
			}
			out[i].Status = "running"
			if out[i].Timestamp == 0 {
				out[i].Timestamp = now
			}
			if detail != "" {
				out[i].Detail = detail
			}
		}
	}
	return out
}

func markStepFailed(steps []model.TaskStep, key, detail string, now int64) []model.TaskStep {
	out := cloneSteps(steps)
	for i := range out {
		if out[i].Key == key {
			out[i].Status = "failed"
			out[i].Timestamp = now
			if detail != "" {
				out[i].Detail = detail
			}
			break
		}
	}
	return out
}

func markStepCompleted(steps []model.TaskStep, key, detail string, now int64) []model.TaskStep {
	out := cloneSteps(steps)
	for i := range out {
		if out[i].Key == key {
			if out[i].Status != "failed" {
				out[i].Status = "completed"
			}
			if out[i].Timestamp == 0 {
				out[i].Timestamp = now
			}
			if detail != "" {
				out[i].Detail = detail
			}
			break
		}
	}
	return out
}

func FinalizeSteps(steps []model.TaskStep, status model.TaskStatus, detail, lang string) []model.TaskStep {
	if lang == "" {
		lang = config.Conf.Language
	}
	normLang := i18n.NormalizeLang(lang)
	if len(steps) == 0 {
		steps = NewInitialSteps(normLang)
	}
	out := cloneSteps(steps)
	now := time.Now().Unix()

	switch status {
	case model.TaskStatusDone:
		for i := range out {
			if out[i].Key == "result" {
				out[i].Status = "completed"
				out[i].Label = i18n.StepLabel(normLang, "completed")
				if detail != "" {
					out[i].Detail = detail
				}
				if out[i].Timestamp == 0 {
					out[i].Timestamp = now
				}
				continue
			}
			if out[i].Status != "failed" {
				out[i].Status = "completed"
			}
			if out[i].Timestamp == 0 {
				out[i].Timestamp = now
			}
		}
	case model.TaskStatusCancelled:
		for i := range out {
			if out[i].Key == "result" {
				out[i].Label = i18n.StepLabel(normLang, "cancelled")
				out[i].Status = "failed"
				out[i].Detail = detail
				out[i].Timestamp = now
				continue
			}
			switch out[i].Status {
			case "running":
				out[i].Status = "failed"
				if out[i].Timestamp == 0 {
					out[i].Timestamp = now
				}
			case "pending":
				out[i].Status = "skipped"
			}
		}
	default:
		for i := range out {
			if out[i].Key == "result" {
				out[i].Label = i18n.StepLabel(normLang, "failed")
				out[i].Status = "failed"
				out[i].Detail = detail
				out[i].Timestamp = now
				continue
			}
			switch out[i].Status {
			case "running":
				out[i].Status = "failed"
				if detail != "" && out[i].Detail == "" {
					out[i].Detail = detail
				}
				if out[i].Timestamp == 0 {
					out[i].Timestamp = now
				}
			case "pending":
				out[i].Status = "skipped"
			}
		}
	}
	return out
}

type ProgressParser struct {
	taskID           int64
	lang             string
	progress         model.TaskProgress
	messagesCopied   int
	bytesTransferred int64
	recentErrors     []string
	allLines         []string
}

func NewProgressParser(taskID int64, lang string) *ProgressParser {
	if lang == "" {
		lang = config.Conf.Language
	}
	steps := NewInitialSteps(lang)
	steps = advanceStepsToPhase(steps, "connecting", "", time.Now().Unix())
	return &ProgressParser{
		taskID: taskID,
		lang:   lang,
		progress: model.TaskProgress{
			TaskID: taskID,
			Phase:  model.TaskPhaseConnecting,
			Steps:  steps,
		},
	}
}

func (p *ProgressParser) Progress() model.TaskProgress {
	cp := p.progress
	cp.Steps = cloneSteps(p.progress.Steps)
	return cp
}

func (p *ProgressParser) MessagesCopied() int {
	return p.messagesCopied
}

func (p *ProgressParser) BytesTransferred() int64 {
	return p.bytesTransferred
}

func (p *ProgressParser) OutputText() string {
	return strings.Join(p.allLines, "\n")
}

func (p *ProgressParser) ErrorText() string {
	if len(p.recentErrors) > 0 {
		return strings.Join(p.recentErrors, "\n")
	}
	return p.OutputText()
}

// ParseOutputLine processes one line of imapsync stdout/stderr and returns whether progress changed.
func (p *ProgressParser) ParseOutputLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}

	const maxStoredLines = 500
	if len(p.allLines) >= maxStoredLines {
		copy(p.allLines, p.allLines[1:])
		p.allLines[len(p.allLines)-1] = trimmed
	} else {
		p.allLines = append(p.allLines, trimmed)
	}

	if reErrorLine.MatchString(trimmed) {
		if len(p.recentErrors) < 20 {
			p.recentErrors = append(p.recentErrors, trimmed)
		}
	}

	now := time.Now().Unix()
	changed := false

	if m := reStatsMsgs.FindStringSubmatch(trimmed); m != nil {
		if v, err := strconv.Atoi(m[1]); err == nil {
			p.messagesCopied = v
		}
		p.setPhase(model.TaskPhaseVerifying, "verifying", "", now)
		return true
	}

	if m := reStatsBytes.FindStringSubmatch(trimmed); m != nil {
		if v, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			p.bytesTransferred = v
		}
		p.setPhase(model.TaskPhaseVerifying, "verifying", "", now)
		return true
	}

	if reVerifyingLine.MatchString(trimmed) {
		p.setPhase(model.TaskPhaseVerifying, "verifying", "", now)
		return true
	}

	if m := reFoldersFound.FindStringSubmatch(trimmed); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			p.progress.FoldersTotal = n
		}
		p.setPhase(model.TaskPhaseScanning, "scanning", "", now)
		return true
	}

	if m := reHost1FolderSizing.FindStringSubmatch(trimmed); m != nil {
		done, _ := strconv.Atoi(m[1])
		total, _ := strconv.Atoi(m[2])
		p.progress.FoldersDone = done
		p.progress.FoldersTotal = total
		p.progress.CurrentFolder = m[3]
		p.setPhase(model.TaskPhaseScanning, "scanning", m[3], now)
		return true
	}

	if m := reTotalMsgs.FindStringSubmatch(trimmed); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			p.progress.MsgsTotal = n
		}
		p.setPhase(model.TaskPhaseScanning, "scanning", "", now)
		return true
	}

	if reScanningLine.MatchString(trimmed) {
		p.setPhase(model.TaskPhaseScanning, "scanning", "", now)
		return true
	}

	if m := reFolderLine.FindStringSubmatch(trimmed); m != nil {
		done, _ := strconv.Atoi(m[1])
		total, _ := strconv.Atoi(m[2])
		if done > 0 {
			p.progress.FoldersDone = done - 1
		}
		p.progress.FoldersTotal = total
		p.progress.CurrentFolder = m[3]
		p.setPhase(model.TaskPhaseSyncing, "syncing", m[3], now)
		return true
	}

	if strings.Contains(trimmed, "msgs left") {
		p.setPhase(model.TaskPhaseSyncing, "syncing", p.progress.CurrentFolder, now)
		if m := reMsgsLeft.FindStringSubmatch(trimmed); m != nil {
			left, _ := strconv.Atoi(m[1])
			total, _ := strconv.Atoi(m[2])
			p.progress.MsgsTotal = total
			if total >= left {
				p.progress.MsgsDone = total - left
			}
			if total > 0 {
				pct := p.progress.MsgsDone * 100 / total
				if pct < 0 {
					pct = 0
				}
				if pct > 99 {
					pct = 99
				}
				p.progress.Percent = pct
			}
		}
		if m := reSpeed.FindStringSubmatch(trimmed); m != nil {
			p.progress.Speed = m[1] + " msgs/s"
		}
		if m := reCopied.FindStringSubmatch(trimmed); m != nil {
			p.progress.BytesCopied = m[1] + " " + m[2]
		}
		if m := reEtaSecs.FindStringSubmatch(trimmed); m != nil {
			p.progress.EtaSeconds, _ = strconv.Atoi(m[1])
		}
		return true
	}

	if reMsgCopied.MatchString(trimmed) {
		p.messagesCopied++
		p.setPhase(model.TaskPhaseSyncing, "syncing", p.progress.CurrentFolder, now)
		return true
	}

	if reConnectingLine.MatchString(trimmed) {
		if p.progress.Phase == model.TaskPhaseQueued || p.progress.Phase == model.TaskPhaseConnecting {
			p.setPhase(model.TaskPhaseConnecting, "connecting", "", now)
			changed = true
		}
	}

	return changed
}

func (p *ProgressParser) setPhase(phase model.TaskPhase, stepKey, detail string, now int64) {
	if p.phaseRank(phase) >= p.phaseRank(p.progress.Phase) {
		p.progress.Phase = phase
		p.progress.Steps = advanceStepsToPhase(p.progress.Steps, stepKey, detail, now)
	}
}

func (p *ProgressParser) phaseRank(phase model.TaskPhase) int {
	switch phase {
	case model.TaskPhaseQueued:
		return 0
	case model.TaskPhaseValidating:
		return 1
	case model.TaskPhaseConnecting:
		return 2
	case model.TaskPhaseScanning:
		return 3
	case model.TaskPhaseSyncing:
		return 4
	case model.TaskPhaseVerifying:
		return 5
	case model.TaskPhaseCompleted, model.TaskPhaseFailed, model.TaskPhaseCancelled:
		return 6
	default:
		return 0
	}
}

func (p *ProgressParser) MarkCompleted() model.TaskProgress {
	p.progress.Phase = model.TaskPhaseCompleted
	p.progress.Percent = 100
	if p.progress.FoldersTotal > 0 {
		p.progress.FoldersDone = p.progress.FoldersTotal
	}
	if p.progress.MsgsTotal > 0 && p.progress.MsgsDone < p.progress.MsgsTotal {
		p.progress.MsgsDone = p.progress.MsgsTotal
	}
	p.progress.EtaSeconds = 0
	p.progress.Steps = FinalizeSteps(p.progress.Steps, model.TaskStatusDone, "", p.lang)
	return p.Progress()
}

func (p *ProgressParser) MarkFailed(detail string) model.TaskProgress {
	p.progress.Phase = model.TaskPhaseFailed
	if p.progress.Percent >= 100 {
		p.progress.Percent = 99
	}
	p.progress.Steps = FinalizeSteps(p.progress.Steps, model.TaskStatusError, detail, p.lang)
	return p.Progress()
}

func (p *ProgressParser) MarkCancelled(detail string) model.TaskProgress {
	p.progress.Phase = model.TaskPhaseCancelled
	if p.progress.Percent >= 100 {
		p.progress.Percent = 99
	}
	p.progress.Steps = FinalizeSteps(p.progress.Steps, model.TaskStatusCancelled, detail, p.lang)
	return p.Progress()
}

func ParseOutputStream(taskID int64, r io.Reader, passthrough io.Writer, onProgress func(model.TaskProgress)) *ProgressParser {
	parser := NewProgressParser(taskID, config.Conf.Language)
	if onProgress != nil {
		onProgress(parser.Progress())
	}

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if passthrough != nil {
			_, _ = passthrough.Write([]byte(line + "\n"))
		}
		if parser.ParseOutputLine(line) && onProgress != nil {
			onProgress(parser.Progress())
		}
	}
	return parser
}

func ClassifyError(output string, err error) (model.SyncErrorCategory, string, string) {
	return ClassifyErrorWithLang(output, err, config.Conf.Language)
}

func ClassifyErrorWithLang(output string, err error, lang string) (model.SyncErrorCategory, string, string) {
	if lang == "" {
		lang = config.Conf.Language
	}
	combined := strings.TrimSpace(output)
	if err != nil {
		if combined != "" {
			combined = combined + "\n" + err.Error()
		} else {
			combined = err.Error()
		}
	}

	lower := strings.ToLower(combined)
	detail := extractCleanErrorDetail(output, err)

	var cat model.SyncErrorCategory
	switch {
	case err != nil && errors.Is(err, context.Canceled):
		cat = model.ErrorCategorySystem
	case containsAny(lower,
		"err_authentication_failure",
		"error login on",
		"authenticationfailed",
		"invalid credentials",
		"authentication failed",
		"login failed",
		"bad credentials",
		"user is authenticated but not connected",
		"application-specific password required",
		"web login required",
	):
		cat = model.ErrorCategoryAuth
	case containsAny(lower,
		"err_exit_tls_failure",
		"can not go to tls encryption",
		"ssl connect attempt failed",
		"certificate verify failed",
		"unable to get local issuer certificate",
		"self signed certificate",
		"self-signed certificate",
		"x509:",
		"tls:",
		"ews tls failed",
		"dav tls failed",
		"handshake failure",
		"wrong version number",
	):
		cat = model.ErrorCategoryTLS
	case containsAny(lower,
		"overquota",
		"err_overquota",
		"quota limit",
		"mailbox is full",
		"not enough disk quota",
		"exceeded storage",
		"insufficient storage",
		"maximum size of appendable message",
		"maximum message size exceeded",
		"too many simultaneous connections",
		"rate limit",
		"throttl",
	):
		cat = model.ErrorCategoryQuota
	case containsAny(lower,
		"err_connection_failure",
		"can not open imap connection",
		"ews connection failed",
		"dav connection failed",
		"ews server busy",
		"unable to connect",
		"connection refused",
		"connection timed out",
		"timed out",
		"i/o timeout",
		"no such host",
		"name or service not known",
		"temporary failure in name resolution",
		"network is unreachable",
		"connection reset by peer",
		"broken pipe",
		"eof",
	):
		cat = model.ErrorCategoryNetwork
	case containsAny(lower,
		"executable file not found",
		"no space left on device",
		"permission denied",
		"invalid input",
		"control characters",
		"passfile",
		"create temp dir",
		"signal: killed",
		"signal: terminated",
	):
		cat = model.ErrorCategorySystem
	default:
		cat = model.ErrorCategoryUnknown
	}

	hint := i18n.ErrorHint(lang, string(cat))
	return cat, detail, hint
}

func containsAny(haystack string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}
	return false
}

func isBoilerplateExitLine(line string) bool {
	lower := strings.ToLower(strings.TrimSpace(line))
	return strings.HasPrefix(lower, "exiting with return value") ||
		strings.HasPrefix(lower, "removing pidfile") ||
		strings.HasPrefix(lower, "log file is ")
}

func truncateDetail(line string) string {
	if len(line) > 300 {
		return line[:300]
	}
	return line
}

func extractCleanErrorDetail(output string, err error) string {
	lines := strings.Split(output, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || isBoilerplateExitLine(line) {
			continue
		}
		lower := strings.ToLower(line)
		if reErrorLine.MatchString(line) || strings.Contains(lower, "error") || strings.Contains(lower, "failure") || strings.Contains(lower, "failed") {
			return truncateDetail(line)
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" && !isBoilerplateExitLine(line) {
			return truncateDetail(line)
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return truncateDetail(line)
		}
	}
	if err != nil {
		return truncateDetail(strings.TrimSpace(err.Error()))
	}
	return "unknown sync error"
}
