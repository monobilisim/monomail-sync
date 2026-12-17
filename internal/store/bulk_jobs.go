package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"imap-sync/internal/model"
)

func (s *Store) CreateBulkJob(ctx context.Context, job *model.BulkJob, tasks []model.Task) (*model.BulkJob, error) {
	if job == nil {
		return nil, ErrInvalidInput
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin create bulk job tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if job.DomainID != nil && *job.DomainID > 0 && strings.TrimSpace(job.DomainName) == "" {
		row := tx.QueryRowContext(ctx, "SELECT "+domainSelectCols+" FROM Domains WHERE id = ?", *job.DomainID)
		if d, err := scanDomain(row); err == nil {
			job.DomainName = d.Name
		}
	} else if job.DomainID == nil && strings.TrimSpace(job.DomainName) == "" {
		row := tx.QueryRowContext(ctx, "SELECT "+domainSelectCols+" FROM Domains WHERE is_active = 1 ORDER BY id ASC LIMIT 1")
		if d, err := scanDomain(row); err == nil {
			id := d.ID
			job.DomainID = &id
			job.DomainName = d.Name
		}
	}

	now := time.Now().Unix()
	if job.CreatedAt == 0 {
		job.CreatedAt = now
	}
	if job.Status == "" {
		job.Status = model.BulkStatusQueued
	}
	job.Name = strings.TrimSpace(job.Name)
	if job.Name == "" {
		job.Name = fmt.Sprintf("Bulk Migration %s", time.Unix(job.CreatedAt, 0).UTC().Format("2006-01-02 15:04"))
	}

	var domIDVal any
	if job.DomainID != nil {
		domIDVal = *job.DomainID
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO BulkJobs(
			domain_id, domain_name, name, status,
			total_items, completed_items, failed_items, cancelled_items,
			created_by, created_at, started_at, ended_at
		) VALUES(?, ?, ?, ?, ?, 0, 0, 0, ?, ?, 0, 0)`,
		domIDVal, job.DomainName, job.Name, job.Status,
		len(tasks), job.CreatedBy, job.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("insert bulk job: %w", err)
	}

	jobID, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("bulk job last insert id: %w", err)
	}

	for i := range tasks {
		t := tasks[i]
		jid := jobID
		t.BulkJobID = &jid
		if t.DomainID == nil && job.DomainID != nil {
			did := *job.DomainID
			t.DomainID = &did
		}
		if strings.TrimSpace(t.DomainName) == "" {
			t.DomainName = job.DomainName
		}
		if _, err := s.insertTaskTx(ctx, tx, &t); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit create bulk job: %w", err)
	}
	return s.GetBulkJob(ctx, jobID)
}

func (s *Store) GetBulkJob(ctx context.Context, id int64) (*model.BulkJob, error) {
	var job model.BulkJob
	var domainID sql.NullInt64

	err := s.db.QueryRowContext(ctx, `
		SELECT id, domain_id, COALESCE(domain_name, ''), COALESCE(name, ''), COALESCE(status, 'queued'),
			COALESCE(created_by, ''), COALESCE(created_at, 0), COALESCE(started_at, 0), COALESCE(ended_at, 0)
		FROM BulkJobs WHERE id = ?`, id,
	).Scan(
		&job.ID, &domainID, &job.DomainName, &job.Name, &job.Status,
		&job.CreatedBy, &job.CreatedAt, &job.StartedAt, &job.EndedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get bulk job %d: %w", id, err)
	}
	if domainID.Valid {
		v := domainID.Int64
		job.DomainID = &v
	}

	rows, err := s.db.QueryContext(ctx,
		"SELECT "+taskSelectCols+" FROM Tasks WHERE bulk_job_id = ? ORDER BY id ASC",
		id,
	)
	if err != nil {
		return nil, fmt.Errorf("query bulk job %d tasks: %w", id, err)
	}
	defer rows.Close()

	tasks := make([]model.Task, 0)
	for rows.Next() {
		t, err := scanTask(rows, false)
		if err != nil {
			return nil, fmt.Errorf("scan bulk job task: %w", err)
		}
		tasks = append(tasks, *t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	job.Tasks = tasks
	applyBulkRollup(&job, tasks)
	return &job, nil
}

func (s *Store) ListBulkJobs(ctx context.Context, domainID *int64, limit int) ([]model.BulkJob, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}

	query := `
		SELECT id, domain_id, COALESCE(domain_name, ''), COALESCE(name, ''), COALESCE(status, 'queued'),
			COALESCE(created_by, ''), COALESCE(created_at, 0), COALESCE(started_at, 0), COALESCE(ended_at, 0)
		FROM BulkJobs`
	var args []any
	if domainID != nil {
		query += " WHERE domain_id = ?"
		args = append(args, *domainID)
	}
	query += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list bulk jobs: %w", err)
	}
	defer rows.Close()

	jobs := make([]model.BulkJob, 0)
	for rows.Next() {
		var job model.BulkJob
		var did sql.NullInt64
		if err := rows.Scan(
			&job.ID, &did, &job.DomainName, &job.Name, &job.Status,
			&job.CreatedBy, &job.CreatedAt, &job.StartedAt, &job.EndedAt,
		); err != nil {
			return nil, fmt.Errorf("scan bulk job: %w", err)
		}
		if did.Valid {
			v := did.Int64
			job.DomainID = &v
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for i := range jobs {
		childRows, err := s.db.QueryContext(ctx,
			"SELECT COALESCE(status, 'Pending'), COALESCE(started_at, 0), COALESCE(ended_at, 0) FROM Tasks WHERE bulk_job_id = ?",
			jobs[i].ID,
		)
		if err != nil {
			return nil, fmt.Errorf("rollup bulk job %d tasks: %w", jobs[i].ID, err)
		}
		var childTasks []model.Task
		for childRows.Next() {
			var st string
			var started, ended int64
			if err := childRows.Scan(&st, &started, &ended); err != nil {
				_ = childRows.Close()
				return nil, fmt.Errorf("scan rollup task for bulk job %d: %w", jobs[i].ID, err)
			}
			childTasks = append(childTasks, model.Task{
				Status:    model.TaskStatus(st),
				StartedAt: started,
				EndedAt:   ended,
			})
		}
		if err := childRows.Err(); err != nil {
			_ = childRows.Close()
			return nil, err
		}
		_ = childRows.Close()
		applyBulkRollup(&jobs[i], childTasks)
	}

	return jobs, nil
}

func applyBulkRollup(job *model.BulkJob, tasks []model.Task) {
	job.TotalItems = len(tasks)
	job.CompletedItems = 0
	job.FailedItems = 0
	job.CancelledItems = 0

	if len(tasks) == 0 {
		if job.Status == "" {
			job.Status = model.BulkStatusQueued
		}
		return
	}

	var pendingCount, inProgressCount int
	var minStarted, maxEnded int64

	for _, t := range tasks {
		switch t.Status {
		case model.TaskStatusDone:
			job.CompletedItems++
		case model.TaskStatusError:
			job.FailedItems++
		case model.TaskStatusCancelled:
			job.CancelledItems++
		case model.TaskStatusInProgress:
			inProgressCount++
		default:
			pendingCount++
		}
		if t.StartedAt > 0 && (minStarted == 0 || t.StartedAt < minStarted) {
			minStarted = t.StartedAt
		}
		if t.EndedAt > maxEnded {
			maxEnded = t.EndedAt
		}
	}

	if minStarted > 0 {
		job.StartedAt = minStarted
	}

	switch {
	case inProgressCount > 0 || (pendingCount > 0 && (job.CompletedItems > 0 || job.FailedItems > 0 || job.CancelledItems > 0)):
		job.Status = model.BulkStatusRunning
		job.EndedAt = 0
	case pendingCount == job.TotalItems:
		job.Status = model.BulkStatusQueued
		job.EndedAt = 0
	case job.CompletedItems == job.TotalItems:
		job.Status = model.BulkStatusCompleted
		job.EndedAt = maxEnded
	case job.CancelledItems == job.TotalItems:
		job.Status = model.BulkStatusCancelled
		job.EndedAt = maxEnded
	case job.FailedItems == job.TotalItems:
		job.Status = model.BulkStatusFailed
		job.EndedAt = maxEnded
	case job.FailedItems > 0 || job.CancelledItems > 0:
		job.Status = model.BulkStatusPartialFailed
		job.EndedAt = maxEnded
	default:
		job.Status = model.BulkStatusRunning
		job.EndedAt = 0
	}
}
