package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"imap-sync/internal/model"
)

var (
	ErrNotFound             = errors.New("not found")
	ErrLastDomain           = errors.New("cannot delete the last remaining domain")
	ErrDomainHasActiveTasks = errors.New("domain has pending or in-progress tasks")
	ErrTaskInProgress       = errors.New("cannot modify or delete task while in progress")
	ErrInvalidInput         = errors.New("invalid input")
)

const domainSelectCols = `
	id,
	COALESCE(name, ''),
	COALESCE(display_name, ''),
	COALESCE(source_provider, 'Custom'),
	COALESCE(source_server, ''),
	COALESCE(source_port, 993),
	COALESCE(source_tls_mode, 'tls'),
	COALESCE(source_skip_tls_verify, 0),
	COALESCE(source_domain_suffix, ''),
	COALESCE(dest_provider, 'Custom'),
	COALESCE(dest_server, ''),
	COALESCE(dest_port, 993),
	COALESCE(dest_tls_mode, 'tls'),
	COALESCE(dest_skip_tls_verify, 0),
	COALESCE(dest_domain_suffix, ''),
	COALESCE(dest_dav_url, ''),
	COALESCE(is_active, 0),
	COALESCE(created_at, 0),
	COALESCE(updated_at, 0)`

type domainScanner interface {
	Scan(dest ...any) error
}

func scanDomain(sc domainScanner) (*model.Domain, error) {
	var d model.Domain
	var srcMode, dstMode string
	var srcSkip, dstSkip, active int
	err := sc.Scan(
		&d.ID,
		&d.Name,
		&d.DisplayName,
		&d.SourceProvider,
		&d.SourceServer,
		&d.SourcePort,
		&srcMode,
		&srcSkip,
		&d.SourceDomainSuffix,
		&d.DestProvider,
		&d.DestServer,
		&d.DestPort,
		&dstMode,
		&dstSkip,
		&d.DestDomainSuffix,
		&d.DestDAVURL,
		&active,
		&d.CreatedAt,
		&d.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	d.SourceTLSMode = model.TLSMode(srcMode)
	if !d.SourceTLSMode.Valid() {
		d.SourceTLSMode = model.TLSModeTLS
	}
	d.DestTLSMode = model.TLSMode(dstMode)
	if !d.DestTLSMode.Valid() {
		d.DestTLSMode = model.TLSModeTLS
	}
	d.SourceSkipTLSVerify = srcSkip == 1
	d.DestSkipTLSVerify = dstSkip == 1
	d.IsActive = active == 1
	return &d, nil
}

func ValidateDAVURL(raw string) (string, error) {
	for _, r := range raw {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%w: DAV URL contains control characters", ErrInvalidInput)
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return "", fmt.Errorf("%w: DAV URL must not contain whitespace", ErrInvalidInput)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: invalid DAV URL", ErrInvalidInput)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("%w: DAV URL must use https://", ErrInvalidInput)
	}
	u.Scheme = "https"
	if u.User != nil {
		return "", fmt.Errorf("%w: DAV URL must not include embedded credentials", ErrInvalidInput)
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("%w: DAV URL must include a valid host", ErrInvalidInput)
	}
	if host, portStr, splitErr := net.SplitHostPort(u.Host); splitErr == nil {
		if host == "" {
			return "", fmt.Errorf("%w: DAV URL must include a valid host", ErrInvalidInput)
		}
		p, convErr := strconv.Atoi(portStr)
		if convErr != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("%w: DAV URL port must be between 1 and 65535", ErrInvalidInput)
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return "", fmt.Errorf("%w: DAV URL port must be between 1 and 65535", ErrInvalidInput)
	}
	if u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%w: DAV URL must not contain query or fragment", ErrInvalidInput)
	}
	return u.String(), nil
}

func normalizeServerHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(s); err == nil {
		s = strings.TrimSpace(h)
	} else if strings.Count(s, ":") == 1 {
		parts := strings.SplitN(s, ":", 2)
		if n, convErr := strconv.Atoi(strings.TrimSpace(parts[1])); convErr == nil && n > 0 && n <= 65535 {
			s = strings.TrimSpace(parts[0])
		}
	}
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	return strings.ToLower(strings.TrimSpace(s))
}

func ShouldInheritDomainDAVURL(overrideDestServer string, dom *model.Domain) bool {
	if dom == nil || strings.TrimSpace(dom.DestDAVURL) == "" {
		return false
	}
	if strings.TrimSpace(overrideDestServer) == "" {
		return true
	}
	overrideHost := normalizeServerHost(overrideDestServer)
	domHost := normalizeServerHost(dom.DestServer)
	return overrideHost != "" && domHost != "" && overrideHost == domHost
}

func normalizeDomainInput(d *model.Domain) error {
	if d == nil {
		return fmt.Errorf("%w: nil domain", ErrInvalidInput)
	}
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" {
		return fmt.Errorf("%w: domain name is required", ErrInvalidInput)
	}
	d.DisplayName = strings.TrimSpace(d.DisplayName)
	if d.DisplayName == "" {
		d.DisplayName = d.Name
	}
	d.SourceProvider = strings.TrimSpace(d.SourceProvider)
	if d.SourceProvider == "" {
		d.SourceProvider = "Custom"
	}
	d.DestProvider = strings.TrimSpace(d.DestProvider)
	if d.DestProvider == "" {
		d.DestProvider = "Custom"
	}

	srcTLSMode := d.SourceTLSMode
	if !srcTLSMode.Valid() {
		srcTLSMode = model.TLSModeTLS
	}
	d.SourceServer, d.SourcePort, d.SourceTLSMode = normalizeServerAndTLS(d.SourceServer, d.SourcePort, srcTLSMode, true)
	d.SourceDomainSuffix = strings.TrimSpace(d.SourceDomainSuffix)

	dstTLSMode := d.DestTLSMode
	if !dstTLSMode.Valid() {
		dstTLSMode = model.TLSModeTLS
	}
	d.DestServer, d.DestPort, d.DestTLSMode = normalizeServerAndTLS(d.DestServer, d.DestPort, dstTLSMode, true)
	d.DestDomainSuffix = strings.TrimSpace(d.DestDomainSuffix)
	davURL, err := ValidateDAVURL(d.DestDAVURL)
	if err != nil {
		return err
	}
	d.DestDAVURL = davURL
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Store) ListDomains(ctx context.Context) ([]model.Domain, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+domainSelectCols+" FROM Domains ORDER BY is_active DESC, id ASC")
	if err != nil {
		return nil, fmt.Errorf("list domains: %w", err)
	}
	defer rows.Close()

	var domains []model.Domain
	for rows.Next() {
		d, err := scanDomain(rows)
		if err != nil {
			return nil, fmt.Errorf("scan domain: %w", err)
		}
		domains = append(domains, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if domains == nil {
		domains = []model.Domain{}
	}
	return domains, nil
}

func (s *Store) GetDomain(ctx context.Context, id int64) (*model.Domain, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+domainSelectCols+" FROM Domains WHERE id = ?", id)
	d, err := scanDomain(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get domain %d: %w", id, err)
	}
	return d, nil
}

func (s *Store) GetActiveDomain(ctx context.Context) (*model.Domain, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+domainSelectCols+" FROM Domains WHERE is_active = 1 ORDER BY id ASC LIMIT 1")
	d, err := scanDomain(row)
	if errors.Is(err, sql.ErrNoRows) {
		row = s.db.QueryRowContext(ctx, "SELECT "+domainSelectCols+" FROM Domains ORDER BY id ASC LIMIT 1")
		d, err = scanDomain(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
	}
	if err != nil {
		return nil, fmt.Errorf("get active domain: %w", err)
	}
	return d, nil
}

func (s *Store) CreateDomain(ctx context.Context, d *model.Domain) (*model.Domain, error) {
	if err := normalizeDomainInput(d); err != nil {
		return nil, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin create domain tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM Domains").Scan(&count); err != nil {
		return nil, fmt.Errorf("count domains: %w", err)
	}
	if count == 0 {
		d.IsActive = true
	}
	if d.IsActive {
		if _, err := tx.ExecContext(ctx, "UPDATE Domains SET is_active = 0"); err != nil {
			return nil, fmt.Errorf("deactivate domains: %w", err)
		}
	}

	now := time.Now().Unix()
	d.CreatedAt = now
	d.UpdatedAt = now

	res, err := tx.ExecContext(ctx, `
		INSERT INTO Domains(
			name, display_name,
			source_provider, source_server, source_port, source_tls_mode, source_skip_tls_verify, source_domain_suffix,
			dest_provider, dest_server, dest_port, dest_tls_mode, dest_skip_tls_verify, dest_domain_suffix, dest_dav_url,
			is_active, created_at, updated_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.Name, d.DisplayName,
		d.SourceProvider, d.SourceServer, d.SourcePort, string(d.SourceTLSMode), boolToInt(d.SourceSkipTLSVerify), d.SourceDomainSuffix,
		d.DestProvider, d.DestServer, d.DestPort, string(d.DestTLSMode), boolToInt(d.DestSkipTLSVerify), d.DestDomainSuffix, d.DestDAVURL,
		boolToInt(d.IsActive), d.CreatedAt, d.UpdatedAt,
	)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return nil, fmt.Errorf("%w: domain %q already exists", ErrInvalidInput, d.Name)
		}
		return nil, fmt.Errorf("insert domain: %w", err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("domain last insert id: %w", err)
	}
	d.ID = id

	if d.IsActive {
		if err := syncSettingsFromDomainTx(ctx, tx, d); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit create domain: %w", err)
	}
	return s.GetDomain(ctx, id)
}

func (s *Store) UpdateDomain(ctx context.Context, d *model.Domain) (*model.Domain, error) {
	if err := normalizeDomainInput(d); err != nil {
		return nil, err
	}
	if d.ID <= 0 {
		return nil, fmt.Errorf("%w: valid domain id is required", ErrInvalidInput)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin update domain tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var currentActive int
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(is_active, 0) FROM Domains WHERE id = ?", d.ID).Scan(&currentActive); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("check domain %d: %w", d.ID, err)
	}

	activeVal := currentActive == 1
	if d.IsActive {
		if _, err := tx.ExecContext(ctx, "UPDATE Domains SET is_active = 0 WHERE id != ?", d.ID); err != nil {
			return nil, fmt.Errorf("deactivate other domains: %w", err)
		}
		activeVal = true
	}

	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, `
		UPDATE Domains SET
			name = ?, display_name = ?,
			source_provider = ?, source_server = ?, source_port = ?, source_tls_mode = ?, source_skip_tls_verify = ?, source_domain_suffix = ?,
			dest_provider = ?, dest_server = ?, dest_port = ?, dest_tls_mode = ?, dest_skip_tls_verify = ?, dest_domain_suffix = ?, dest_dav_url = ?,
			is_active = ?, updated_at = ?
		WHERE id = ?`,
		d.Name, d.DisplayName,
		d.SourceProvider, d.SourceServer, d.SourcePort, string(d.SourceTLSMode), boolToInt(d.SourceSkipTLSVerify), d.SourceDomainSuffix,
		d.DestProvider, d.DestServer, d.DestPort, string(d.DestTLSMode), boolToInt(d.DestSkipTLSVerify), d.DestDomainSuffix, d.DestDAVURL,
		boolToInt(activeVal), now, d.ID,
	); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return nil, fmt.Errorf("%w: domain %q already exists", ErrInvalidInput, d.Name)
		}
		return nil, fmt.Errorf("update domain %d: %w", d.ID, err)
	}

	if activeVal {
		d.IsActive = true
		if err := syncSettingsFromDomainTx(ctx, tx, d); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit update domain: %w", err)
	}
	return s.GetDomain(ctx, d.ID)
}

func (s *Store) ActivateDomain(ctx context.Context, id int64) (*model.Domain, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin activate domain tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, "SELECT "+domainSelectCols+" FROM Domains WHERE id = ?", id)
	d, err := scanDomain(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load domain %d: %w", id, err)
	}

	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, "UPDATE Domains SET is_active = 0"); err != nil {
		return nil, fmt.Errorf("deactivate domains: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE Domains SET is_active = 1, updated_at = ? WHERE id = ?", now, id); err != nil {
		return nil, fmt.Errorf("activate domain %d: %w", id, err)
	}

	d.IsActive = true
	d.UpdatedAt = now
	if err := syncSettingsFromDomainTx(ctx, tx, d); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit activate domain: %w", err)
	}
	return d, nil
}

func (s *Store) DeleteDomain(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete domain tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var wasActive int
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(is_active, 0) FROM Domains WHERE id = ?", id).Scan(&wasActive); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("check domain %d: %w", id, err)
	}

	var total int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM Domains").Scan(&total); err != nil {
		return fmt.Errorf("count domains: %w", err)
	}
	if total <= 1 {
		return ErrLastDomain
	}

	var activeTasks int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM Tasks WHERE domain_id = ? AND status IN (?, ?)",
		id, string(model.TaskStatusPending), string(model.TaskStatusInProgress),
	).Scan(&activeTasks); err != nil {
		return fmt.Errorf("count active tasks for domain %d: %w", id, err)
	}
	if activeTasks > 0 {
		return ErrDomainHasActiveTasks
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM Domains WHERE id = ?", id); err != nil {
		return fmt.Errorf("delete domain %d: %w", id, err)
	}

	if wasActive == 1 {
		var nextID int64
		if err := tx.QueryRowContext(ctx, "SELECT id FROM Domains ORDER BY id ASC LIMIT 1").Scan(&nextID); err != nil {
			return fmt.Errorf("find replacement active domain: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE Domains SET is_active = 1, updated_at = ? WHERE id = ?", time.Now().Unix(), nextID); err != nil {
			return fmt.Errorf("activate replacement domain %d: %w", nextID, err)
		}
		row := tx.QueryRowContext(ctx, "SELECT "+domainSelectCols+" FROM Domains WHERE id = ?", nextID)
		if nextDomain, err := scanDomain(row); err == nil {
			if err := syncSettingsFromDomainTx(ctx, tx, nextDomain); err != nil {
				return err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete domain: %w", err)
	}
	return nil
}

func syncSettingsFromDomainTx(ctx context.Context, tx *sql.Tx, d *model.Domain) error {
	if d == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE Settings SET source_server = ?, source_account_prefix = ?, source_use_tls = ?, destination_server = ?, destination_account_prefix = ?, destination_use_tls = ? WHERE id = 1`,
		d.SourceServer,
		d.SourceDomainSuffix,
		boolToInt(d.SourceTLSMode == model.TLSModeTLS),
		d.DestServer,
		d.DestDomainSuffix,
		boolToInt(d.DestTLSMode == model.TLSModeTLS),
	)
	return err
}
