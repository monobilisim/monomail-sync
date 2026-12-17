package syncer

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"imap-sync/config"
	"imap-sync/internal/i18n"
	"imap-sync/internal/imap"
	"imap-sync/internal/model"
	"imap-sync/internal/store"
)

const (
	DefaultLogDir      = "LOG_imapsync"
	DefaultMaxLogBytes = 2 * 1024 * 1024
	killGracePeriod    = 3 * time.Second
)

var reLogSafeChars = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

type SyncResult struct {
	Status               model.TaskStatus
	Phase                model.TaskPhase
	MessagesCopied       int
	CalendarEventsCopied int
	ContactsCopied       int
	BytesTransferred     int64
	LogFile              string
	ErrorCategory        model.SyncErrorCategory
	ErrorDetail          string
	ErrorHint            string
	Steps                []model.TaskStep
}

type SyncRunner interface {
	Run(ctx context.Context, task model.Task, logBasename string, onProgress func(model.TaskProgress)) SyncResult
}

type ImapsyncRunner struct {
	BinaryPath string
	LogDir     string
	Language   string
	EWSRootCAs *x509.CertPool
	DAVRootCAs *x509.CertPool
}

func NewImapsyncRunner(logDir string) *ImapsyncRunner {
	if strings.TrimSpace(logDir) == "" {
		logDir = DefaultLogDir
	}
	return &ImapsyncRunner{
		BinaryPath: "imapsync",
		LogDir:     logDir,
		Language:   config.Conf.Language,
	}
}

func containsControlOrNull(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

func ValidateTaskInputs(task model.Task) error {
	if !task.HasAnySyncScope() {
		return fmt.Errorf("invalid input: at least one sync scope must be enabled")
	}
	if task.SourceTLSMode != model.TLSModeEWS && (task.SyncCalendar || task.SyncContacts) {
		return fmt.Errorf("invalid input: calendar and contacts sync require EWS source")
	}
	if containsControlOrNull(task.SourceServer) ||
		containsControlOrNull(task.SourceAccount) ||
		containsControlOrNull(task.SourcePassword) ||
		containsControlOrNull(task.DestinationServer) ||
		containsControlOrNull(task.DestinationAccount) ||
		containsControlOrNull(task.DestinationPassword) ||
		containsControlOrNull(task.DestDAVURL) {
		return fmt.Errorf("invalid input: control characters (\\r, \\n, \\x00) are not allowed")
	}
	if err := imap.ValidateCredentialInput(task.SourceServer, task.SourceAccount, task.SourcePassword); err != nil {
		return fmt.Errorf("invalid source input: %w", err)
	}
	if strings.TrimSpace(task.DestDAVURL) != "" {
		if _, err := store.ValidateDAVURL(task.DestDAVURL); err != nil {
			return fmt.Errorf("invalid destination DAV URL: %w", err)
		}
	}
	if task.SyncMail || strings.TrimSpace(task.DestDAVURL) == "" {
		if err := imap.ValidateCredentialInput(task.DestinationServer, task.DestinationAccount, task.DestinationPassword); err != nil {
			return fmt.Errorf("invalid destination input: %w", err)
		}
	} else {
		if task.DestinationAccount == "" || task.DestinationPassword == "" ||
			strings.HasPrefix(task.DestinationAccount, "-") || strings.ContainsAny(task.DestinationAccount, " \t\v\f") {
			return fmt.Errorf("invalid destination input: invalid destination account or password")
		}
		if strings.TrimSpace(task.DestinationServer) != "" {
			if _, _, err := imap.ValidateServerAddress(task.DestinationServer, 993); err != nil {
				return fmt.Errorf("invalid destination input: %w", err)
			}
		}
	}
	if task.SourcePort < 0 || task.SourcePort > 65535 {
		return fmt.Errorf("invalid input: source port %d out of range", task.SourcePort)
	}
	if task.DestinationPort < 0 || task.DestinationPort > 65535 {
		return fmt.Errorf("invalid input: destination port %d out of range", task.DestinationPort)
	}
	return nil
}

func resolveSideEndpoint(server string, port int, tlsMode model.TLSMode) (string, int, model.TLSMode, error) {
	mode := tlsMode
	if !mode.Valid() {
		mode = model.TLSModeTLS
	}
	defPort := model.DefaultPortForTLSMode(mode)
	if port > 0 {
		defPort = port
	}
	host, resolvedPort, err := imap.ValidateServerAddress(server, defPort)
	if err != nil {
		return "", 0, "", err
	}
	if port > 0 {
		resolvedPort = port
	}
	return host, resolvedPort, mode, nil
}

func SanitizeLogBasename(taskID int64, raw string) string {
	base := filepath.Base(strings.TrimSpace(raw))
	base = reLogSafeChars.ReplaceAllString(base, "_")
	base = strings.Trim(base, "._")
	if base == "" || base == "." || base == ".." || strings.Contains(base, "..") {
		return fmt.Sprintf("task_%d_%d.log", taskID, time.Now().Unix())
	}
	if !strings.HasSuffix(strings.ToLower(base), ".log") {
		base += ".log"
	}
	return base
}

func BuildImapsyncArgs(task model.Task, passFile1, passFile2, tempDir, logDir, logBasename string) ([]string, error) {
	if err := ValidateTaskInputs(task); err != nil {
		return nil, err
	}
	if strings.TrimSpace(passFile1) == "" || strings.TrimSpace(passFile2) == "" {
		return nil, errors.New("invalid input: passfile paths are required")
	}
	if strings.TrimSpace(tempDir) == "" {
		return nil, errors.New("invalid input: tmpdir is required")
	}

	srcHost, srcPort, srcMode, err := resolveSideEndpoint(task.SourceServer, task.SourcePort, task.SourceTLSMode)
	if err != nil {
		return nil, fmt.Errorf("invalid source endpoint: %w", err)
	}
	dstHost, dstPort, dstMode, err := resolveSideEndpoint(task.DestinationServer, task.DestinationPort, task.DestTLSMode)
	if err != nil {
		return nil, fmt.Errorf("invalid destination endpoint: %w", err)
	}

	if strings.TrimSpace(logDir) == "" {
		logDir = DefaultLogDir
	}
	safeLog := SanitizeLogBasename(task.ID, logBasename)

	args := []string{
		"--host1", srcHost,
		"--user1", task.SourceAccount,
		"--passfile1", passFile1,
	}
	args = append(args, sideTLSArgs("1", srcPort, srcMode, task.SourceSkipTLSVerify)...)

	args = append(args,
		"--host2", dstHost,
		"--user2", task.DestinationAccount,
		"--passfile2", passFile2,
	)
	args = append(args, sideTLSArgs("2", dstPort, dstMode, task.DestSkipTLSVerify)...)

	args = append(args,
		"--addheader",
		"--automap",
		"--nofoldersizesatend",
		"--noexpungeaftereach",
		"--pidfile", "",
		"--tmpdir", tempDir,
		"--logdir", logDir,
		"--logfile", safeLog,
	)
	return args, nil
}

func sideTLSArgs(side string, port int, mode model.TLSMode, skipVerify bool) []string {
	verifyMode := "1"
	if skipVerify {
		verifyMode = "0"
	}

	switch mode {
	case model.TLSModeStartTLS:
		return []string{
			"--tls" + side,
			"--port" + side, strconv.Itoa(port),
			"--sslargs" + side, "SSL_verify_mode=" + verifyMode,
		}
	case model.TLSModeNone:
		return []string{
			"--nossl" + side,
			"--notls" + side,
			"--port" + side, strconv.Itoa(port),
		}
	default:
		return []string{
			"--ssl" + side,
			"--port" + side, strconv.Itoa(port),
			"--sslargs" + side, "SSL_verify_mode=" + verifyMode,
		}
	}
}

func (r *ImapsyncRunner) lang() string {
	if r != nil && r.Language != "" {
		return r.Language
	}
	return config.Conf.Language
}

func (r *ImapsyncRunner) binaryPath() string {
	if r != nil && strings.TrimSpace(r.BinaryPath) != "" {
		return r.BinaryPath
	}
	return "imapsync"
}

func (r *ImapsyncRunner) logDir() string {
	if r != nil && strings.TrimSpace(r.LogDir) != "" {
		return r.LogDir
	}
	return DefaultLogDir
}

func (r *ImapsyncRunner) Run(ctx context.Context, task model.Task, logBasename string, onProgress func(model.TaskProgress)) SyncResult {
	lang := r.lang()
	logDir := r.logDir()
	safeLog := SanitizeLogBasename(task.ID, logBasename)
	parser := NewProgressParser(task.ID, lang)

	failResult := func(err error, output string) SyncResult {
		cat, detail, hint := ClassifyErrorWithLang(output, err, lang)
		finalProg := parser.MarkFailed(detail)
		if onProgress != nil {
			onProgress(finalProg)
		}
		return SyncResult{
			Status:           model.TaskStatusError,
			Phase:            model.TaskPhaseFailed,
			MessagesCopied:   parser.MessagesCopied(),
			BytesTransferred: parser.BytesTransferred(),
			LogFile:          safeLog,
			ErrorCategory:    cat,
			ErrorDetail:      detail,
			ErrorHint:        hint,
			Steps:            finalProg.Steps,
		}
	}

	failEWSSetup := func(err error) SyncResult {
		cat, detail, hint := ClassifyErrorWithLang(err.Error(), err, lang)
		steps := FinalizeSteps(NewInitialStepsForScope(lang, task.SyncMail, task.SyncCalendar, task.SyncContacts), model.TaskStatusError, detail, lang)
		if onProgress != nil {
			onProgress(model.TaskProgress{TaskID: task.ID, Phase: model.TaskPhaseFailed, Steps: steps})
		}
		return SyncResult{
			Status:        model.TaskStatusError,
			Phase:         model.TaskPhaseFailed,
			LogFile:       safeLog,
			ErrorCategory: cat,
			ErrorDetail:   detail,
			ErrorHint:     hint,
			Steps:         steps,
		}
	}

	if err := ValidateTaskInputs(task); err != nil {
		if task.SourceTLSMode == model.TLSModeEWS {
			return failEWSSetup(err)
		}
		return failResult(err, err.Error())
	}

	if err := os.MkdirAll(logDir, 0750); err != nil {
		dirErr := fmt.Errorf("create logdir: %w", err)
		if task.SourceTLSMode == model.TLSModeEWS {
			return failEWSSetup(dirErr)
		}
		return failResult(dirErr, "")
	}

	if task.SourceTLSMode == model.TLSModeEWS {
		return r.runEWSMigration(ctx, task, safeLog, onProgress)
	}

	tempDir, err := os.MkdirTemp("", "mms-task-*")
	if err != nil {
		return failResult(fmt.Errorf("create temp dir: %w", err), "")
	}
	defer func() { _ = os.RemoveAll(tempDir) }()
	if err := os.Chmod(tempDir, 0700); err != nil {
		return failResult(fmt.Errorf("chmod temp dir: %w", err), "")
	}

	passFile1 := filepath.Join(tempDir, "pass1")
	passFile2 := filepath.Join(tempDir, "pass2")
	if err := os.WriteFile(passFile1, []byte(task.SourcePassword), 0600); err != nil {
		return failResult(fmt.Errorf("write passfile1: %w", err), "")
	}
	if err := os.WriteFile(passFile2, []byte(task.DestinationPassword), 0600); err != nil {
		return failResult(fmt.Errorf("write passfile2: %w", err), "")
	}

	args, err := BuildImapsyncArgs(task, passFile1, passFile2, tempDir, logDir, safeLog)
	if err != nil {
		return failResult(err, err.Error())
	}

	if ctx.Err() != nil {
		detail := i18n.StepLabel(lang, "cancelled")
		finalProg := parser.MarkCancelled(detail)
		if onProgress != nil {
			onProgress(finalProg)
		}
		return SyncResult{
			Status:  model.TaskStatusCancelled,
			Phase:   model.TaskPhaseCancelled,
			LogFile: safeLog,
			Steps:   finalProg.Steps,
		}
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		return failResult(fmt.Errorf("create output pipe: %w", err), "")
	}

	cmd := exec.Command(r.binaryPath(), args...)
	cmd.Stdout = pw
	cmd.Stderr = pw
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return failResult(fmt.Errorf("start %s: %w", r.binaryPath(), err), "")
	}
	_ = pw.Close()

	if onProgress != nil {
		onProgress(parser.Progress())
	}

	var (
		parseWg sync.WaitGroup
		waitCh  = make(chan error, 1)
	)
	parseWg.Add(1)
	go func() {
		defer parseWg.Done()
		defer func() { _ = pr.Close() }()
		scanStream(pr, func(line string) {
			if parser.ParseOutputLine(line) && onProgress != nil {
				onProgress(parser.Progress())
			}
		})
	}()

	go func() {
		waitCh <- cmd.Wait()
	}()

	var waitErr error
	cancelled := false
	select {
	case waitErr = <-waitCh:
	case <-ctx.Done():
		cancelled = true
		pgid := cmd.Process.Pid
		_ = syscall.Kill(-pgid, syscall.SIGTERM)

		timer := time.NewTimer(killGracePeriod)
		select {
		case waitErr = <-waitCh:
			timer.Stop()
		case <-timer.C:
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			waitErr = <-waitCh
		}
	}

	parseWg.Wait()

	if cancelled {
		detail := i18n.StepLabel(lang, "cancelled")
		finalProg := parser.MarkCancelled(detail)
		if onProgress != nil {
			onProgress(finalProg)
		}
		return SyncResult{
			Status:           model.TaskStatusCancelled,
			Phase:            model.TaskPhaseCancelled,
			MessagesCopied:   parser.MessagesCopied(),
			BytesTransferred: parser.BytesTransferred(),
			LogFile:          safeLog,
			Steps:            finalProg.Steps,
		}
	}

	if waitErr != nil {
		return failResult(waitErr, parser.ErrorText())
	}

	finalProg := parser.MarkCompleted()
	if onProgress != nil {
		onProgress(finalProg)
	}
	return SyncResult{
		Status:           model.TaskStatusDone,
		Phase:            model.TaskPhaseCompleted,
		MessagesCopied:   parser.MessagesCopied(),
		BytesTransferred: parser.BytesTransferred(),
		LogFile:          safeLog,
		Steps:            finalProg.Steps,
	}
}

func scanStream(r io.Reader, onLine func(string)) {
	const maxLine = 1024 * 1024
	buf := make([]byte, 0, 64*1024)
	tmp := make([]byte, 16*1024)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			for {
				idx := -1
				for i, b := range buf {
					if b == '\n' || b == '\r' {
						idx = i
						break
					}
				}
				if idx < 0 {
					break
				}
				line := string(buf[:idx])
				buf = buf[idx+1:]
				if strings.TrimSpace(line) != "" {
					onLine(line)
				}
			}
			if len(buf) > maxLine {
				onLine(string(buf))
				buf = buf[:0]
			}
		}
		if err != nil {
			if len(buf) > 0 {
				line := string(buf)
				if strings.TrimSpace(line) != "" {
					onLine(line)
				}
			}
			return
		}
	}
}

func ReadTaskLog(logDir, logFile string, maxBytes int64) (string, error) {
	if strings.TrimSpace(logDir) == "" {
		logDir = DefaultLogDir
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxLogBytes
	}

	trimmed := strings.TrimSpace(logFile)
	if trimmed == "" {
		return "", errors.New("log file name is required")
	}
	if containsControlOrNull(trimmed) {
		return "", errors.New("invalid log file name")
	}
	if filepath.IsAbs(trimmed) || strings.ContainsAny(trimmed, `/\`) {
		return "", errors.New("path traversal in log file name is not allowed")
	}
	cleanName := filepath.Clean(trimmed)
	if cleanName == "." || cleanName == ".." || strings.Contains(cleanName, "..") || filepath.Base(cleanName) != cleanName {
		return "", errors.New("path traversal in log file name is not allowed")
	}

	absDir, err := filepath.Abs(filepath.Clean(logDir))
	if err != nil {
		return "", fmt.Errorf("resolve log dir: %w", err)
	}
	target := filepath.Join(absDir, cleanName)
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("resolve log file: %w", err)
	}

	rel, err := filepath.Rel(absDir, absTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.ContainsAny(rel, `/\`) {
		return "", errors.New("log path escapes log directory")
	}

	info, err := os.Lstat(absTarget)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("symlink log files are not allowed")
	}
	if info.IsDir() {
		return "", errors.New("log path is a directory")
	}

	f, err := os.Open(absTarget)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	if info.Size() <= maxBytes {
		data, err := io.ReadAll(io.LimitReader(f, maxBytes))
		if err != nil {
			return "", err
		}
		return string(data), nil
	}

	offset := info.Size() - maxBytes
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return "", err
	}
	return "... [truncated earlier log lines] ...\n" + string(data), nil
}
