package syncer

import (
	"bufio"
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"imap-sync/config"
	"imap-sync/internal/crypto"
	"imap-sync/internal/model"
	"imap-sync/internal/store"
)

type fakeSyncRunner struct {
	mu           sync.Mutex
	active       int32
	maxActive    int32
	runStarted   chan int64
	runHandler   func(ctx context.Context, task model.Task, logBasename string, onProgress func(model.TaskProgress)) SyncResult
	recordedArgs []int64
}

func (f *fakeSyncRunner) Run(ctx context.Context, task model.Task, logBasename string, onProgress func(model.TaskProgress)) SyncResult {
	cur := atomic.AddInt32(&f.active, 1)
	for {
		prev := atomic.LoadInt32(&f.maxActive)
		if cur <= prev || atomic.CompareAndSwapInt32(&f.maxActive, prev, cur) {
			break
		}
	}
	defer atomic.AddInt32(&f.active, -1)

	f.mu.Lock()
	f.recordedArgs = append(f.recordedArgs, task.ID)
	f.mu.Unlock()

	if f.runStarted != nil {
		select {
		case f.runStarted <- task.ID:
		default:
		}
	}

	if f.runHandler != nil {
		return f.runHandler(ctx, task, logBasename, onProgress)
	}

	steps := NewInitialSteps("en")
	if onProgress != nil {
		onProgress(model.TaskProgress{
			TaskID:        task.ID,
			Phase:         model.TaskPhaseSyncing,
			Percent:       50,
			CurrentFolder: "INBOX",
			FoldersDone:   1,
			FoldersTotal:  2,
			MsgsDone:      5,
			MsgsTotal:     10,
			Steps:         advanceStepsToPhase(steps, "syncing", "INBOX", time.Now().Unix()),
		})
	}
	return SyncResult{
		Status:           model.TaskStatusDone,
		Phase:            model.TaskPhaseCompleted,
		MessagesCopied:   10,
		BytesTransferred: 2048,
		LogFile:          logBasename,
		Steps:            FinalizeSteps(steps, model.TaskStatusDone, "", "en"),
	}
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	t.Setenv(crypto.EncryptionKeyEnv, "0123456789abcdef0123456789abcdef")
	config.Conf = config.Config{
		Language: "en",
		Port:     "8000",
		DatabaseInfo: config.DatabaseConfig{
			AdminName: "admin",
			AdminPass: "secret123",
		},
		SourceAndDestination: config.SourceAndDestinationConfig{
			SourceServer:      "imap.old.com",
			SourceMail:        "@old.com",
			DestinationServer: "imap.new.com",
			DestinationMail:   "@new.com",
		},
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func sampleTask(src, dst string) model.Task {
	return model.Task{
		SourceAccount:       src,
		SourceServer:        "imap.old.com",
		SourcePort:          993,
		SourceTLSMode:       model.TLSModeTLS,
		SourcePassword:      "pass1",
		DestinationAccount:  dst,
		DestinationServer:   "imap.new.com",
		DestinationPort:     993,
		DestTLSMode:         model.TLSModeTLS,
		DestinationPassword: "pass2",
		SyncMail:            true,
	}
}

func TestManagerBoundedConcurrencyAndBulkRollup(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	runner := &fakeSyncRunner{
		runHandler: func(ctx context.Context, task model.Task, logBasename string, onProgress func(model.TaskProgress)) SyncResult {
			steps := NewInitialSteps("en")
			if onProgress != nil {
				onProgress(model.TaskProgress{
					TaskID:  task.ID,
					Phase:   model.TaskPhaseSyncing,
					Percent: 60,
					Steps:   advanceStepsToPhase(steps, "syncing", "INBOX", time.Now().Unix()),
				})
			}
			time.Sleep(35 * time.Millisecond)

			if strings.HasPrefix(task.SourceAccount, "fail") {
				return SyncResult{
					Status:        model.TaskStatusError,
					Phase:         model.TaskPhaseFailed,
					LogFile:       logBasename,
					ErrorCategory: model.ErrorCategoryAuth,
					ErrorDetail:   "bad password",
					ErrorHint:     "check password",
					Steps:         FinalizeSteps(steps, model.TaskStatusError, "bad password", "en"),
				}
			}
			return SyncResult{
				Status:           model.TaskStatusDone,
				Phase:            model.TaskPhaseCompleted,
				MessagesCopied:   5,
				BytesTransferred: 1024,
				LogFile:          logBasename,
				Steps:            FinalizeSteps(steps, model.TaskStatusDone, "", "en"),
			}
		},
	}

	mgr := NewManager(st, runner, 2, t.TempDir())
	_, ch, unsub := mgr.Subscribe()
	defer unsub()

	// Create a slow subscriber whose 64-item buffer can fill up without blocking workers.
	_, slowCh, slowUnsub := mgr.Subscribe()
	defer slowUnsub()
	_ = slowCh

	mgr.Start()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = mgr.Shutdown(shutCtx)
	}()

	tasks := []model.Task{
		sampleTask("u1@old.com", "u1@new.com"),
		sampleTask("u2@old.com", "u2@new.com"),
		sampleTask("fail3@old.com", "u3@new.com"),
		sampleTask("u4@old.com", "u4@new.com"),
		sampleTask("u5@old.com", "u5@new.com"),
	}

	job, err := mgr.EnqueueBulkJob(ctx, &model.BulkJob{Name: "Batch 1", CreatedBy: "admin"}, tasks)
	if err != nil {
		t.Fatalf("EnqueueBulkJob failed: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, err := st.GetBulkJob(ctx, job.ID)
		if err != nil {
			t.Fatalf("GetBulkJob: %v", err)
		}
		if cur.Status == model.BulkStatusPartialFailed {
			if cur.CompletedItems != 4 || cur.FailedItems != 1 || cur.TotalItems != 5 {
				t.Fatalf("unexpected bulk rollup: %+v", cur)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	cur, err := st.GetBulkJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetBulkJob final: %v", err)
	}
	if cur.Status != model.BulkStatusPartialFailed {
		t.Fatalf("expected partial_failed status, got %s", cur.Status)
	}

	if max := atomic.LoadInt32(&runner.maxActive); max > 2 || max < 1 {
		t.Fatalf("expected max concurrency in [1..2], got %d", max)
	}

	var sawTask, sawBulk, sawStats bool
	drainUntil := time.After(300 * time.Millisecond)
drainLoop:
	for {
		select {
		case evt := <-ch:
			switch evt.Type {
			case "task_update":
				sawTask = true
			case "bulk_update":
				sawBulk = true
			case "stats_update":
				sawStats = true
			}
		case <-drainUntil:
			break drainLoop
		}
	}
	if !sawTask || !sawBulk || !sawStats {
		t.Fatalf("expected task_update=%v, bulk_update=%v, stats_update=%v", sawTask, sawBulk, sawStats)
	}
}

func TestManagerPerTaskCancelRetryDeleteAndShutdown(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	task1Started := make(chan struct{})
	task2Started := make(chan struct{})
	releaseTask2 := make(chan struct{})
	var failNext atomic.Bool
	failNext.Store(true)

	runner := &fakeSyncRunner{
		runHandler: func(ctx context.Context, task model.Task, logBasename string, onProgress func(model.TaskProgress)) SyncResult {
			steps := NewInitialSteps("en")
			if task.SourceAccount == "slow1@old.com" {
				select {
				case <-task1Started:
				default:
					close(task1Started)
				}
				<-ctx.Done()
				return SyncResult{
					Status:  model.TaskStatusCancelled,
					Phase:   model.TaskPhaseCancelled,
					LogFile: logBasename,
					Steps:   FinalizeSteps(steps, model.TaskStatusCancelled, "cancelled", "en"),
				}
			}
			if task.SourceAccount == "slow2@old.com" {
				select {
				case <-task2Started:
				default:
					close(task2Started)
				}
				select {
				case <-releaseTask2:
					return SyncResult{
						Status:  model.TaskStatusDone,
						Phase:   model.TaskPhaseCompleted,
						LogFile: logBasename,
						Steps:   FinalizeSteps(steps, model.TaskStatusDone, "", "en"),
					}
				case <-ctx.Done():
					return SyncResult{
						Status:  model.TaskStatusCancelled,
						Phase:   model.TaskPhaseCancelled,
						LogFile: logBasename,
						Steps:   FinalizeSteps(steps, model.TaskStatusCancelled, "shutdown", "en"),
					}
				}
			}
			if failNext.Swap(false) {
				return SyncResult{
					Status:        model.TaskStatusError,
					Phase:         model.TaskPhaseFailed,
					LogFile:       logBasename,
					ErrorCategory: model.ErrorCategoryNetwork,
					ErrorDetail:   "transient error",
					Steps:         FinalizeSteps(steps, model.TaskStatusError, "transient error", "en"),
				}
			}
			return SyncResult{
				Status:  model.TaskStatusDone,
				Phase:   model.TaskPhaseCompleted,
				LogFile: logBasename,
				Steps:   FinalizeSteps(steps, model.TaskStatusDone, "", "en"),
			}
		},
	}

	mgr := NewManager(st, runner, 3, t.TempDir())
	mgr.Start()

	t1, err := mgr.EnqueueTask(ctx, func() *model.Task { x := sampleTask("slow1@old.com", "slow1@new.com"); return &x }())
	if err != nil {
		t.Fatalf("enqueue t1: %v", err)
	}
	t2, err := mgr.EnqueueTask(ctx, func() *model.Task { x := sampleTask("slow2@old.com", "slow2@new.com"); return &x }())
	if err != nil {
		t.Fatalf("enqueue t2: %v", err)
	}

	<-task1Started
	<-task2Started

	// Verify DeleteTask rejects In Progress task.
	if err := mgr.DeleteTask(ctx, t1.ID); !errors.Is(err, store.ErrTaskInProgress) {
		t.Fatalf("expected ErrTaskInProgress on DeleteTask, got %v", err)
	}
	if _, err := mgr.RetryTask(ctx, t1.ID); !errors.Is(err, store.ErrTaskInProgress) {
		t.Fatalf("expected ErrTaskInProgress on RetryTask, got %v", err)
	}

	// Cancel only t1; t2 must stay running.
	if err := mgr.CancelTask(ctx, t1.ID, "user stopped t1"); err != nil {
		t.Fatalf("CancelTask t1: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got1, _ := st.GetTask(ctx, t1.ID)
		if got1 != nil && got1.Status == model.TaskStatusCancelled {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	got1, _ := st.GetTask(ctx, t1.ID)
	got2, _ := st.GetTask(ctx, t2.ID)
	if got1.Status != model.TaskStatusCancelled {
		t.Fatalf("expected t1 Cancelled, got %s", got1.Status)
	}
	if got2.Status != model.TaskStatusInProgress {
		t.Fatalf("expected t2 still In Progress, got %s", got2.Status)
	}

	// Retry t3 after transient error.
	t3, err := mgr.EnqueueTask(ctx, func() *model.Task { x := sampleTask("retry@old.com", "retry@new.com"); return &x }())
	if err != nil {
		t.Fatalf("enqueue t3: %v", err)
	}
	for time.Now().Before(time.Now().Add(2 * time.Second)) {
		got3, _ := st.GetTask(ctx, t3.ID)
		if got3 != nil && got3.Status == model.TaskStatusError {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := mgr.RetryTask(ctx, t3.ID); err != nil {
		t.Fatalf("RetryTask t3: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got3, _ := st.GetTask(ctx, t3.ID)
		if got3 != nil && got3.Status == model.TaskStatusDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	got3, _ := st.GetTask(ctx, t3.ID)
	if got3.Status != model.TaskStatusDone {
		t.Fatalf("expected retried t3 Done, got %s", got3.Status)
	}

	// Delete completed t3.
	if err := mgr.DeleteTask(ctx, t3.ID); err != nil {
		t.Fatalf("DeleteTask t3: %v", err)
	}

	// Shutdown while t2 is still running: must cancel t2 and persist Cancelled.
	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := mgr.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	got2Final, err := st.GetTask(ctx, t2.ID)
	if err != nil {
		t.Fatalf("GetTask t2 after shutdown: %v", err)
	}
	if got2Final.Status != model.TaskStatusCancelled {
		t.Fatalf("expected t2 Cancelled on shutdown, got %s", got2Final.Status)
	}
}

func TestSMTPNotifierSanitizationAndSkip(t *testing.T) {
	// Skip gracefully when SMTPHost is empty or example default.
	nEmpty := &SMTPNotifier{Config: &config.EmailConfig{SMTPHost: ""}}
	if err := nEmpty.NotifyTask(context.Background(), &model.Task{ID: 1, SourceAccount: "a@b.com"}, SyncResult{Status: model.TaskStatusDone}); err != nil {
		t.Fatalf("expected nil error for empty SMTP host, got %v", err)
	}

	nDefault := &SMTPNotifier{Config: &config.EmailConfig{SMTPHost: "smtp.example.com"}}
	if err := nDefault.NotifyTask(context.Background(), &model.Task{ID: 1, SourceAccount: "a@b.com"}, SyncResult{Status: model.TaskStatusDone}); err != nil {
		t.Fatalf("expected nil error for default SMTP host, got %v", err)
	}

	// Verify header injection stripping.
	msg := string(BuildNotificationMessage(
		"sender@corp.com\r\nBcc: evil@attacker.com",
		[]string{"user@old.com\r\nCc: spy@attacker.com", "user@new.com\x00"},
		"Done\r\nX-Injected: yes",
		"Body text",
	))
	headerBlock := strings.SplitN(msg, "\r\n\r\n", 2)[0]
	for _, line := range strings.Split(headerBlock, "\r\n") {
		if strings.HasPrefix(strings.ToLower(line), "bcc:") || strings.HasPrefix(strings.ToLower(line), "cc:") || strings.HasPrefix(strings.ToLower(line), "x-injected:") {
			t.Fatalf("header injection succeeded! headerBlock=\n%s", headerBlock)
		}
	}
	if strings.Contains(headerBlock, "\x00") {
		t.Fatalf("null byte leaked into header block")
	}

	// Test real SMTP conversation against local mock listener.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock smtp: %v", err)
	}
	defer ln.Close()

	var receivedData strings.Builder
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		r := bufio.NewReader(conn)
		_, _ = conn.Write([]byte("220 localhost ESMTP\r\n"))
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			upper := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				_, _ = conn.Write([]byte("250-localhost\r\n250 AUTH PLAIN\r\n"))
			case strings.HasPrefix(upper, "AUTH PLAIN"):
				_, _ = conn.Write([]byte("235 2.7.0 Authentication successful\r\n"))
			case strings.HasPrefix(upper, "MAIL FROM:"):
				_, _ = conn.Write([]byte("250 2.1.0 Ok\r\n"))
			case strings.HasPrefix(upper, "RCPT TO:"):
				_, _ = conn.Write([]byte("250 2.1.5 Ok\r\n"))
			case upper == "DATA":
				_, _ = conn.Write([]byte("354 End data with <CR><LF>.<CR><LF>\r\n"))
				for {
					dataLine, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if dataLine == ".\r\n" {
						break
					}
					receivedData.WriteString(dataLine)
				}
				_, _ = conn.Write([]byte("250 2.0.0 Ok\r\n"))
			case upper == "QUIT":
				_, _ = conn.Write([]byte("221 2.0.0 Bye\r\n"))
				return
			default:
				_, _ = conn.Write([]byte("250 Ok\r\n"))
			}
		}
	}()

	host, port, _ := net.SplitHostPort(ln.Addr().String())
	notifier := &SMTPNotifier{
		Config: &config.EmailConfig{
			SMTPHost:     host,
			SMTPPort:     port,
			SMTPFrom:     "sync@corp.com",
			SMTPUser:     "sync@corp.com",
			SMTPPassword: "secret",
		},
		Language: "en",
		Timeout:  5 * time.Second,
	}

	task := &model.Task{
		ID:                 55,
		SourceAccount:      "ali@old.com\r\nBcc: evil@attacker.com",
		DestinationAccount: "ali@new.com",
	}
	err = notifier.NotifyTask(context.Background(), task, SyncResult{
		Status:         model.TaskStatusDone,
		MessagesCopied: 12,
	})
	if err != nil {
		t.Fatalf("NotifyTask failed: %v", err)
	}
	wg.Wait()

	payload := receivedData.String()
	if !strings.Contains(payload, "Subject: Monomail-Sync: Synchronization Completed") {
		t.Fatalf("expected subject in SMTP payload, got:\n%s", payload)
	}
	if strings.Contains(payload, "\r\nBcc:") {
		t.Fatalf("injected Bcc header reached SMTP payload:\n%s", payload)
	}
}

func TestManagerCloseSubscribersAndSlowNotifierDoesNotDelaySSE(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	runner := &fakeSyncRunner{}
	slowNotifyStarted := make(chan struct{})
	releaseNotify := make(chan struct{})

	mgr := NewManager(st, runner, 1, t.TempDir(), WithNotifier(&blockingNotifier{
		started: slowNotifyStarted,
		release: releaseNotify,
	}))
	_, ch1, unsub1 := mgr.Subscribe()
	_, ch2, unsub2 := mgr.Subscribe()

	mgr.Start()

	task, err := mgr.EnqueueTask(ctx, func() *model.Task { x := sampleTask("sse@old.com", "sse@new.com"); return &x }())
	if err != nil {
		t.Fatalf("EnqueueTask failed: %v", err)
	}

	// Completion SSE event must arrive immediately even while SMTP notifier is blocked.
	deadline := time.After(2 * time.Second)
	sawDone := false
	for !sawDone {
		select {
		case evt, ok := <-ch1:
			if !ok {
				t.Fatalf("ch1 closed unexpectedly")
			}
			if evt.Type == "task_update" {
				if tk, ok := evt.Data.(model.Task); ok && tk.ID == task.ID && tk.Status == model.TaskStatusDone {
					sawDone = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for completion SSE event while notifier blocked")
		}
	}

	<-slowNotifyStarted
	close(releaseNotify)

	// CloseSubscribers / Shutdown must immediately close open subscriber channels, and unsub must remain safe.
	mgr.CloseSubscribers()
	select {
	case _, ok := <-ch1:
		if ok {
			// drain any buffered event before checking closed state
			for range ch1 {
			}
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("ch1 did not close promptly after CloseSubscribers")
	}
	select {
	case _, ok := <-ch2:
		if ok {
			for range ch2 {
			}
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("ch2 did not close promptly after CloseSubscribers")
	}

	// Idempotent unsubscribe after CloseSubscribers must not panic.
	unsub1()
	unsub2()
	unsub1()

	// Subscribe after CloseSubscribers returns an already-closed channel.
	_, chAfter, unsubAfter := mgr.Subscribe()
	if _, ok := <-chAfter; ok {
		t.Fatalf("expected closed channel when subscribing after CloseSubscribers")
	}
	unsubAfter()

	shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := mgr.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	// Verify Shutdown() itself closes open subscriber channels even if CloseSubscribers was not called first.
	mgr2 := NewManager(st, runner, 1, t.TempDir())
	_, chShutdown, unsubShutdown := mgr2.Subscribe()
	defer unsubShutdown()
	if err := mgr2.Shutdown(shutCtx); err != nil {
		t.Fatalf("mgr2.Shutdown failed: %v", err)
	}
	if _, ok := <-chShutdown; ok {
		t.Fatalf("expected chShutdown to be closed immediately after Shutdown()")
	}
}

type blockingNotifier struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingNotifier) NotifyTask(ctx context.Context, task *model.Task, result SyncResult) error {
	b.once.Do(func() {
		close(b.started)
	})
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return nil
}
