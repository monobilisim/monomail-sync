package store

import (
	"context"
	"fmt"
	"time"

	"imap-sync/internal/model"
)

func (s *Store) AddAudit(ctx context.Context, user, action, details, ipAddress string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO AuditLog(user, action, details, ip_address, created_at) VALUES(?, ?, ?, ?, ?)`,
		user, action, details, ipAddress, time.Now().Unix(),
	)
	if err != nil {
		return fmt.Errorf("insert audit log: %w", err)
	}
	return nil
}

func (s *Store) ListAudit(ctx context.Context, limit int) ([]model.AuditEntry, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT id,
			COALESCE(user, ''),
			COALESCE(action, ''),
			COALESCE(details, ''),
			COALESCE(ip_address, ''),
			COALESCE(created_at, 0)
		FROM AuditLog
		ORDER BY created_at DESC, id DESC
		LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list audit log: %w", err)
	}
	defer rows.Close()

	entries := make([]model.AuditEntry, 0)
	for rows.Next() {
		var e model.AuditEntry
		if err := rows.Scan(&e.ID, &e.User, &e.Action, &e.Details, &e.IPAddress, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan audit log: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}
