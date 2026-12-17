package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"imap-sync/config"
	"imap-sync/internal/crypto"
	"imap-sync/internal/model"

	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/crypto/bcrypt"
)

func setupTestEnv(t *testing.T, adminPass string) string {
	t.Helper()
	t.Setenv(crypto.EncryptionKeyEnv, "0123456789abcdef0123456789abcdef")

	config.Conf = config.Config{
		Language: "en",
		Port:     "8000",
		DatabaseInfo: config.DatabaseConfig{
			AdminName: "admin",
			AdminPass: adminPass,
		},
		SourceAndDestination: config.SourceAndDestinationConfig{
			SourceServer:      "imap.example.com",
			SourceMail:        "@example.com",
			DestinationServer: "dest.example.com",
			DestinationMail:   "@dest.example.com",
		},
	}

	return filepath.Join(t.TempDir(), "test.db")
}

func TestFreshInitAndConfigPassNonClobbering(t *testing.T) {
	dbPath := setupTestEnv(t, "initial-secret")
	ctx := context.Background()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	var journalMode string
	if err := s.DB().QueryRow("PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		t.Fatalf("pragma journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("expected WAL journal_mode, got %q", journalMode)
	}

	ok, err := s.AuthenticateUser(ctx, "admin", "initial-secret")
	if err != nil || !ok {
		t.Fatalf("expected initial admin login to succeed, ok=%v err=%v", ok, err)
	}
	ok, err = s.AuthenticateUser(ctx, "nonexistent", "initial-secret")
	if err != nil || ok {
		t.Fatalf("expected nonexistent user to fail without error, ok=%v err=%v", ok, err)
	}

	if err := s.UpdateUserPassword(ctx, "admin", "short"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for short password, got %v", err)
	}
	if err := s.UpdateUserPassword(ctx, "admin", "ui-updated-password-123"); err != nil {
		t.Fatalf("UpdateUserPassword failed: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Re-open with unchanged config password: UI password MUST NOT be clobbered.
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("re-open failed: %v", err)
	}
	ok, err = s2.AuthenticateUser(ctx, "admin", "ui-updated-password-123")
	if err != nil || !ok {
		t.Fatalf("UI-changed password was clobbered on restart: ok=%v err=%v", ok, err)
	}
	_ = s2.Close()

	// Re-open with changed config password: explicit config change takes effect.
	config.Conf.DatabaseInfo.AdminPass = "rotated-config-pass"
	s3, err := Open(dbPath)
	if err != nil {
		t.Fatalf("re-open with rotated config pass failed: %v", err)
	}
	defer s3.Close()

	ok, err = s3.AuthenticateUser(ctx, "admin", "rotated-config-pass")
	if err != nil || !ok {
		t.Fatalf("expected rotated config password to work: ok=%v err=%v", ok, err)
	}

	// Default domain and SettingsCompat check.
	dom, err := s3.GetActiveDomain(ctx)
	if err != nil {
		t.Fatalf("GetActiveDomain failed: %v", err)
	}
	if dom.Name != "example.com" || dom.SourceServer != "imap.example.com" || !dom.IsActive {
		t.Fatalf("unexpected seeded domain: %+v", dom)
	}

	sc, err := s3.GetSettingsCompat(ctx)
	if err != nil {
		t.Fatalf("GetSettingsCompat failed: %v", err)
	}
	if sc.SourceServer != "imap.example.com" {
		t.Fatalf("unexpected SettingsCompat: %+v", sc)
	}
	sc.SourceServer = "updated.example.com:143"
	sc.SourceUseTLS = false
	if err := s3.UpdateSettingsCompat(ctx, sc); err != nil {
		t.Fatalf("UpdateSettingsCompat failed: %v", err)
	}
	dom, _ = s3.GetActiveDomain(ctx)
	if dom.SourceServer != "updated.example.com" || dom.SourcePort != 143 || dom.SourceTLSMode != model.TLSModeStartTLS {
		t.Fatalf("expected active domain updated via SettingsCompat, got %+v", dom)
	}
}

func TestLegacyV110Migration(t *testing.T) {
	dbPath := setupTestEnv(t, "admin")
	ctx := context.Background()

	// Construct a simulated v1.1.0 database before new columns existed.
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	legacyDDL := `
		CREATE TABLE Users (id INTEGER PRIMARY KEY, username VARCHAR(64) NULL, password VARCHAR(64) NULL);
		CREATE TABLE Tasks (
			id INTEGER PRIMARY KEY,
			source_account VARCHAR(255) NULL,
			source_server VARCHAR(255) NULL,
			source_password VARCHAR(255) NULL,
			destination_account VARCHAR(255) NULL,
			destination_server VARCHAR(255) NULL,
			destination_password VARCHAR(255) NULL,
			started_at INTEGER NULL,
			ended_at INTEGER NULL,
			status VARCHAR(64) NULL,
			logfile VARCHAR(255) NULL,
			messages_copied INTEGER DEFAULT 0,
			bytes_transferred BIGINT DEFAULT 0,
			error_detail TEXT
		);
		CREATE TABLE Settings (
			id INTEGER PRIMARY KEY,
			source_server VARCHAR(255) NULL,
			source_account_prefix VARCHAR(255) NULL,
			source_use_tls INTEGER DEFAULT 0,
			destination_server VARCHAR(255) NULL,
			destination_account_prefix VARCHAR(255) NULL,
			destination_use_tls INTEGER DEFAULT 0
		);
		CREATE TABLE AuditLog (id INTEGER PRIMARY KEY, user VARCHAR(64) NULL, action VARCHAR(64) NULL, details TEXT, ip_address VARCHAR(64) NULL, created_at INTEGER NULL);
		CREATE TABLE Sessions (id INTEGER PRIMARY KEY, user VARCHAR(64) NULL, ip_address VARCHAR(64) NULL, user_agent VARCHAR(255) NULL, created_at INTEGER NULL, last_activity INTEGER NULL, active INTEGER DEFAULT 1);
	`
	if _, err := rawDB.Exec(legacyDDL); err != nil {
		t.Fatalf("create legacy tables: %v", err)
	}

	customHash, err := bcrypt.GenerateFromPassword([]byte("legacy-custom-pass"), 10)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	if _, err := rawDB.Exec("INSERT INTO Users(username, password) VALUES('admin', ?)", string(customHash)); err != nil {
		t.Fatalf("insert legacy admin: %v", err)
	}
	if _, err := rawDB.Exec(`INSERT INTO Settings(id, source_server, source_account_prefix, source_use_tls, destination_server, destination_account_prefix, destination_use_tls)
		VALUES(1, 'old.mail.com:993', '@old.com', 1, 'new.mail.com:143', '@new.com', 0)`); err != nil {
		t.Fatalf("insert legacy settings: %v", err)
	}

	alreadyEncSrc, err := crypto.EncryptString("enc-src-secret")
	if err != nil {
		t.Fatalf("encrypt fixture: %v", err)
	}
	alreadyEncDst, err := crypto.EncryptString("enc-dst-secret")
	if err != nil {
		t.Fatalf("encrypt fixture: %v", err)
	}

	// Row 1: In Progress, NULL columns, enc source + plaintext dest.
	if _, err := rawDB.Exec(`INSERT INTO Tasks(id, source_account, source_server, source_password, destination_account, destination_server, destination_password, started_at, ended_at, status, logfile, messages_copied, bytes_transferred, error_detail)
		VALUES(1, 'a@old.com', 'legacy.src.com:143', ?, 'a@new.com', 'legacy.dst.com:993', 'plain-dst-secret', NULL, NULL, 'In Progress', NULL, NULL, NULL, NULL)`,
		alreadyEncSrc,
	); err != nil {
		t.Fatalf("insert legacy task 1: %v", err)
	}
	// Row 2: Pending, plaintext source + enc dest.
	if _, err := rawDB.Exec(`INSERT INTO Tasks(id, source_account, source_server, source_password, destination_account, destination_server, destination_password, status)
		VALUES(2, 'b@old.com', 'legacy2.src.com', 'plain-src-secret', 'b@new.com', 'legacy2.dst.com', ?, 'Pending')`,
		alreadyEncDst,
	); err != nil {
		t.Fatalf("insert legacy task 2: %v", err)
	}
	if _, err := rawDB.Exec(`INSERT INTO AuditLog(id, user, action, details, ip_address, created_at) VALUES(1, NULL, 'login', NULL, NULL, NULL)`); err != nil {
		t.Fatalf("insert legacy audit: %v", err)
	}
	if _, err := rawDB.Exec(`INSERT INTO Sessions(id, user, ip_address, user_agent, created_at, last_activity, active) VALUES(1, 'admin', NULL, NULL, 1000, 1000, 1)`); err != nil {
		t.Fatalf("insert legacy session: %v", err)
	}
	_ = rawDB.Close()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open migrated DB failed: %v", err)
	}
	defer s.Close()

	// 1. Legacy custom DB password should NOT be overwritten by default "admin" config pass.
	ok, err := s.AuthenticateUser(ctx, "admin", "legacy-custom-pass")
	if err != nil || !ok {
		t.Fatalf("expected legacy custom password to survive migration: ok=%v err=%v", ok, err)
	}

	// 2. Active domain seeded from Settings.
	dom, err := s.GetActiveDomain(ctx)
	if err != nil {
		t.Fatalf("GetActiveDomain: %v", err)
	}
	if dom.Name != "old.com" || dom.SourceServer != "old.mail.com" || dom.SourcePort != 993 || dom.SourceTLSMode != model.TLSModeTLS ||
		dom.DestServer != "new.mail.com" || dom.DestPort != 143 || dom.DestTLSMode != model.TLSModeStartTLS {
		t.Fatalf("unexpected migrated domain: %+v", dom)
	}

	// 3. Task 1 recovered from In Progress -> Cancelled, NULLs safe, passwords NOT double-encrypted.
	t1, err := s.GetTask(ctx, 1)
	if err != nil {
		t.Fatalf("GetTask(1) failed: %v", err)
	}
	if t1.Status != model.TaskStatusCancelled || t1.Phase != model.TaskPhaseCancelled || t1.ErrorHint == "" {
		t.Fatalf("expected task 1 recovered as Cancelled with error_hint, got %+v", t1)
	}
	if t1.SourcePassword != "enc-src-secret" || t1.DestinationPassword != "plain-dst-secret" {
		t.Fatalf("task 1 password corruption: src=%q dst=%q", t1.SourcePassword, t1.DestinationPassword)
	}
	if t1.SourceServer != "legacy.src.com" || t1.SourcePort != 143 || t1.SourceTLSMode != model.TLSModeStartTLS {
		t.Fatalf("task 1 source backfill failed: %+v", t1)
	}
	if t1.DestinationServer != "legacy.dst.com" || t1.DestinationPort != 993 || t1.DestTLSMode != model.TLSModeTLS {
		t.Fatalf("task 1 dest backfill failed: %+v", t1)
	}
	if !t1.SyncMail || t1.SyncCalendar || t1.SyncContacts || t1.DestDAVURL != "" || t1.CalendarEventsCopied != 0 || t1.ContactsCopied != 0 {
		t.Fatalf("task 1 unexpected migrated sync scope/dav fields: %+v", t1)
	}

	// 4. Task 2 plaintext source encrypted in DB, enc dest untouched.
	t2, err := s.GetTask(ctx, 2)
	if err != nil {
		t.Fatalf("GetTask(2) failed: %v", err)
	}
	if t2.SourcePassword != "plain-src-secret" || t2.DestinationPassword != "enc-dst-secret" {
		t.Fatalf("task 2 password corruption: src=%q dst=%q", t2.SourcePassword, t2.DestinationPassword)
	}
	if !t2.SyncMail || t2.SyncCalendar || t2.SyncContacts || t2.DestDAVURL != "" || t2.CalendarEventsCopied != 0 || t2.ContactsCopied != 0 {
		t.Fatalf("task 2 unexpected migrated sync scope/dav fields: %+v", t2)
	}
	var rawSrcPass string
	if err := s.DB().QueryRow("SELECT source_password FROM Tasks WHERE id = 2").Scan(&rawSrcPass); err != nil {
		t.Fatalf("query raw task 2 pass: %v", err)
	}
	if !crypto.IsEncrypted(rawSrcPass) {
		t.Fatalf("expected legacy plaintext password in DB to be encrypted, got %q", rawSrcPass)
	}

	// 5. NULL-safe ListTasks and ListAudit.
	list, err := s.ListTasks(ctx, model.TaskFilter{})
	if err != nil || len(list.Tasks) != 2 {
		t.Fatalf("ListTasks failed: err=%v len=%d", err, len(list.Tasks))
	}
	audits, err := s.ListAudit(ctx, 10)
	if err != nil || len(audits) != 1 {
		t.Fatalf("ListAudit failed: err=%v len=%d", err, len(audits))
	}
}

func TestDomainCRUDGuardsAndSetNull(t *testing.T) {
	dbPath := setupTestEnv(t, "admin")
	ctx := context.Background()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	first, err := s.GetActiveDomain(ctx)
	if err != nil {
		t.Fatalf("GetActiveDomain: %v", err)
	}
	if err := s.DeleteDomain(ctx, first.ID); !errors.Is(err, ErrLastDomain) {
		t.Fatalf("expected ErrLastDomain, got %v", err)
	}

	second, err := s.CreateDomain(ctx, &model.Domain{
		Name:               "beta.org",
		DisplayName:        "Beta Org",
		SourceServer:       "src.beta.org",
		SourcePort:         993,
		SourceTLSMode:      model.TLSModeTLS,
		SourceDomainSuffix: "@beta.org",
		DestServer:         "dst.beta.org",
		DestPort:           143,
		DestTLSMode:        model.TLSModeStartTLS,
		DestDomainSuffix:   "@newbeta.org",
	})
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}

	if _, err := s.ActivateDomain(ctx, second.ID); err != nil {
		t.Fatalf("ActivateDomain: %v", err)
	}

	task, err := s.CreateTask(ctx, &model.Task{
		DomainID:            &second.ID,
		SourceAccount:       "ali@beta.org",
		SourcePassword:      "secret1",
		DestinationAccount:  "ali@newbeta.org",
		DestinationPassword: "secret2",
		SyncMail:            true,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	if err := s.DeleteDomain(ctx, second.ID); !errors.Is(err, ErrDomainHasActiveTasks) {
		t.Fatalf("expected ErrDomainHasActiveTasks for Pending task, got %v", err)
	}

	if err := s.CompleteTask(ctx, task.ID, model.TaskStatusDone, model.TaskPhaseCompleted, 10, 1024, "", "", "", nil); err != nil {
		t.Fatalf("CompleteTask: %v", err)
	}

	if err := s.DeleteDomain(ctx, second.ID); err != nil {
		t.Fatalf("DeleteDomain after task completion failed: %v", err)
	}

	active, err := s.GetActiveDomain(ctx)
	if err != nil {
		t.Fatalf("GetActiveDomain after delete: %v", err)
	}
	if active.ID != first.ID {
		t.Fatalf("expected first domain %d auto-activated, got %d", first.ID, active.ID)
	}

	reloadedTask, err := s.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask after domain delete: %v", err)
	}
	if reloadedTask.DomainID != nil {
		t.Fatalf("expected ON DELETE SET NULL on domain_id, got %v", *reloadedTask.DomainID)
	}
	if reloadedTask.DomainName != "beta.org" {
		t.Fatalf("expected preserved domain_name snapshot 'beta.org', got %q", reloadedTask.DomainName)
	}
}

func TestTasksBulkRollupAndStats(t *testing.T) {
	dbPath := setupTestEnv(t, "admin")
	ctx := context.Background()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	dom, err := s.GetActiveDomain(ctx)
	if err != nil {
		t.Fatalf("GetActiveDomain: %v", err)
	}

	job, err := s.CreateBulkJob(ctx, &model.BulkJob{
		DomainID:  &dom.ID,
		Name:      "Finance Batch",
		CreatedBy: "admin",
	}, []model.Task{
		{SourceAccount: "u1@example.com", SourcePassword: "p1", DestinationAccount: "u1@dest.example.com", DestinationPassword: "p2", SyncMail: true},
		{SourceAccount: "u2@example.com", SourcePassword: "p1", DestinationAccount: "u2@dest.example.com", DestinationPassword: "p2", SyncMail: true},
		{SourceAccount: "u3@example.com", SourcePassword: "p1", DestinationAccount: "u3@dest.example.com", DestinationPassword: "p2", SyncMail: true},
	})
	if err != nil {
		t.Fatalf("CreateBulkJob: %v", err)
	}
	if job.TotalItems != 3 || job.Status != model.BulkStatusQueued {
		t.Fatalf("unexpected initial bulk job: %+v", job)
	}

	// All pending -> SuccessRate MUST be 0.0, never NaN.
	stats, err := s.GetDashboardStats(ctx, &dom.ID)
	if err != nil {
		t.Fatalf("GetDashboardStats: %v", err)
	}
	if math.IsNaN(stats.SuccessRate) || stats.SuccessRate != 0.0 || stats.PendingTasks != 3 {
		t.Fatalf("unexpected stats when all pending: %+v", stats)
	}

	t1ID, t2ID, t3ID := job.Tasks[0].ID, job.Tasks[1].ID, job.Tasks[2].ID
	if err := s.UpdateTaskStart(ctx, t1ID, "task_1.log"); err != nil {
		t.Fatalf("UpdateTaskStart: %v", err)
	}
	if err := s.DeleteTask(ctx, t1ID); !errors.Is(err, ErrTaskInProgress) {
		t.Fatalf("expected ErrTaskInProgress deleting running task, got %v", err)
	}
	if _, err := s.RetryTask(ctx, t1ID); !errors.Is(err, ErrTaskInProgress) {
		t.Fatalf("expected ErrTaskInProgress retrying running task, got %v", err)
	}

	runningJob, err := s.GetBulkJob(ctx, job.ID)
	if err != nil || runningJob.Status != model.BulkStatusRunning {
		t.Fatalf("expected running bulk job, got %+v err=%v", runningJob, err)
	}

	_ = s.CompleteTask(ctx, t1ID, model.TaskStatusDone, model.TaskPhaseCompleted, 5, 500, "", "", "", nil)
	_ = s.UpdateTaskStart(ctx, t2ID, "task_2.log")
	_ = s.CompleteTask(ctx, t2ID, model.TaskStatusDone, model.TaskPhaseCompleted, 8, 800, "", "", "", nil)
	_ = s.UpdateTaskStart(ctx, t3ID, "task_3.log")
	_ = s.CompleteTask(ctx, t3ID, model.TaskStatusError, model.TaskPhaseFailed, 0, 0, model.ErrorCategoryAuth, "bad creds", "check password", nil)

	partialJob, err := s.GetBulkJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetBulkJob partial: %v", err)
	}
	if partialJob.Status != model.BulkStatusPartialFailed || partialJob.CompletedItems != 2 || partialJob.FailedItems != 1 {
		t.Fatalf("unexpected partial rollup: %+v", partialJob)
	}

	// Retry failed child task -> BulkJob becomes running/queued, then complete it -> completed.
	if _, err := s.RetryTask(ctx, t3ID); err != nil {
		t.Fatalf("RetryTask: %v", err)
	}
	requeuedJob, _ := s.GetBulkJob(ctx, job.ID)
	if requeuedJob.Status != model.BulkStatusRunning || requeuedJob.FailedItems != 0 {
		t.Fatalf("expected running after retry, got %+v", requeuedJob)
	}
	_ = s.CompleteTask(ctx, t3ID, model.TaskStatusDone, model.TaskPhaseCompleted, 3, 300, "", "", "", nil)

	jobs, err := s.ListBulkJobs(ctx, &dom.ID, 10)
	if err != nil || len(jobs) != 1 || jobs[0].Status != model.BulkStatusCompleted || jobs[0].CompletedItems != 3 {
		t.Fatalf("unexpected ListBulkJobs rollup: %+v err=%v", jobs, err)
	}

	// Search & delete non-running task.
	searchRes, err := s.ListTasks(ctx, model.TaskFilter{DomainID: &dom.ID, Query: "u2@", Page: 1, PageSize: 10})
	if err != nil || searchRes.Total != 1 || searchRes.Tasks[0].ID != t2ID {
		t.Fatalf("unexpected search result: %+v err=%v", searchRes, err)
	}
	if searchRes.Tasks[0].SourcePassword != "" {
		t.Fatalf("ListTasks must not populate SourcePassword")
	}
	if err := s.DeleteTask(ctx, t2ID); err != nil {
		t.Fatalf("DeleteTask done task: %v", err)
	}
}

func TestSessionsTTLRotationAndAudit(t *testing.T) {
	dbPath := setupTestEnv(t, "admin")
	ctx := context.Background()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	tok1, csrf1, s1, err := s.CreateSession(ctx, "admin", "10.0.0.1", "TestAgent/1.0")
	if err != nil {
		t.Fatalf("CreateSession 1: %v", err)
	}
	tok2, _, s2, err := s.CreateSession(ctx, "admin", "10.0.0.2", "TestAgent/2.0")
	if err != nil {
		t.Fatalf("CreateSession 2: %v", err)
	}
	if tok1 == "" || csrf1 == "" || tok1 == tok2 {
		t.Fatalf("invalid generated tokens")
	}

	// Verify DB stores SHA-256 hash, not raw token.
	var storedHash string
	if err := s.DB().QueryRow("SELECT token_hash FROM Sessions WHERE id = ?", s1.ID).Scan(&storedHash); err != nil {
		t.Fatalf("query token_hash: %v", err)
	}
	if storedHash == tok1 || storedHash != HashSessionToken(tok1) {
		t.Fatalf("session token not hashed properly")
	}

	info, gotCSRF, err := s.ValidateAndTouchSession(ctx, tok1)
	if err != nil || info.ID != s1.ID || gotCSRF != csrf1 {
		t.Fatalf("ValidateAndTouchSession failed: err=%v info=%+v", err, info)
	}

	list, err := s.ListSessions(ctx, s1.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListSessions failed: len=%d err=%v", len(list), err)
	}
	if s2.ID == s1.ID {
		t.Fatalf("expected distinct session IDs")
	}

	// Rotate session 1 -> old token rejected, new token accepted.
	newTok1, newCSRF1, _, err := s.RotateSession(ctx, s1.ID)
	if err != nil || newTok1 == tok1 || newCSRF1 == csrf1 {
		t.Fatalf("RotateSession failed: err=%v", err)
	}
	if _, _, err := s.ValidateAndTouchSession(ctx, tok1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected old token rejected after rotation, got %v", err)
	}
	if _, _, err := s.ValidateAndTouchSession(ctx, newTok1); err != nil {
		t.Fatalf("expected new rotated token valid, got %v", err)
	}

	// TerminateOtherSessions keeps s1, revokes s2.
	if err := s.TerminateOtherSessions(ctx, "admin", s1.ID); err != nil {
		t.Fatalf("TerminateOtherSessions: %v", err)
	}
	if _, _, err := s.ValidateAndTouchSession(ctx, tok2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected session 2 revoked, got %v", err)
	}
	if _, _, err := s.ValidateAndTouchSession(ctx, newTok1); err != nil {
		t.Fatalf("expected session 1 still active, got %v", err)
	}

	// Test idle TTL expiration (2h + 1s).
	futureIdle := time.Now().Unix() + int64(SessionIdleTTL.Seconds()) + 1
	if _, _, err := s.validateAndTouchSessionAt(ctx, newTok1, futureIdle); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected idle TTL expiration, got %v", err)
	}

	// Create session 3 and test absolute TTL expiration (12h + 1s).
	tok3, _, _, err := s.CreateSession(ctx, "admin", "10.0.0.3", "TestAgent/3.0")
	if err != nil {
		t.Fatalf("CreateSession 3: %v", err)
	}
	futureAbs := time.Now().Unix() + int64(SessionAbsoluteTTL.Seconds()) + 1
	if _, _, err := s.validateAndTouchSessionAt(ctx, tok3, futureAbs); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected absolute TTL expiration, got %v", err)
	}

	// Audit log.
	if err := s.AddAudit(ctx, "admin", "test_action", "details here", "10.0.0.1"); err != nil {
		t.Fatalf("AddAudit: %v", err)
	}
	audits, err := s.ListAudit(ctx, 10)
	if err != nil || len(audits) != 1 || audits[0].Action != "test_action" {
		t.Fatalf("unexpected audits: %+v err=%v", audits, err)
	}
}

func TestIsDefaultAdminActiveCached(t *testing.T) {
	dbPath := setupTestEnv(t, "admin")
	ctx := context.Background()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if !s.IsDefaultAdminActive(ctx, "admin") {
		t.Fatalf("expected IsDefaultAdminActive to be true on fresh admin/admin")
	}
	if s.IsDefaultAdminActive(ctx, "other-admin") {
		t.Fatalf("expected IsDefaultAdminActive to be false for non-admin username")
	}

	if err := s.UpdateUserPassword(ctx, "admin", "new-strong-password-123"); err != nil {
		t.Fatalf("UpdateUserPassword: %v", err)
	}
	if s.IsDefaultAdminActive(ctx, "admin") {
		t.Fatalf("expected IsDefaultAdminActive to flip to false after password update")
	}

	start := time.Now()
	for i := 0; i < 1000; i++ {
		if s.IsDefaultAdminActive(ctx, "admin") {
			t.Fatalf("expected false on repeated read %d", i)
		}
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("expected O(1) atomic reads without bcrypt, 1000 calls took %v", elapsed)
	}
	_ = s.Close()

	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("re-open: %v", err)
	}
	defer s2.Close()
	if s2.IsDefaultAdminActive(ctx, "admin") {
		t.Fatalf("expected IsDefaultAdminActive to remain false after re-open")
	}
}

func TestDomainDestDAVURLPersistenceAndValidation(t *testing.T) {
	dbPath := setupTestEnv(t, "admin")
	ctx := context.Background()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	dom, err := s.CreateDomain(ctx, &model.Domain{
		Name:          "dav.example.com",
		SourceServer:  "ews.example.com",
		SourcePort:    443,
		SourceTLSMode: model.TLSModeEWS,
		DestServer:    "mail.example.com",
		DestPort:      993,
		DestTLSMode:   model.TLSModeTLS,
		DestDAVURL:    "https://mail.example.com/dav/",
	})
	if err != nil {
		t.Fatalf("CreateDomain with valid DestDAVURL: %v", err)
	}
	got, err := s.GetDomain(ctx, dom.ID)
	if err != nil {
		t.Fatalf("GetDomain: %v", err)
	}
	if got.DestDAVURL != "https://mail.example.com/dav/" {
		t.Fatalf("expected DestDAVURL %q, got %q", "https://mail.example.com/dav/", got.DestDAVURL)
	}

	invalidCases := []struct {
		name string
		url  string
	}{
		{"http scheme", "http://mail.example.com/dav/"},
		{"embedded creds", "https://user:pass@mail.example.com/dav/"},
		{"whitespace", "https://mail.example.com/dav path"},
		{"control char", "https://mail.example.com/dav/\x00"},
		{"query", "https://mail.example.com/dav/?x=1"},
		{"fragment", "https://mail.example.com/dav/#frag"},
		{"empty port", "https://mail.example.com:/dav/"},
		{"port out of range", "https://mail.example.com:70000/dav/"},
		{"malformed with secret", "https://user:supersecret@mail.example.com:badport/dav/"},
	}
	for _, tc := range invalidCases {
		_, err := s.CreateDomain(ctx, &model.Domain{
			Name:       "bad-" + tc.name + ".example.com",
			DestDAVURL: tc.url,
		})
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%s: expected ErrInvalidInput, got %v", tc.name, err)
		}
		if strings.Contains(err.Error(), "supersecret") {
			t.Fatalf("%s: error leaked secret: %v", tc.name, err)
		}
	}

	upperDom, err := s.CreateDomain(ctx, &model.Domain{
		Name:       "upper.example.com",
		DestDAVURL: "HTTPS://mail.example.com:8443/dav/",
	})
	if err != nil {
		t.Fatalf("CreateDomain with uppercase HTTPS scheme: %v", err)
	}
	if upperDom.DestDAVURL != "https://mail.example.com:8443/dav/" {
		t.Fatalf("expected normalized https scheme, got %q", upperDom.DestDAVURL)
	}

	got.DestDAVURL = ""
	updated, err := s.UpdateDomain(ctx, got)
	if err != nil {
		t.Fatalf("UpdateDomain clear DestDAVURL: %v", err)
	}
	if updated.DestDAVURL != "" {
		t.Fatalf("expected empty DestDAVURL after update, got %q", updated.DestDAVURL)
	}
	reloaded, err := s.GetDomain(ctx, dom.ID)
	if err != nil {
		t.Fatalf("GetDomain after update: %v", err)
	}
	if reloaded.DestDAVURL != "" {
		t.Fatalf("expected persisted empty DestDAVURL, got %q", reloaded.DestDAVURL)
	}
}

func TestTaskSyncScopePersistenceRetryAndComplete(t *testing.T) {
	dbPath := setupTestEnv(t, "admin")
	ctx := context.Background()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	ewsDom, err := s.CreateDomain(ctx, &model.Domain{
		Name:          "ews.example.com",
		SourceServer:  "ews.example.com",
		SourcePort:    443,
		SourceTLSMode: model.TLSModeEWS,
		DestServer:    "imap.example.com",
		DestPort:      993,
		DestTLSMode:   model.TLSModeTLS,
		DestDAVURL:    "https://dav.example.com/dav/",
	})
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}

	task, err := s.CreateTask(ctx, &model.Task{
		DomainID:            &ewsDom.ID,
		SourceAccount:       "ali@ews.example.com",
		SourcePassword:      "secret1",
		DestinationAccount:  "ali@imap.example.com",
		DestinationPassword: "secret2",
		SyncMail:            false,
		SyncCalendar:        true,
		SyncContacts:        true,
	})
	if err != nil {
		t.Fatalf("CreateTask EWS calendar+contacts: %v", err)
	}
	if task.SyncMail || !task.SyncCalendar || !task.SyncContacts {
		t.Fatalf("unexpected sync scopes: mail=%v cal=%v contacts=%v", task.SyncMail, task.SyncCalendar, task.SyncContacts)
	}
	if task.DestDAVURL != "https://dav.example.com/dav/" {
		t.Fatalf("expected inherited DestDAVURL %q, got %q", "https://dav.example.com/dav/", task.DestDAVURL)
	}

	if _, err := s.CreateTask(ctx, &model.Task{
		DomainID:            &ewsDom.ID,
		SourceAccount:       "none@ews.example.com",
		SourcePassword:      "secret1",
		DestinationAccount:  "none@imap.example.com",
		DestinationPassword: "secret2",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput when all scopes false, got %v", err)
	}

	if _, err := s.CreateTask(ctx, &model.Task{
		DomainID:            &ewsDom.ID,
		SourceAccount:       "tls@example.com",
		SourceServer:        "imap.example.com",
		SourcePort:          993,
		SourceTLSMode:       model.TLSModeTLS,
		SourcePassword:      "secret1",
		DestinationAccount:  "tls@imap.example.com",
		DestinationPassword: "secret2",
		SyncCalendar:        true,
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput when TLSModeTLS with SyncCalendar, got %v", err)
	}

	if err := s.CompleteTaskWithCounts(ctx, task.ID, model.TaskStatusDone, model.TaskPhaseCompleted, 10, 7, 4, 4096, "", "", "", nil); err != nil {
		t.Fatalf("CompleteTaskWithCounts: %v", err)
	}
	completed, err := s.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask after complete: %v", err)
	}
	if completed.MessagesCopied != 10 || completed.CalendarEventsCopied != 7 || completed.ContactsCopied != 4 || completed.BytesTransferred != 4096 {
		t.Fatalf("unexpected counts after CompleteTaskWithCounts: msgs=%d cal=%d contacts=%d bytes=%d",
			completed.MessagesCopied, completed.CalendarEventsCopied, completed.ContactsCopied, completed.BytesTransferred)
	}

	retried, err := s.RetryTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("RetryTask: %v", err)
	}
	if retried.CalendarEventsCopied != 0 || retried.ContactsCopied != 0 || retried.MessagesCopied != 0 {
		t.Fatalf("expected counts reset on RetryTask, got msgs=%d cal=%d contacts=%d",
			retried.MessagesCopied, retried.CalendarEventsCopied, retried.ContactsCopied)
	}
	if retried.SyncMail || !retried.SyncCalendar || !retried.SyncContacts || retried.DestDAVURL != "https://dav.example.com/dav/" {
		t.Fatalf("expected scopes and DestDAVURL preserved on RetryTask, got %+v", retried)
	}

	overrideTask, err := s.CreateTask(ctx, &model.Task{
		DomainID:            &ewsDom.ID,
		SourceAccount:       "override@ews.example.com",
		SourcePassword:      "secret1",
		DestinationAccount:  "override@imap.example.com",
		DestinationPassword: "secret2",
		SyncCalendar:        true,
		DestDAVURL:          "https://override.example.com/dav/",
	})
	if err != nil {
		t.Fatalf("CreateTask with explicit DestDAVURL override: %v", err)
	}
	if overrideTask.DestDAVURL != "https://override.example.com/dav/" {
		t.Fatalf("expected explicit DestDAVURL %q, got %q", "https://override.example.com/dav/", overrideTask.DestDAVURL)
	}

	if _, err := s.CreateTask(ctx, &model.Task{
		DomainID:            &ewsDom.ID,
		SourceAccount:       "badurl@ews.example.com",
		SourcePassword:      "secret1",
		DestinationAccount:  "badurl@imap.example.com",
		DestinationPassword: "secret2",
		SyncCalendar:        true,
		DestDAVURL:          "http://override.example.com/dav/",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid task-level DestDAVURL, got %v", err)
	}
}

func TestCreateTaskDestDAVURLInheritanceOnDestServerOverride(t *testing.T) {
	dbPath := setupTestEnv(t, "admin")
	ctx := context.Background()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	dom, err := s.CreateDomain(ctx, &model.Domain{
		Name:          "dav-inherit.example.com",
		SourceServer:  "ews.example.com",
		SourcePort:    443,
		SourceTLSMode: model.TLSModeEWS,
		DestServer:    "imap.dest.example.com",
		DestPort:      993,
		DestTLSMode:   model.TLSModeTLS,
		DestDAVURL:    "https://dav.dest.example.com/dav/",
	})
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}

	// Empty destination_server inherits dom.DestDAVURL.
	emptyOverride, err := s.CreateTask(ctx, &model.Task{
		DomainID:            &dom.ID,
		SourceAccount:       "a@ews.example.com",
		SourcePassword:      "p1",
		DestinationAccount:  "a@dest.example.com",
		DestinationPassword: "p2",
		SyncCalendar:        true,
	})
	if err != nil {
		t.Fatalf("CreateTask empty override: %v", err)
	}
	if emptyOverride.DestDAVURL != "https://dav.dest.example.com/dav/" {
		t.Fatalf("empty override DestDAVURL = %q, want inherited %q", emptyOverride.DestDAVURL, dom.DestDAVURL)
	}

	// Same host (case-insensitive + port) inherits dom.DestDAVURL.
	sameHostOverride, err := s.CreateTask(ctx, &model.Task{
		DomainID:            &dom.ID,
		SourceAccount:       "b@ews.example.com",
		SourcePassword:      "p1",
		DestinationAccount:  "b@dest.example.com",
		DestinationServer:   "IMAP.DEST.EXAMPLE.COM:993",
		DestinationPassword: "p2",
		SyncCalendar:        true,
	})
	if err != nil {
		t.Fatalf("CreateTask same-host override: %v", err)
	}
	if sameHostOverride.DestDAVURL != "https://dav.dest.example.com/dav/" {
		t.Fatalf("same-host override DestDAVURL = %q, want inherited %q", sameHostOverride.DestDAVURL, dom.DestDAVURL)
	}

	// Different destination_server host without explicit DestDAVURL must NOT inherit dom.DestDAVURL.
	diffHostOverride, err := s.CreateTask(ctx, &model.Task{
		DomainID:            &dom.ID,
		SourceAccount:       "c@ews.example.com",
		SourcePassword:      "p1",
		DestinationAccount:  "c@other.example.com",
		DestinationServer:   "mail.other.example.com",
		DestinationPassword: "p2",
		SyncCalendar:        true,
	})
	if err != nil {
		t.Fatalf("CreateTask different-host override: %v", err)
	}
	if diffHostOverride.DestDAVURL != "" {
		t.Fatalf("different-host override DestDAVURL = %q, want empty", diffHostOverride.DestDAVURL)
	}

	// Different destination_server with explicit DestDAVURL uses the explicit URL.
	diffHostExplicit, err := s.CreateTask(ctx, &model.Task{
		DomainID:            &dom.ID,
		SourceAccount:       "d@ews.example.com",
		SourcePassword:      "p1",
		DestinationAccount:  "d@other.example.com",
		DestinationServer:   "mail.other.example.com",
		DestinationPassword: "p2",
		SyncCalendar:        true,
		DestDAVURL:          "https://dav.other.example.com/dav/",
	})
	if err != nil {
		t.Fatalf("CreateTask different-host explicit DestDAVURL: %v", err)
	}
	if diffHostExplicit.DestDAVURL != "https://dav.other.example.com/dav/" {
		t.Fatalf("explicit override DestDAVURL = %q, want %q", diffHostExplicit.DestDAVURL, "https://dav.other.example.com/dav/")
	}
}

func TestDomainsMissingDestDAVURLMigration(t *testing.T) {
	dbPath := setupTestEnv(t, "admin")
	ctx := context.Background()

	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	legacyDomainsDDL := `
		CREATE TABLE Domains (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			display_name TEXT NOT NULL DEFAULT '',
			source_provider TEXT NOT NULL DEFAULT 'Custom',
			source_server TEXT NOT NULL DEFAULT '',
			source_port INTEGER NOT NULL DEFAULT 993,
			source_tls_mode TEXT NOT NULL DEFAULT 'tls',
			source_skip_tls_verify INTEGER NOT NULL DEFAULT 0,
			source_domain_suffix TEXT NOT NULL DEFAULT '',
			dest_provider TEXT NOT NULL DEFAULT 'Custom',
			dest_server TEXT NOT NULL DEFAULT '',
			dest_port INTEGER NOT NULL DEFAULT 993,
			dest_tls_mode TEXT NOT NULL DEFAULT 'tls',
			dest_skip_tls_verify INTEGER NOT NULL DEFAULT 0,
			dest_domain_suffix TEXT NOT NULL DEFAULT '',
			is_active INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL DEFAULT 0
		);
	`
	if _, err := rawDB.Exec(legacyDomainsDDL); err != nil {
		t.Fatalf("create legacy Domains table: %v", err)
	}
	if _, err := rawDB.Exec(`INSERT INTO Domains(id, name, display_name, is_active) VALUES(1, 'legacy.example.com', 'Legacy', 1)`); err != nil {
		t.Fatalf("insert legacy domain: %v", err)
	}
	_ = rawDB.Close()

	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open migrated DB: %v", err)
	}
	defer s.Close()

	dom, err := s.GetDomain(ctx, 1)
	if err != nil {
		t.Fatalf("GetDomain(1): %v", err)
	}
	if dom.DestDAVURL != "" {
		t.Fatalf("expected empty DestDAVURL after migration, got %q", dom.DestDAVURL)
	}
}
