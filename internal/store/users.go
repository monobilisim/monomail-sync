package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

var dummyBcryptHash = mustDummyBcryptHash()

func mustDummyBcryptHash() []byte {
	h, err := bcrypt.GenerateFromPassword([]byte("dummy-constant-time-password"), bcryptCost)
	if err != nil {
		return []byte("$2a$12$000000000000000000000u0000000000000000000000000000000")
	}
	return h
}

func (s *Store) AuthenticateUser(ctx context.Context, username, password string) (bool, error) {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		_ = bcrypt.CompareHashAndPassword(dummyBcryptHash, []byte(password))
		return false, nil
	}

	var hash string
	err := s.db.QueryRowContext(ctx,
		"SELECT COALESCE(password, '') FROM Users WHERE username = ? LIMIT 1",
		username,
	).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) || hash == "" {
		_ = bcrypt.CompareHashAndPassword(dummyBcryptHash, []byte(password))
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lookup user: %w", err)
	}

	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)); err != nil {
		return false, nil
	}
	return true, nil
}

func (s *Store) UpdateUserPassword(ctx context.Context, username, newPassword string) error {
	username = strings.TrimSpace(username)
	if username == "" {
		return fmt.Errorf("%w: username is required", ErrInvalidInput)
	}
	if utf8.RuneCountInString(newPassword) < 8 || len([]byte(newPassword)) > 72 {
		return fmt.Errorf("%w: password must be at least 8 characters and at most 72 bytes", ErrInvalidInput)
	}

	hashed, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcryptCost)
	if err != nil {
		return fmt.Errorf("hash new password: %w", err)
	}

	// Intentionally leave config_pass_sha256 untouched so restarts do not clobber UI-changed passwords.
	res, err := s.db.ExecContext(ctx,
		"UPDATE Users SET password = ? WHERE username = ?",
		string(hashed), username,
	)
	if err != nil {
		return fmt.Errorf("update user password: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if username == "admin" {
		s.defaultAdminActive.Store(newPassword == "admin")
	}
	return nil
}

func (s *Store) IsDefaultAdminActive(_ context.Context, adminUsername string) bool {
	return strings.TrimSpace(adminUsername) == "admin" && s.defaultAdminActive.Load()
}
