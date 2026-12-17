package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"imap-sync/internal/crypto"
	"imap-sync/internal/model"
)

const taskSelectCols = `
	id,
	domain_id,
	COALESCE(domain_name, ''),
	bulk_job_id,
	COALESCE(source_account, ''),
	COALESCE(source_server, ''),
	COALESCE(source_port, 0),
	COALESCE(source_tls_mode, ''),
	COALESCE(source_skip_tls_verify, 0),
	COALESCE(source_password, ''),
	COALESCE(destination_account, ''),
	COALESCE(destination_server, ''),
	COALESCE(dest_port, 0),
	COALESCE(dest_tls_mode, ''),
	COALESCE(dest_skip_tls_verify, 0),
	COALESCE(destination_password, ''),
	COALESCE(sync_mail, 1),
	COALESCE(sync_calendar, 0),
	COALESCE(sync_contacts, 0),
	COALESCE(dest_dav_url, ''),
	COALESCE(status, 'Pending'),
	COALESCE(phase, 'queued'),
	COALESCE(progress_percent, 0),
	COALESCE(current_folder, ''),
	COALESCE(folders_done, 0),
	COALESCE(folders_total, 0),
	COALESCE(msgs_done, 0),
	COALESCE(msgs_total, 0),
	COALESCE(speed, ''),
	COALESCE(bytes_copied, ''),
	COALESCE(eta_seconds, 0),
	COALESCE(messages_copied, 0),
	COALESCE(calendar_events_copied, 0),
	COALESCE(contacts_copied, 0),
	COALESCE(bytes_transferred, 0),
	COALESCE(logfile, ''),
	COALESCE(error_category, ''),
	COALESCE(error_detail, ''),
	COALESCE(error_hint, ''),
	COALESCE(steps_json, '[]'),
	COALESCE(created_at, 0),
	COALESCE(started_at, 0),
	COALESCE(ended_at, 0)`

type taskScanner interface {
	Scan(dest ...any) error
}

func scanTask(sc taskScanner, decryptPasswords bool) (*model.Task, error) {
	var t model.Task
	var domainID, bulkJobID sql.NullInt64
	var srcMode, dstMode, status, phase, errCat, stepsJSON string
	var srcSkip, dstSkip, syncMail, syncCal, syncContacts int

	err := sc.Scan(
		&t.ID,
		&domainID,
		&t.DomainName,
		&bulkJobID,
		&t.SourceAccount,
		&t.SourceServer,
		&t.SourcePort,
		&srcMode,
		&srcSkip,
		&t.SourcePassword,
		&t.DestinationAccount,
		&t.DestinationServer,
		&t.DestinationPort,
		&dstMode,
		&dstSkip,
		&t.DestinationPassword,
		&syncMail,
		&syncCal,
		&syncContacts,
		&t.DestDAVURL,
		&status,
		&phase,
		&t.ProgressPercent,
		&t.CurrentFolder,
		&t.FoldersDone,
		&t.FoldersTotal,
		&t.MsgsDone,
		&t.MsgsTotal,
		&t.Speed,
		&t.BytesCopied,
		&t.EtaSeconds,
		&t.MessagesCopied,
		&t.CalendarEventsCopied,
		&t.ContactsCopied,
		&t.BytesTransferred,
		&t.LogFile,
		&errCat,
		&t.ErrorDetail,
		&t.ErrorHint,
		&stepsJSON,
		&t.CreatedAt,
		&t.StartedAt,
		&t.EndedAt,
	)
	if err != nil {
		return nil, err
	}

	if domainID.Valid {
		v := domainID.Int64
		t.DomainID = &v
	}
	if bulkJobID.Valid {
		v := bulkJobID.Int64
		t.BulkJobID = &v
	}

	t.SourceTLSMode = model.TLSMode(srcMode)
	t.DestTLSMode = model.TLSMode(dstMode)
	t.SourceSkipTLSVerify = srcSkip == 1
	t.DestSkipTLSVerify = dstSkip == 1
	t.SyncMail = syncMail == 1
	t.SyncCalendar = syncCal == 1
	t.SyncContacts = syncContacts == 1
	t.Status = model.TaskStatus(status)
	if t.Status == "" {
		t.Status = model.TaskStatusPending
	}
	t.Phase = model.TaskPhase(phase)
	if t.Phase == "" {
		t.Phase = model.TaskPhaseQueued
	}
	t.ErrorCategory = model.SyncErrorCategory(errCat)

	if stepsJSON != "" && stepsJSON != "[]" {
		var steps []model.TaskStep
		if unmarshalErr := json.Unmarshal([]byte(stepsJSON), &steps); unmarshalErr == nil {
			t.Steps = steps
		}
	}
	if t.Steps == nil {
		t.Steps = []model.TaskStep{}
	}

	if decryptPasswords {
		if t.SourcePassword != "" && crypto.IsEncrypted(t.SourcePassword) {
			dec, decErr := crypto.DecryptString(t.SourcePassword)
			if decErr != nil {
				return nil, fmt.Errorf("decrypt source password for task %d: %w", t.ID, decErr)
			}
			t.SourcePassword = dec
		}
		if t.DestinationPassword != "" && crypto.IsEncrypted(t.DestinationPassword) {
			dec, decErr := crypto.DecryptString(t.DestinationPassword)
			if decErr != nil {
				return nil, fmt.Errorf("decrypt destination password for task %d: %w", t.ID, decErr)
			}
			t.DestinationPassword = dec
		}
	} else {
		t.SourcePassword = ""
		t.DestinationPassword = ""
	}

	return &t, nil
}

func marshalSteps(steps []model.TaskStep) string {
	if len(steps) == 0 {
		return "[]"
	}
	b, err := json.Marshal(steps)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func (s *Store) CreateTask(ctx context.Context, t *model.Task) (*model.Task, error) {
	if t == nil {
		return nil, ErrInvalidInput
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin create task tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	created, err := s.insertTaskTx(ctx, tx, t)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit create task: %w", err)
	}
	return s.GetTask(ctx, created.ID)
}

func (s *Store) CreateTasksForBulkJob(ctx context.Context, jobID int64, tasks []model.Task) ([]model.Task, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin bulk tasks tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	out := make([]model.Task, 0, len(tasks))
	for i := range tasks {
		copyTask := tasks[i]
		jid := jobID
		copyTask.BulkJobID = &jid
		inserted, err := s.insertTaskTx(ctx, tx, &copyTask)
		if err != nil {
			return nil, err
		}
		out = append(out, *inserted)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit bulk tasks: %w", err)
	}
	return out, nil
}

func (s *Store) insertTaskTx(ctx context.Context, tx *sql.Tx, t *model.Task) (*model.Task, error) {
	if strings.TrimSpace(t.SourceAccount) == "" || strings.TrimSpace(t.DestinationAccount) == "" {
		return nil, fmt.Errorf("%w: source and destination accounts are required", ErrInvalidInput)
	}
	if !t.HasAnySyncScope() {
		return nil, fmt.Errorf("%w: at least one sync scope must be enabled", ErrInvalidInput)
	}

	var dom *model.Domain
	if t.DomainID != nil && *t.DomainID > 0 {
		row := tx.QueryRowContext(ctx, "SELECT "+domainSelectCols+" FROM Domains WHERE id = ?", *t.DomainID)
		if d, err := scanDomain(row); err == nil {
			dom = d
			if strings.TrimSpace(t.DomainName) == "" {
				t.DomainName = d.Name
			}
		}
	}
	if dom == nil && strings.TrimSpace(t.DomainName) == "" {
		row := tx.QueryRowContext(ctx, "SELECT "+domainSelectCols+" FROM Domains WHERE is_active = 1 ORDER BY id ASC LIMIT 1")
		if d, err := scanDomain(row); err == nil {
			dom = d
			if t.DomainID == nil {
				id := d.ID
				t.DomainID = &id
			}
			t.DomainName = d.Name
		}
	}

	srcHost, srcPort, srcMode := resolveTaskSideDefaults(t.SourceServer, t.SourcePort, t.SourceTLSMode, dom, true)
	dstHost, dstPort, dstMode := resolveTaskSideDefaults(t.DestinationServer, t.DestinationPort, t.DestTLSMode, dom, false)

	if srcMode != model.TLSModeEWS && (t.SyncCalendar || t.SyncContacts) {
		return nil, fmt.Errorf("%w: calendar and contacts sync require EWS source", ErrInvalidInput)
	}

	destDAVURL, err := ValidateDAVURL(t.DestDAVURL)
	if err != nil {
		return nil, err
	}
	if destDAVURL == "" && dom != nil {
		destDAVURL, err = ValidateDAVURL(dom.DestDAVURL)
		if err != nil {
			return nil, err
		}
	}

	encSrcPass := ""
	if t.SourcePassword != "" {
		var err error
		encSrcPass, err = crypto.EncryptString(t.SourcePassword)
		if err != nil {
			return nil, fmt.Errorf("encrypt source password: %w", err)
		}
	}
	encDstPass := ""
	if t.DestinationPassword != "" {
		var err error
		encDstPass, err = crypto.EncryptString(t.DestinationPassword)
		if err != nil {
			return nil, fmt.Errorf("encrypt destination password: %w", err)
		}
	}

	status := t.Status
	if status == "" {
		status = model.TaskStatusPending
	}
	phase := t.Phase
	if phase == "" {
		phase = model.TaskPhaseQueued
	}
	createdAt := t.CreatedAt
	if createdAt == 0 {
		createdAt = time.Now().Unix()
	}

	var domIDVal any
	if t.DomainID != nil {
		domIDVal = *t.DomainID
	}
	var bulkIDVal any
	if t.BulkJobID != nil {
		bulkIDVal = *t.BulkJobID
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO Tasks(
			domain_id, domain_name, bulk_job_id,
			source_account, source_server, source_port, source_tls_mode, source_skip_tls_verify, source_password,
			destination_account, destination_server, dest_port, dest_tls_mode, dest_skip_tls_verify, destination_password,
			sync_mail, sync_calendar, sync_contacts, dest_dav_url,
			status, phase, progress_percent, current_folder, folders_done, folders_total, msgs_done, msgs_total,
			speed, bytes_copied, eta_seconds, logfile, messages_copied, calendar_events_copied, contacts_copied, bytes_transferred,
			error_category, error_detail, error_hint, steps_json, created_at, started_at, ended_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		domIDVal, t.DomainName, bulkIDVal,
		strings.TrimSpace(t.SourceAccount), srcHost, srcPort, string(srcMode), boolToInt(t.SourceSkipTLSVerify), encSrcPass,
		strings.TrimSpace(t.DestinationAccount), dstHost, dstPort, string(dstMode), boolToInt(t.DestSkipTLSVerify), encDstPass,
		boolToInt(t.SyncMail), boolToInt(t.SyncCalendar), boolToInt(t.SyncContacts), destDAVURL,
		string(status), string(phase), t.ProgressPercent, t.CurrentFolder, t.FoldersDone, t.FoldersTotal, t.MsgsDone, t.MsgsTotal,
		t.Speed, t.BytesCopied, t.EtaSeconds, t.LogFile, t.MessagesCopied, t.CalendarEventsCopied, t.ContactsCopied, t.BytesTransferred,
		string(t.ErrorCategory), t.ErrorDetail, t.ErrorHint, marshalSteps(t.Steps), createdAt, t.StartedAt, t.EndedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("insert task: %w", err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("task last insert id: %w", err)
	}

	out := *t
	out.ID = id
	out.SourceServer = srcHost
	out.SourcePort = srcPort
	out.SourceTLSMode = srcMode
	out.DestinationServer = dstHost
	out.DestinationPort = dstPort
	out.DestTLSMode = dstMode
	out.DestDAVURL = destDAVURL
	out.Status = status
	out.Phase = phase
	out.CreatedAt = createdAt
	if out.Steps == nil {
		out.Steps = []model.TaskStep{}
	}
	return &out, nil
}

func (s *Store) GetTask(ctx context.Context, id int64) (*model.Task, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+taskSelectCols+" FROM Tasks WHERE id = ?", id)
	t, err := scanTask(row, true)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get task %d: %w", id, err)
	}
	return t, nil
}

func escapeLike(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(q) + "%"
}

func (s *Store) ListTasks(ctx context.Context, filter model.TaskFilter) (*model.TaskListResult, error) {
	page := filter.Page
	if page < 1 {
		page = 1
	}
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 200 {
		pageSize = 200
	}

	var conds []string
	var args []any

	if filter.DomainID != nil {
		conds = append(conds, "domain_id = ?")
		args = append(args, *filter.DomainID)
	}
	if st := strings.TrimSpace(filter.Status); st != "" && !strings.EqualFold(st, "all") {
		conds = append(conds, "status = ?")
		args = append(args, st)
	}
	if q := strings.TrimSpace(filter.Query); q != "" {
		like := escapeLike(q)
		conds = append(conds, `(
			COALESCE(source_account, '') LIKE ? ESCAPE '\' OR
			COALESCE(destination_account, '') LIKE ? ESCAPE '\' OR
			COALESCE(source_server, '') LIKE ? ESCAPE '\' OR
			COALESCE(destination_server, '') LIKE ? ESCAPE '\' OR
			COALESCE(domain_name, '') LIKE ? ESCAPE '\'
		)`)
		args = append(args, like, like, like, like, like)
	}

	whereClause := ""
	if len(conds) > 0 {
		whereClause = " WHERE " + strings.Join(conds, " AND ")
	}

	var total int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM Tasks"+whereClause, args...).Scan(&total); err != nil {
		return nil, fmt.Errorf("count tasks: %w", err)
	}

	totalPages := 1
	if total > 0 {
		totalPages = (total + pageSize - 1) / pageSize
	}
	if page > totalPages {
		page = totalPages
	}
	offset := (page - 1) * pageSize

	queryArgs := append(append([]any{}, args...), pageSize, offset)
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+taskSelectCols+" FROM Tasks"+whereClause+" ORDER BY id DESC LIMIT ? OFFSET ?",
		queryArgs...,
	)
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	defer rows.Close()

	tasks := make([]model.Task, 0)
	for rows.Next() {
		t, err := scanTask(rows, false)
		if err != nil {
			return nil, fmt.Errorf("scan task: %w", err)
		}
		tasks = append(tasks, *t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &model.TaskListResult{
		Tasks:      tasks,
		Total:      total,
		Page:       page,
		PageSize:   pageSize,
		TotalPages: totalPages,
	}, nil
}

func (s *Store) ListPendingTasks(ctx context.Context, limit int) ([]model.Task, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+taskSelectCols+" FROM Tasks WHERE status = ? ORDER BY id ASC LIMIT ?",
		string(model.TaskStatusPending), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending tasks: %w", err)
	}
	defer rows.Close()

	tasks := make([]model.Task, 0)
	for rows.Next() {
		t, err := scanTask(rows, true)
		if err != nil {
			return nil, fmt.Errorf("scan pending task: %w", err)
		}
		tasks = append(tasks, *t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tasks, nil
}

func (s *Store) UpdateTaskStart(ctx context.Context, id int64, logFile string) error {
	now := time.Now().Unix()
	res, err := s.db.ExecContext(ctx,
		`UPDATE Tasks SET status = ?, phase = ?, started_at = ?, ended_at = 0, logfile = ? WHERE id = ?`,
		string(model.TaskStatusInProgress), string(model.TaskPhaseConnecting), now, logFile, id,
	)
	if err != nil {
		return fmt.Errorf("update task start %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateTaskProgress(ctx context.Context, id int64, p model.TaskProgress) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE Tasks SET
			phase = ?,
			progress_percent = ?,
			current_folder = ?,
			folders_done = ?,
			folders_total = ?,
			msgs_done = ?,
			msgs_total = ?,
			speed = ?,
			bytes_copied = ?,
			eta_seconds = ?,
			steps_json = ?
		WHERE id = ?`,
		string(p.Phase),
		p.Percent,
		p.CurrentFolder,
		p.FoldersDone,
		p.FoldersTotal,
		p.MsgsDone,
		p.MsgsTotal,
		p.Speed,
		p.BytesCopied,
		p.EtaSeconds,
		marshalSteps(p.Steps),
		id,
	)
	if err != nil {
		return fmt.Errorf("update task progress %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) CompleteTask(
	ctx context.Context,
	id int64,
	status model.TaskStatus,
	phase model.TaskPhase,
	msgsCopied int,
	bytesTransferred int64,
	errCat model.SyncErrorCategory,
	errDetail, errHint string,
	steps []model.TaskStep,
) error {
	return s.CompleteTaskWithCounts(ctx, id, status, phase, msgsCopied, 0, 0, bytesTransferred, errCat, errDetail, errHint, steps)
}

func (s *Store) CompleteTaskWithCounts(
	ctx context.Context,
	id int64,
	status model.TaskStatus,
	phase model.TaskPhase,
	msgsCopied, calCopied, contactsCopied int,
	bytesTransferred int64,
	errCat model.SyncErrorCategory,
	errDetail, errHint string,
	steps []model.TaskStep,
) error {
	now := time.Now().Unix()
	progress := 0
	if status == model.TaskStatusDone {
		progress = 100
	}

	res, err := s.db.ExecContext(ctx, `
		UPDATE Tasks SET
			status = ?,
			phase = ?,
			progress_percent = CASE WHEN ? = 100 THEN 100 ELSE progress_percent END,
			messages_copied = ?,
			calendar_events_copied = ?,
			contacts_copied = ?,
			bytes_transferred = ?,
			error_category = ?,
			error_detail = ?,
			error_hint = ?,
			steps_json = ?,
			ended_at = ?
		WHERE id = ?`,
		string(status),
		string(phase),
		progress,
		msgsCopied,
		calCopied,
		contactsCopied,
		bytesTransferred,
		string(errCat),
		errDetail,
		errHint,
		marshalSteps(steps),
		now,
		id,
	)
	if err != nil {
		return fmt.Errorf("complete task %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func finalizeCancelledStepsJSON(raw, reason string, now int64) string {
	var steps []model.TaskStep
	_ = json.Unmarshal([]byte(raw), &steps)
	if len(steps) == 0 {
		return "[]"
	}
	for i := range steps {
		switch steps[i].Key {
		case "result":
			steps[i].Status = "cancelled"
			if reason != "" {
				steps[i].Detail = reason
			}
			steps[i].Timestamp = now
		default:
			if steps[i].Status == "running" {
				steps[i].Status = "cancelled"
				if reason != "" && steps[i].Detail == "" {
					steps[i].Detail = reason
				}
				steps[i].Timestamp = now
			} else if steps[i].Status == "pending" {
				steps[i].Status = "skipped"
			}
		}
	}
	return marshalSteps(steps)
}

func (s *Store) CancelTask(ctx context.Context, id int64, reason string) error {
	var currentStatus, rawSteps string
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(status, ''), COALESCE(steps_json, '[]') FROM Tasks WHERE id = ?", id).Scan(&currentStatus, &rawSteps)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("check task %d for cancel: %w", id, err)
	}

	if currentStatus != string(model.TaskStatusPending) && currentStatus != string(model.TaskStatusInProgress) {
		return nil
	}

	now := time.Now().Unix()
	stepsJSON := finalizeCancelledStepsJSON(rawSteps, reason, now)
	_, err = s.db.ExecContext(ctx,
		`UPDATE Tasks SET status = ?, phase = ?, error_hint = ?, steps_json = ?, ended_at = ? WHERE id = ?`,
		string(model.TaskStatusCancelled), string(model.TaskPhaseCancelled), reason, stepsJSON, now, id,
	)
	if err != nil {
		return fmt.Errorf("cancel task %d: %w", id, err)
	}
	return nil
}

func (s *Store) RetryTask(ctx context.Context, id int64) (*model.Task, error) {
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return nil, err
	}
	if t.Status == model.TaskStatusInProgress {
		return nil, ErrTaskInProgress
	}

	var dom *model.Domain
	if t.DomainID != nil && *t.DomainID > 0 {
		dom, _ = s.GetDomain(ctx, *t.DomainID)
	}
	if dom == nil {
		dom, _ = s.GetActiveDomain(ctx)
	}

	srcHost, srcPort, srcMode := resolveTaskSideDefaults(t.SourceServer, t.SourcePort, t.SourceTLSMode, dom, true)
	dstHost, dstPort, dstMode := resolveTaskSideDefaults(t.DestinationServer, t.DestinationPort, t.DestTLSMode, dom, false)

	if srcMode != model.TLSModeEWS && (t.SyncCalendar || t.SyncContacts) {
		return nil, fmt.Errorf("%w: calendar and contacts sync require EWS source", ErrInvalidInput)
	}

	destDAVURL, err := ValidateDAVURL(t.DestDAVURL)
	if err != nil {
		return nil, err
	}
	if destDAVURL == "" && dom != nil {
		destDAVURL, err = ValidateDAVURL(dom.DestDAVURL)
		if err != nil {
			return nil, err
		}
	}

	res, err := s.db.ExecContext(ctx, `
		UPDATE Tasks SET
			source_server = ?, source_port = ?, source_tls_mode = ?,
			destination_server = ?, dest_port = ?, dest_tls_mode = ?,
			status = ?, phase = ?, progress_percent = 0,
			current_folder = '', folders_done = 0, folders_total = 0,
			msgs_done = 0, msgs_total = 0, speed = '', bytes_copied = '', eta_seconds = 0,
			messages_copied = 0, calendar_events_copied = 0, contacts_copied = 0, bytes_transferred = 0,
			error_category = '', error_detail = '', error_hint = '',
			steps_json = '[]', started_at = 0, ended_at = 0
		WHERE id = ? AND status != ?`,
		srcHost, srcPort, string(srcMode),
		dstHost, dstPort, string(dstMode),
		string(model.TaskStatusPending), string(model.TaskPhaseQueued),
		id, string(model.TaskStatusInProgress),
	)
	if err != nil {
		return nil, fmt.Errorf("retry task %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrTaskInProgress
	}
	return s.GetTask(ctx, id)
}

func (s *Store) DeleteTask(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete task tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var status string
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(status, '') FROM Tasks WHERE id = ?", id).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("check task %d: %w", id, err)
	}
	if status == string(model.TaskStatusInProgress) {
		return ErrTaskInProgress
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM Tasks WHERE id = ?", id); err != nil {
		return fmt.Errorf("delete task %d: %w", id, err)
	}
	return tx.Commit()
}

func (s *Store) GetDashboardStats(ctx context.Context, domainID *int64) (*model.DashboardStats, error) {
	query := "SELECT COALESCE(status, ''), COUNT(*) FROM Tasks"
	var args []any
	if domainID != nil {
		query += " WHERE domain_id = ?"
		args = append(args, *domainID)
	}
	query += " GROUP BY status"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query dashboard stats: %w", err)
	}
	defer rows.Close()

	stats := &model.DashboardStats{}
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return nil, fmt.Errorf("scan dashboard stat: %w", err)
		}
		stats.TotalTasks += count
		switch model.TaskStatus(status) {
		case model.TaskStatusDone:
			stats.CompletedTasks += count
		case model.TaskStatusError:
			stats.FailedTasks += count
		case model.TaskStatusPending:
			stats.PendingTasks += count
		case model.TaskStatusInProgress:
			stats.InProgressTasks += count
		case model.TaskStatusCancelled:
			stats.CancelledTasks += count
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	finished := stats.CompletedTasks + stats.FailedTasks + stats.CancelledTasks
	if finished == 0 {
		stats.SuccessRate = 0.0
	} else {
		stats.SuccessRate = math.Round(float64(stats.CompletedTasks)/float64(finished)*10000) / 100
	}

	return stats, nil
}
