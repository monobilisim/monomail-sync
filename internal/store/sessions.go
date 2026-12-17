package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"imap-sync/internal/model"
)

const (
	SessionAbsoluteTTL = 12 * time.Hour
	SessionIdleTTL     = 2 * time.Hour
	sessionTokenBytes  = 32
)

func generateOpaqueToken() (string, error) {
	b := make([]byte, sessionTokenBytes)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func HashSessionToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

func (s *Store) CreateSession(ctx context.Context, user, ipAddress, userAgent string) (string, string, *model.SessionInfo, error) {
	rawToken, err := generateOpaqueToken()
	if err != nil {
		return "", "", nil, err
	}
	csrfToken, err := generateOpaqueToken()
	if err != nil {
		return "", "", nil, err
	}

	tokenHash := HashSessionToken(rawToken)
	now := time.Now().Unix()
	expiresAt := now + int64(SessionAbsoluteTTL.Seconds())

	res, err := s.db.ExecContext(ctx, `
		INSERT INTO Sessions(user, ip_address, user_agent, created_at, last_activity, active, token_hash, csrf_token, expires_at)
		VALUES(?, ?, ?, ?, ?, 1, ?, ?, ?)`,
		user, ipAddress, userAgent, now, now, tokenHash, csrfToken, expiresAt,
	)
	if err != nil {
		return "", "", nil, fmt.Errorf("insert session: %w", err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return "", "", nil, fmt.Errorf("session last insert id: %w", err)
	}

	info := &model.SessionInfo{
		ID:           id,
		User:         user,
		IPAddress:    ipAddress,
		UserAgent:    userAgent,
		CreatedAt:    now,
		LastActivity: now,
		ExpiresAt:    expiresAt,
		Active:       true,
		IsCurrent:    true,
	}
	return rawToken, csrfToken, info, nil
}

func (s *Store) ValidateAndTouchSession(ctx context.Context, rawToken string) (*model.SessionInfo, string, error) {
	return s.validateAndTouchSessionAt(ctx, rawToken, time.Now().Unix())
}

func (s *Store) validateAndTouchSessionAt(ctx context.Context, rawToken string, now int64) (*model.SessionInfo, string, error) {
	if rawToken == "" {
		return nil, "", ErrNotFound
	}
	tokenHash := HashSessionToken(rawToken)

	var info model.SessionInfo
	var csrfToken string
	var active int
	err := s.db.QueryRowContext(ctx, `
		SELECT id,
			COALESCE(user, ''),
			COALESCE(ip_address, ''),
			COALESCE(user_agent, ''),
			COALESCE(created_at, 0),
			COALESCE(last_activity, 0),
			COALESCE(expires_at, 0),
			COALESCE(active, 0),
			COALESCE(csrf_token, '')
		FROM Sessions
		WHERE token_hash = ? AND active = 1
		LIMIT 1`,
		tokenHash,
	).Scan(
		&info.ID,
		&info.User,
		&info.IPAddress,
		&info.UserAgent,
		&info.CreatedAt,
		&info.LastActivity,
		&info.ExpiresAt,
		&active,
		&csrfToken,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", fmt.Errorf("validate session: %w", err)
	}

	idleDeadline := info.LastActivity + int64(SessionIdleTTL.Seconds())
	if active != 1 || info.ExpiresAt <= now || idleDeadline <= now {
		_, _ = s.db.ExecContext(ctx, "UPDATE Sessions SET active = 0 WHERE id = ?", info.ID)
		return nil, "", ErrNotFound
	}

	if _, err := s.db.ExecContext(ctx, "UPDATE Sessions SET last_activity = ? WHERE id = ?", now, info.ID); err != nil {
		return nil, "", fmt.Errorf("touch session %d: %w", info.ID, err)
	}

	info.LastActivity = now
	info.Active = true
	info.IsCurrent = true
	return &info, csrfToken, nil
}

func (s *Store) RotateSession(ctx context.Context, sessionID int64) (string, string, *model.SessionInfo, error) {
	rawToken, err := generateOpaqueToken()
	if err != nil {
		return "", "", nil, err
	}
	csrfToken, err := generateOpaqueToken()
	if err != nil {
		return "", "", nil, err
	}

	tokenHash := HashSessionToken(rawToken)
	now := time.Now().Unix()
	expiresAt := now + int64(SessionAbsoluteTTL.Seconds())

	res, err := s.db.ExecContext(ctx, `
		UPDATE Sessions
		SET token_hash = ?, csrf_token = ?, last_activity = ?, expires_at = ?
		WHERE id = ? AND active = 1`,
		tokenHash, csrfToken, now, expiresAt, sessionID,
	)
	if err != nil {
		return "", "", nil, fmt.Errorf("rotate session %d: %w", sessionID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", "", nil, ErrNotFound
	}

	var info model.SessionInfo
	var active int
	err = s.db.QueryRowContext(ctx, `
		SELECT id,
			COALESCE(user, ''),
			COALESCE(ip_address, ''),
			COALESCE(user_agent, ''),
			COALESCE(created_at, 0),
			COALESCE(last_activity, 0),
			COALESCE(expires_at, 0),
			COALESCE(active, 0)
		FROM Sessions WHERE id = ?`,
		sessionID,
	).Scan(
		&info.ID, &info.User, &info.IPAddress, &info.UserAgent,
		&info.CreatedAt, &info.LastActivity, &info.ExpiresAt, &active,
	)
	if err != nil {
		return "", "", nil, fmt.Errorf("reload rotated session %d: %w", sessionID, err)
	}
	info.Active = active == 1
	info.IsCurrent = true
	return rawToken, csrfToken, &info, nil
}

func (s *Store) ListSessions(ctx context.Context, currentID int64) ([]model.SessionInfo, error) {
	now := time.Now().Unix()
	idleCutoff := now - int64(SessionIdleTTL.Seconds())

	rows, err := s.db.QueryContext(ctx, `
		SELECT id,
			COALESCE(user, ''),
			COALESCE(ip_address, ''),
			COALESCE(user_agent, ''),
			COALESCE(created_at, 0),
			COALESCE(last_activity, 0),
			COALESCE(expires_at, 0),
			COALESCE(active, 0)
		FROM Sessions
		WHERE active = 1 AND (expires_at = 0 OR expires_at > ?) AND last_activity > ?
		ORDER BY last_activity DESC, id DESC`,
		now, idleCutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()

	sessions := make([]model.SessionInfo, 0)
	for rows.Next() {
		var si model.SessionInfo
		var active int
		if err := rows.Scan(
			&si.ID, &si.User, &si.IPAddress, &si.UserAgent,
			&si.CreatedAt, &si.LastActivity, &si.ExpiresAt, &active,
		); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		si.Active = active == 1
		si.IsCurrent = si.ID == currentID
		sessions = append(sessions, si)
	}
	return sessions, rows.Err()
}

func (s *Store) TerminateSession(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, "UPDATE Sessions SET active = 0 WHERE id = ?", id)
	if err != nil {
		return fmt.Errorf("terminate session %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) TerminateOtherSessions(ctx context.Context, user string, keepID int64) error {
	_, err := s.db.ExecContext(ctx, "UPDATE Sessions SET active = 0 WHERE user = ? AND id != ?", user, keepID)
	if err != nil {
		return fmt.Errorf("terminate other sessions for %s: %w", user, err)
	}
	return nil
}

func (s *Store) TerminateAllSessions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "UPDATE Sessions SET active = 0")
	if err != nil {
		return fmt.Errorf("terminate all sessions: %w", err)
	}
	return nil
}
