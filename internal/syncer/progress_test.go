package syncer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"imap-sync/config"
	"imap-sync/internal/model"
)

func TestProgressParserPhasesAndPercentClamping(t *testing.T) {
	p := NewProgressParser(42, "en")
	init := p.Progress()
	if init.Phase != model.TaskPhaseConnecting {
		t.Fatalf("expected initial phase connecting, got %s", init.Phase)
	}
	if len(init.Steps) != 6 {
		t.Fatalf("expected 6 steps, got %d", len(init.Steps))
	}

	lines := []string{
		"Host1: found 5 folders.",
		"Host1 Nb messages:         100 messages",
		"Folder 2/5 [INBOX.Sent]",
		"ETA: 2026-12-17 10:00:00  15 s  25/100 msgs left  5.2 msgs/s  10.5 MiB copied",
		"ETA: 2026-12-17 10:00:15   0 s  0/100 msgs left  8.0 msgs/s  40.0 MiB copied",
		"Statistics",
		"Messages transferred                    : 100",
		"Total bytes transferred                 : 41943040",
	}

	for _, line := range lines {
		p.ParseOutputLine(line)
	}

	mid := p.Progress()
	if mid.Phase != model.TaskPhaseVerifying {
		t.Fatalf("expected verifying phase, got %s", mid.Phase)
	}
	if mid.Percent != 99 {
		t.Fatalf("expected percent clamped at 99 before completion, got %d", mid.Percent)
	}
	if mid.CurrentFolder != "INBOX.Sent" {
		t.Fatalf("expected current folder INBOX.Sent, got %q", mid.CurrentFolder)
	}
	if mid.FoldersDone != 1 || mid.FoldersTotal != 5 {
		t.Fatalf("expected folders 1/5, got %d/%d", mid.FoldersDone, mid.FoldersTotal)
	}
	if mid.MsgsDone != 100 || mid.MsgsTotal != 100 {
		t.Fatalf("expected msgs 100/100, got %d/%d", mid.MsgsDone, mid.MsgsTotal)
	}
	if mid.Speed != "8.0 msgs/s" || mid.BytesCopied != "40.0 MiB" {
		t.Fatalf("unexpected speed/bytes: %q / %q", mid.Speed, mid.BytesCopied)
	}
	if p.MessagesCopied() != 100 || p.BytesTransferred() != 41943040 {
		t.Fatalf("unexpected stats: copied=%d bytes=%d", p.MessagesCopied(), p.BytesTransferred())
	}

	done := p.MarkCompleted()
	if done.Phase != model.TaskPhaseCompleted || done.Percent != 100 {
		t.Fatalf("expected completed 100%%, got phase=%s pct=%d", done.Phase, done.Percent)
	}
	for _, s := range done.Steps {
		if s.Status != "completed" {
			t.Fatalf("expected step %s completed, got %s", s.Key, s.Status)
		}
	}
}

func TestProgressParserFolderSizingLine(t *testing.T) {
	p := NewProgressParser(9, "tr")
	if !p.ParseOutputLine("Host1 folder   16/53 [INBOX/Test] Size:  23494899 Messages: 80 Biggest: 2727386") {
		t.Fatal("expected sizing line to report progress change")
	}
	snap := p.Progress()
	if snap.Phase != model.TaskPhaseScanning || snap.FoldersDone != 16 || snap.FoldersTotal != 53 || snap.CurrentFolder != "INBOX/Test" {
		t.Fatalf("unexpected sizing snapshot: %+v", snap)
	}
}

func TestProgressParserFailedAndCancelledSteps(t *testing.T) {
	p := NewProgressParser(7, "tr")
	p.ParseOutputLine("Host1: found 3 folders.")
	failed := p.MarkFailed("auth failed")
	if failed.Phase != model.TaskPhaseFailed {
		t.Fatalf("expected failed phase, got %s", failed.Phase)
	}

	stepMap := make(map[string]model.TaskStep)
	for _, s := range failed.Steps {
		stepMap[s.Key] = s
	}
	if stepMap["queued"].Status != "completed" || stepMap["connecting"].Status != "completed" {
		t.Fatalf("expected queued and connecting completed: %+v", stepMap)
	}
	if stepMap["scanning"].Status != "failed" {
		t.Fatalf("expected scanning failed, got %s", stepMap["scanning"].Status)
	}
	if stepMap["syncing"].Status != "skipped" || stepMap["verifying"].Status != "skipped" {
		t.Fatalf("expected syncing and verifying skipped: %+v", stepMap)
	}
	if stepMap["result"].Status != "failed" {
		t.Fatalf("expected result failed, got %s", stepMap["result"].Status)
	}

	p2 := NewProgressParser(8, "en")
	cancelled := p2.MarkCancelled("User cancelled")
	if cancelled.Phase != model.TaskPhaseCancelled {
		t.Fatalf("expected cancelled phase, got %s", cancelled.Phase)
	}
}

func TestClassifyError(t *testing.T) {
	cases := []struct {
		name   string
		output string
		err    error
		want   model.SyncErrorCategory
	}{
		{
			name:   "auth failure",
			output: "Host1 failure: Error login on [imap.gmail.com] with user [a@b.com]: NO [AUTHENTICATIONFAILED] Invalid credentials",
			err:    errors.New("exit status 1"),
			want:   model.ErrorCategoryAuth,
		},
		{
			name:   "tls failure",
			output: "Host2 failure: Can not go to tls encryption on host2 [mail.corp.local]: certificate verify failed",
			err:    errors.New("exit status 1"),
			want:   model.ErrorCategoryTLS,
		},
		{
			name:   "network timeout",
			output: "Host1 failure: can not open imap connection on host1 [imap.old.com]: connection timed out",
			err:    errors.New("exit status 1"),
			want:   model.ErrorCategoryNetwork,
		},
		{
			name:   "quota",
			output: "Err: could not append msg: NO [OVERQUOTA] Mailbox is full",
			err:    errors.New("exit status 1"),
			want:   model.ErrorCategoryQuota,
		},
		{
			name:   "system missing binary",
			output: "",
			err:    errors.New("exec: \"imapsync\": executable file not found in $PATH"),
			want:   model.ErrorCategorySystem,
		},
		{
			name:   "unknown",
			output: "some unexpected server response",
			err:    errors.New("exit status 42"),
			want:   model.ErrorCategoryUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cat, detail, hint := ClassifyErrorWithLang(tc.output, tc.err, "en")
			if cat != tc.want {
				t.Fatalf("expected category %s, got %s (detail=%q)", tc.want, cat, detail)
			}
			if detail == "" {
				t.Fatalf("expected non-empty detail")
			}
			if hint == "" || strings.HasPrefix(hint, "errors.") {
				t.Fatalf("expected resolved localized hint, got %q", hint)
			}
		})
	}
}

func TestBuildImapsyncArgsAndValidation(t *testing.T) {
	baseTask := model.Task{
		ID:                  12,
		SourceAccount:       "ali@old.com",
		SourceServer:        "imap.old.com",
		SourcePort:          993,
		SourceTLSMode:       model.TLSModeTLS,
		SourceSkipTLSVerify: false,
		SourcePassword:      "src-secret",
		DestinationAccount:  "ali@new.com",
		DestinationServer:   "imap.new.com",
		DestinationPort:     143,
		DestTLSMode:         model.TLSModeStartTLS,
		DestSkipTLSVerify:   true,
		DestinationPassword: "dst-secret",
		SyncMail:            true,
	}

	args, err := BuildImapsyncArgs(baseTask, "/tmp/t/pass1", "/tmp/t/pass2", "/tmp/t", "LOG_imapsync", "task_12.log")
	if err != nil {
		t.Fatalf("BuildImapsyncArgs failed: %v", err)
	}

	joined := strings.Join(args, " ")
	if strings.Contains(joined, "--password1") || strings.Contains(joined, "--password2") {
		t.Fatalf("CLI args MUST NOT contain --password1/--password2: %s", joined)
	}
	if strings.Contains(joined, "src-secret") || strings.Contains(joined, "dst-secret") {
		t.Fatalf("CLI args MUST NOT expose plaintext passwords: %s", joined)
	}

	expectedPairs := [][]string{
		{"--host1", "imap.old.com"},
		{"--user1", "ali@old.com"},
		{"--passfile1", "/tmp/t/pass1"},
		{"--ssl1", "--port1", "993", "--sslargs1", "SSL_verify_mode=1"},
		{"--host2", "imap.new.com"},
		{"--user2", "ali@new.com"},
		{"--passfile2", "/tmp/t/pass2"},
		{"--tls2", "--port2", "143", "--sslargs2", "SSL_verify_mode=0"},
		{"--addheader", "--automap", "--nofoldersizesatend", "--noexpungeaftereach"},
		{"--pidfile", ""},
		{"--tmpdir", "/tmp/t"},
		{"--logdir", "LOG_imapsync"},
		{"--logfile", "task_12.log"},
	}
	for _, seq := range expectedPairs {
		if !containsSubslice(args, seq) {
			t.Fatalf("expected arg sequence %v in %v", seq, args)
		}
	}

	noneTask := baseTask
	noneTask.SourceTLSMode = model.TLSModeNone
	noneTask.SourcePort = 1143
	noneArgs, err := BuildImapsyncArgs(noneTask, "/tmp/t/pass1", "/tmp/t/pass2", "/tmp/t", "LOG_imapsync", "../escape.log")
	if err != nil {
		t.Fatalf("BuildImapsyncArgs none mode failed: %v", err)
	}
	if !containsSubslice(noneArgs, []string{"--nossl1", "--notls1", "--port1", "1143"}) {
		t.Fatalf("expected --nossl1 --notls1 --port1 1143, got %v", noneArgs)
	}
	if slices.Contains(noneArgs, "../escape.log") {
		t.Fatalf("logfile should be sanitized to basename, got %v", noneArgs)
	}

	invalidCases := []struct {
		name   string
		mutate func(*model.Task)
	}{
		{"cr in password", func(tk *model.Task) { tk.SourcePassword = "a\rb" }},
		{"lf in account", func(tk *model.Task) { tk.SourceAccount = "a\nb@old.com" }},
		{"null in server", func(tk *model.Task) { tk.DestinationServer = "imap.new.com\x00" }},
		{"leading dash in server", func(tk *model.Task) { tk.SourceServer = "--host2" }},
		{"leading dash in account", func(tk *model.Task) { tk.DestinationAccount = "--evil" }},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			bad := baseTask
			tc.mutate(&bad)
			if _, err := BuildImapsyncArgs(bad, "/tmp/t/pass1", "/tmp/t/pass2", "/tmp/t", "LOG_imapsync", "x.log"); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func containsSubslice(haystack, needle []string) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	for i := 0; i <= len(haystack)-len(needle); i++ {
		if slices.Equal(haystack[i:i+len(needle)], needle) {
			return true
		}
	}
	return false
}

func TestImapsyncRunnerPassfilePermissionsCleanupAndCancel(t *testing.T) {
	config.Conf.Language = "en"
	tmpRoot := t.TempDir()
	logDir := filepath.Join(tmpRoot, "logs")
	inspectFile := filepath.Join(tmpRoot, "inspect.txt")

	fakeBin := filepath.Join(tmpRoot, "fake-imapsync.sh")
	script := fmt.Sprintf(`#!/bin/sh
set -e
PASSFILE1=""
TEMPDIR=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --passfile1) PASSFILE1="$2"; shift 2;;
    --tmpdir) TEMPDIR="$2"; shift 2;;
    *) shift;;
  esac
done
PERM_DIR=$(stat -c '%%a' "$TEMPDIR")
PERM_FILE=$(stat -c '%%a' "$PASSFILE1")
PASS_VAL=$(cat "$PASSFILE1")
printf "%%s|%%s|%%s\n" "$PERM_DIR" "$PERM_FILE" "$PASS_VAL" > %q
echo "Host1: found 2 folders."
echo "Host1 Nb messages: 10 messages"
echo "Folder 1/2 [INBOX]"
echo "ETA: Now  1 s  0/10 msgs left  10.0 msgs/s  1.2 MiB copied"
echo "Statistics"
echo "Messages transferred                    : 10"
echo "Total bytes transferred                 : 1258291"
exit 0
`, inspectFile)
	if err := os.WriteFile(fakeBin, []byte(script), 0755); err != nil {
		t.Fatalf("write fake script: %v", err)
	}

	runner := &ImapsyncRunner{
		BinaryPath: fakeBin,
		LogDir:     logDir,
		Language:   "en",
	}

	task := model.Task{
		ID:                  99,
		SourceAccount:       "user1@old.com",
		SourceServer:        "imap.old.com",
		SourcePort:          993,
		SourceTLSMode:       model.TLSModeTLS,
		SourcePassword:      "secret-one",
		DestinationAccount:  "user1@new.com",
		DestinationServer:   "imap.new.com",
		DestinationPort:     993,
		DestTLSMode:         model.TLSModeTLS,
		DestinationPassword: "secret-two",
		SyncMail:            true,
	}

	var seenPhases []model.TaskPhase
	res := runner.Run(context.Background(), task, "task_99.log", func(p model.TaskProgress) {
		seenPhases = append(seenPhases, p.Phase)
	})

	if res.Status != model.TaskStatusDone || res.Phase != model.TaskPhaseCompleted {
		t.Fatalf("expected Done/completed, got %+v", res)
	}
	if res.MessagesCopied != 10 || res.BytesTransferred != 1258291 {
		t.Fatalf("unexpected result stats: %+v", res)
	}

	inspected, err := os.ReadFile(inspectFile)
	if err != nil {
		t.Fatalf("read inspect file: %v", err)
	}
	parts := strings.Split(strings.TrimSpace(string(inspected)), "|")
	if len(parts) != 3 || parts[0] != "700" || parts[1] != "600" || parts[2] != "secret-one" {
		t.Fatalf("expected 700|600|secret-one, got %q", string(inspected))
	}

	// Verify tempDir was cleaned up after Run.
	matches, _ := filepath.Glob(filepath.Join(os.TempDir(), "mms-task-*"))
	for _, m := range matches {
		if info, err := os.Stat(m); err == nil && info.IsDir() {
			if _, err := os.Stat(filepath.Join(m, "pass1")); err == nil {
				t.Fatalf("stale pass1 file left in %s", m)
			}
		}
	}

	// Verify cancellation kills process group and waits cleanly.
	sleepBin := filepath.Join(tmpRoot, "sleep-imapsync.sh")
	sleepScript := "#!/bin/sh\necho 'Host1: found 1 folders.'\nsleep 30\n"
	if err := os.WriteFile(sleepBin, []byte(sleepScript), 0755); err != nil {
		t.Fatalf("write sleep script: %v", err)
	}
	runner.BinaryPath = sleepBin

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	cancelRes := runner.Run(ctx, task, "task_99_cancel.log", nil)
	elapsed := time.Since(start)

	if cancelRes.Status != model.TaskStatusCancelled || cancelRes.Phase != model.TaskPhaseCancelled {
		t.Fatalf("expected Cancelled result, got %+v", cancelRes)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("cancellation took too long: %v", elapsed)
	}
}

func TestReadTaskLogPathTraversalAndTruncation(t *testing.T) {
	tmp := t.TempDir()
	logDir := filepath.Join(tmp, "LOG_imapsync")
	if err := os.MkdirAll(logDir, 0750); err != nil {
		t.Fatalf("mkdir logDir: %v", err)
	}
	outsideFile := filepath.Join(tmp, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("SECRET"), 0600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	validFile := filepath.Join(logDir, "task_1.log")
	if err := os.WriteFile(validFile, []byte("line1\nline2\nline3\n"), 0600); err != nil {
		t.Fatalf("write valid log: %v", err)
	}
	symlinkLog := filepath.Join(logDir, "link.log")
	_ = os.Symlink(outsideFile, symlinkLog)

	content, err := ReadTaskLog(logDir, "task_1.log", 1024)
	if err != nil || !strings.Contains(content, "line2") {
		t.Fatalf("expected valid log read, got err=%v content=%q", err, content)
	}

	trunc, err := ReadTaskLog(logDir, "task_1.log", 6)
	if err != nil || !strings.Contains(trunc, "truncated") || !strings.Contains(trunc, "line3") {
		t.Fatalf("expected truncated tail, got err=%v content=%q", err, trunc)
	}

	badPaths := []string{
		"",
		"../secret.txt",
		"../../etc/passwd",
		"/etc/passwd",
		"sub/task_1.log",
		`..\secret.txt`,
		"link.log",
		"bad\x00.log",
	}
	for _, bad := range badPaths {
		if _, err := ReadTaskLog(logDir, bad, 1024); err == nil {
			t.Fatalf("expected path traversal rejection for %q", bad)
		}
	}
}

func TestAuthFailureConnectingPhaseAndErrorDetail(t *testing.T) {
	p := NewProgressParser(101, "en")
	lines := []string{
		"Host1: connecting to imap.old.com port 993",
		"Host1 failure: Error login on [imap.old.com] with user [ali@old.com]: NO [AUTHENTICATIONFAILED] Invalid credentials",
		"Exiting with return value 1 (EXIT_AUTHENTICATION_FAILURE) 1/50 nb_errors/max_errors PID 12345",
		"Removing pidfile /tmp/imapsync.pid",
		"Log file is LOG_imapsync/task_101.log",
	}
	for _, line := range lines {
		p.ParseOutputLine(line)
	}

	mid := p.Progress()
	if mid.Phase != model.TaskPhaseConnecting {
		t.Fatalf("expected phase to stay connecting on non-zero exit, got %s", mid.Phase)
	}

	cat, detail, _ := ClassifyErrorWithLang(p.ErrorText(), errors.New("exit status 1"), "en")
	if cat != model.ErrorCategoryAuth {
		t.Fatalf("expected auth category, got %s", cat)
	}
	if !strings.Contains(detail, "AUTHENTICATIONFAILED") {
		t.Fatalf("expected AUTHENTICATIONFAILED in error detail, got %q", detail)
	}
	if strings.Contains(detail, "Exiting with return value") {
		t.Fatalf("error detail should skip Exiting boilerplate, got %q", detail)
	}

	failed := p.MarkFailed(detail)
	stepStatus := make(map[string]string, len(failed.Steps))
	for _, s := range failed.Steps {
		stepStatus[s.Key] = s.Status
	}
	if stepStatus["queued"] != "completed" {
		t.Fatalf("expected queued completed, got %s", stepStatus["queued"])
	}
	if stepStatus["connecting"] != "failed" {
		t.Fatalf("expected connecting failed, got %s", stepStatus["connecting"])
	}
	for _, unreached := range []string{"scanning", "syncing", "verifying"} {
		if stepStatus[unreached] != "skipped" {
			t.Fatalf("expected unreached step %s to be skipped, got %s", unreached, stepStatus[unreached])
		}
	}
	if stepStatus["result"] != "failed" {
		t.Fatalf("expected result failed, got %s", stepStatus["result"])
	}
}
