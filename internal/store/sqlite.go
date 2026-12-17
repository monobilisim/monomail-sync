package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"imap-sync/config"
	"imap-sync/internal/crypto"
	"imap-sync/internal/i18n"
	"imap-sync/internal/model"
	"imap-sync/logger"

	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/crypto/bcrypt"
)

var log = logger.Log

const bcryptCost = 12

type Store struct {
	db                 *sql.DB
	defaultAdminActive atomic.Bool
}

func Open(dbPath string) (*Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("database path is required")
	}

	dsn := buildSQLiteDSN(dbPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}
	db.SetMaxOpenConns(1)

	if _, err := db.Exec("PRAGMA foreign_keys = ON;"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("enable foreign keys: %w", err)
	}
	if _, err := db.Exec("PRAGMA busy_timeout = 5000;"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("set busy_timeout: %w", err)
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func buildSQLiteDSN(dbPath string) string {
	sep := "?"
	if strings.Contains(dbPath, "?") {
		sep = "&"
	}
	return dbPath + sep + "_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=on"
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) DB() *sql.DB {
	return s.db
}

func (s *Store) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS Users (
			id INTEGER PRIMARY KEY,
			username VARCHAR(64) NULL,
			password VARCHAR(255) NULL,
			config_pass_sha256 TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE TABLE IF NOT EXISTS Domains (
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
			dest_dav_url TEXT NOT NULL DEFAULT '',
			is_active INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE TABLE IF NOT EXISTS BulkJobs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			domain_id INTEGER REFERENCES Domains(id) ON DELETE SET NULL,
			domain_name TEXT NOT NULL DEFAULT '',
			name TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'queued',
			total_items INTEGER NOT NULL DEFAULT 0,
			completed_items INTEGER NOT NULL DEFAULT 0,
			failed_items INTEGER NOT NULL DEFAULT 0,
			cancelled_items INTEGER NOT NULL DEFAULT 0,
			created_by TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL DEFAULT 0,
			started_at INTEGER NOT NULL DEFAULT 0,
			ended_at INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE TABLE IF NOT EXISTS Tasks (
			id INTEGER PRIMARY KEY,
			domain_id INTEGER REFERENCES Domains(id) ON DELETE SET NULL,
			domain_name TEXT NOT NULL DEFAULT '',
			bulk_job_id INTEGER REFERENCES BulkJobs(id) ON DELETE SET NULL,
			source_account VARCHAR(255) NULL,
			source_server VARCHAR(255) NULL,
			source_port INTEGER NOT NULL DEFAULT 0,
			source_tls_mode TEXT NOT NULL DEFAULT '',
			source_skip_tls_verify INTEGER NOT NULL DEFAULT 0,
			source_password VARCHAR(255) NULL,
			destination_account VARCHAR(255) NULL,
			destination_server VARCHAR(255) NULL,
			dest_port INTEGER NOT NULL DEFAULT 0,
			dest_tls_mode TEXT NOT NULL DEFAULT '',
			dest_skip_tls_verify INTEGER NOT NULL DEFAULT 0,
			destination_password VARCHAR(255) NULL,
			sync_mail INTEGER NOT NULL DEFAULT 1,
			sync_calendar INTEGER NOT NULL DEFAULT 0,
			sync_contacts INTEGER NOT NULL DEFAULT 0,
			dest_dav_url TEXT NOT NULL DEFAULT '',
			started_at INTEGER NULL,
			ended_at INTEGER NULL,
			status VARCHAR(64) NULL,
			phase TEXT NOT NULL DEFAULT 'queued',
			progress_percent INTEGER NOT NULL DEFAULT 0,
			current_folder TEXT NOT NULL DEFAULT '',
			folders_done INTEGER NOT NULL DEFAULT 0,
			folders_total INTEGER NOT NULL DEFAULT 0,
			msgs_done INTEGER NOT NULL DEFAULT 0,
			msgs_total INTEGER NOT NULL DEFAULT 0,
			speed TEXT NOT NULL DEFAULT '',
			bytes_copied TEXT NOT NULL DEFAULT '',
			eta_seconds INTEGER NOT NULL DEFAULT 0,
			logfile VARCHAR(255) NULL,
			messages_copied INTEGER DEFAULT 0,
			calendar_events_copied INTEGER NOT NULL DEFAULT 0,
			contacts_copied INTEGER NOT NULL DEFAULT 0,
			bytes_transferred BIGINT DEFAULT 0,
			error_category TEXT NOT NULL DEFAULT '',
			error_detail TEXT,
			error_hint TEXT NOT NULL DEFAULT '',
			steps_json TEXT NOT NULL DEFAULT '[]',
			created_at INTEGER NOT NULL DEFAULT 0
		);`,
		`CREATE TABLE IF NOT EXISTS Settings (
			id INTEGER PRIMARY KEY,
			source_server VARCHAR(255) NULL,
			source_account_prefix VARCHAR(255) NULL,
			source_use_tls INTEGER DEFAULT 0,
			destination_server VARCHAR(255) NULL,
			destination_account_prefix VARCHAR(255) NULL,
			destination_use_tls INTEGER DEFAULT 0
		);`,
		`CREATE TABLE IF NOT EXISTS AuditLog (
			id INTEGER PRIMARY KEY,
			user VARCHAR(64) NULL,
			action VARCHAR(64) NULL,
			details TEXT,
			ip_address VARCHAR(64) NULL,
			created_at INTEGER NULL
		);`,
		`CREATE TABLE IF NOT EXISTS Sessions (
			id INTEGER PRIMARY KEY,
			user VARCHAR(64) NULL,
			ip_address VARCHAR(64) NULL,
			user_agent VARCHAR(255) NULL,
			created_at INTEGER NULL,
			last_activity INTEGER NULL,
			active INTEGER DEFAULT 1,
			token_hash TEXT NOT NULL DEFAULT '',
			csrf_token TEXT NOT NULL DEFAULT '',
			expires_at INTEGER NOT NULL DEFAULT 0
		);`,
	}

	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("create table: %w", err)
		}
	}

	if err := s.ensureColumns("Users", []columnDef{
		{name: "config_pass_sha256", ddl: "TEXT NOT NULL DEFAULT ''"},
	}); err != nil {
		return err
	}

	if err := s.ensureColumns("Domains", []columnDef{
		{name: "dest_dav_url", ddl: "TEXT NOT NULL DEFAULT ''"},
	}); err != nil {
		return err
	}

	if err := s.ensureColumns("Tasks", []columnDef{
		{name: "domain_id", ddl: "INTEGER REFERENCES Domains(id) ON DELETE SET NULL"},
		{name: "domain_name", ddl: "TEXT NOT NULL DEFAULT ''"},
		{name: "bulk_job_id", ddl: "INTEGER REFERENCES BulkJobs(id) ON DELETE SET NULL"},
		{name: "source_port", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "source_tls_mode", ddl: "TEXT NOT NULL DEFAULT ''"},
		{name: "source_skip_tls_verify", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "dest_port", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "dest_tls_mode", ddl: "TEXT NOT NULL DEFAULT ''"},
		{name: "dest_skip_tls_verify", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "sync_mail", ddl: "INTEGER NOT NULL DEFAULT 1"},
		{name: "sync_calendar", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "sync_contacts", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "dest_dav_url", ddl: "TEXT NOT NULL DEFAULT ''"},
		{name: "calendar_events_copied", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "contacts_copied", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "phase", ddl: "TEXT NOT NULL DEFAULT 'queued'"},
		{name: "progress_percent", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "current_folder", ddl: "TEXT NOT NULL DEFAULT ''"},
		{name: "folders_done", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "folders_total", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "msgs_done", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "msgs_total", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "speed", ddl: "TEXT NOT NULL DEFAULT ''"},
		{name: "bytes_copied", ddl: "TEXT NOT NULL DEFAULT ''"},
		{name: "eta_seconds", ddl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "error_category", ddl: "TEXT NOT NULL DEFAULT ''"},
		{name: "error_hint", ddl: "TEXT NOT NULL DEFAULT ''"},
		{name: "steps_json", ddl: "TEXT NOT NULL DEFAULT '[]'"},
		{name: "created_at", ddl: "INTEGER NOT NULL DEFAULT 0"},
	}); err != nil {
		return err
	}

	if err := s.ensureColumns("Sessions", []columnDef{
		{name: "token_hash", ddl: "TEXT NOT NULL DEFAULT ''"},
		{name: "csrf_token", ddl: "TEXT NOT NULL DEFAULT ''"},
		{name: "expires_at", ddl: "INTEGER NOT NULL DEFAULT 0"},
	}); err != nil {
		return err
	}

	indexes := []string{
		`CREATE INDEX IF NOT EXISTS idx_tasks_domain_id ON Tasks(domain_id);`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_bulk_job_id ON Tasks(bulk_job_id);`,
		`CREATE INDEX IF NOT EXISTS idx_tasks_status ON Tasks(status);`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_token_hash ON Sessions(token_hash);`,
	}
	for _, idx := range indexes {
		if _, err := s.db.Exec(idx); err != nil {
			return fmt.Errorf("create index: %w", err)
		}
	}

	if err := s.seedAdminUser(); err != nil {
		return err
	}
	if err := s.seedSettingsAndDomain(); err != nil {
		return err
	}
	if err := s.recoverOnStartup(); err != nil {
		return err
	}

	return nil
}

type columnDef struct {
	name string
	ddl  string
}

func (s *Store) ensureColumns(table string, cols []columnDef) error {
	existing, err := s.tableColumns(table)
	if err != nil {
		return err
	}
	for _, col := range cols {
		if existing[strings.ToLower(col.name)] {
			continue
		}
		query := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s;", table, col.name, col.ddl)
		if _, err := s.db.Exec(query); err != nil {
			return fmt.Errorf("add column %s.%s: %w", table, col.name, err)
		}
	}
	return nil
}

func (s *Store) tableColumns(table string) (map[string]bool, error) {
	rows, err := s.db.Query(fmt.Sprintf("PRAGMA table_info(%s);", table))
	if err != nil {
		return nil, fmt.Errorf("pragma table_info(%s): %w", table, err)
	}
	defer rows.Close()

	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("scan pragma table_info(%s): %w", table, err)
		}
		cols[strings.ToLower(name)] = true
	}
	return cols, rows.Err()
}

func sha256Hex(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

func (s *Store) seedAdminUser() error {
	adminName := strings.TrimSpace(config.Conf.DatabaseInfo.AdminName)
	if adminName == "" {
		adminName = "admin"
	}
	adminPass := config.Conf.DatabaseInfo.AdminPass
	if adminPass == "" {
		adminPass = "admin"
	}
	cfgHash := sha256Hex(adminPass)

	var dbPass, dbCfgHash sql.NullString
	err := s.db.QueryRow(
		"SELECT COALESCE(password, ''), COALESCE(config_pass_sha256, '') FROM Users WHERE username = ? LIMIT 1",
		adminName,
	).Scan(&dbPass, &dbCfgHash)

	if errors.Is(err, sql.ErrNoRows) {
		hashed, hashErr := bcrypt.GenerateFromPassword([]byte(adminPass), bcryptCost)
		if hashErr != nil {
			return fmt.Errorf("hash admin password: %w", hashErr)
		}
		if _, err := s.db.Exec(
			"INSERT INTO Users(username, password, config_pass_sha256) VALUES(?, ?, ?)",
			adminName, string(hashed), cfgHash,
		); err != nil {
			return fmt.Errorf("insert admin user: %w", err)
		}
		s.warnIfDefaultAdmin(adminName, string(hashed))
		return nil
	}
	if err != nil {
		return fmt.Errorf("query admin user: %w", err)
	}

	currentHash := dbPass.String
	storedCfgHash := dbCfgHash.String

	if storedCfgHash != "" {
		if cfgHash != storedCfgHash {
			hashed, hashErr := bcrypt.GenerateFromPassword([]byte(adminPass), bcryptCost)
			if hashErr != nil {
				return fmt.Errorf("hash updated config admin password: %w", hashErr)
			}
			if _, err := s.db.Exec(
				"UPDATE Users SET password = ?, config_pass_sha256 = ? WHERE username = ?",
				string(hashed), cfgHash, adminName,
			); err != nil {
				return fmt.Errorf("update admin password from config: %w", err)
			}
			currentHash = string(hashed)
		}
	} else if currentHash != "" {
		if bcrypt.CompareHashAndPassword([]byte(currentHash), []byte(adminPass)) == nil {
			if _, err := s.db.Exec(
				"UPDATE Users SET config_pass_sha256 = ? WHERE username = ?",
				cfgHash, adminName,
			); err != nil {
				return fmt.Errorf("backfill config_pass_sha256: %w", err)
			}
		}
	}

	s.warnIfDefaultAdmin(adminName, currentHash)
	return nil
}

func (s *Store) warnIfDefaultAdmin(username, passwordHash string) {
	isDefault := username == "admin" && passwordHash != "" && bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte("admin")) == nil
	s.defaultAdminActive.Store(isDefault)
	if isDefault {
		log.Warn("SECURITY WARNING: Default admin/admin credentials are active. Change the administrator password immediately.")
	}
}

func (s *Store) seedSettingsAndDomain() error {
	var settingsCount int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM Settings").Scan(&settingsCount); err != nil {
		return fmt.Errorf("count settings: %w", err)
	}

	cfgSrc := config.Conf.SourceAndDestination
	if settingsCount == 0 {
		if _, err := s.db.Exec(
			"INSERT INTO Settings(id, source_server, source_account_prefix, source_use_tls, destination_server, destination_account_prefix, destination_use_tls) VALUES(1, ?, ?, 1, ?, ?, 1)",
			cfgSrc.SourceServer, cfgSrc.SourceMail, cfgSrc.DestinationServer, cfgSrc.DestinationMail,
		); err != nil {
			return fmt.Errorf("seed settings: %w", err)
		}
	}

	var domainCount int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM Domains").Scan(&domainCount); err != nil {
		return fmt.Errorf("count domains: %w", err)
	}
	if domainCount > 0 {
		var activeCount int
		if err := s.db.QueryRow("SELECT COUNT(*) FROM Domains WHERE is_active = 1").Scan(&activeCount); err != nil {
			return fmt.Errorf("count active domains: %w", err)
		}
		if activeCount == 0 {
			_, _ = s.db.Exec("UPDATE Domains SET is_active = 1 WHERE id = (SELECT id FROM Domains ORDER BY id ASC LIMIT 1)")
		}
		return nil
	}

	var srcSrv, srcPrefix, dstSrv, dstPrefix string
	var srcUseTLS, dstUseTLS int
	err := s.db.QueryRow(
		"SELECT COALESCE(source_server, ''), COALESCE(source_account_prefix, ''), COALESCE(source_use_tls, 0), COALESCE(destination_server, ''), COALESCE(destination_account_prefix, ''), COALESCE(destination_use_tls, 0) FROM Settings ORDER BY id ASC LIMIT 1",
	).Scan(&srcSrv, &srcPrefix, &srcUseTLS, &dstSrv, &dstPrefix, &dstUseTLS)
	if err != nil {
		srcSrv = cfgSrc.SourceServer
		srcPrefix = cfgSrc.SourceMail
		srcUseTLS = 1
		dstSrv = cfgSrc.DestinationServer
		dstPrefix = cfgSrc.DestinationMail
		dstUseTLS = 1
	}

	srcHost, srcPort, srcMode := normalizeServerAndTLS(srcSrv, 0, "", srcUseTLS == 1)
	dstHost, dstPort, dstMode := normalizeServerAndTLS(dstSrv, 0, "", dstUseTLS == 1)

	domainName := deriveDomainName(srcPrefix, dstPrefix, srcHost)
	now := time.Now().Unix()

	if _, err := s.db.Exec(`
		INSERT INTO Domains(
			name, display_name,
			source_provider, source_server, source_port, source_tls_mode, source_skip_tls_verify, source_domain_suffix,
			dest_provider, dest_server, dest_port, dest_tls_mode, dest_skip_tls_verify, dest_domain_suffix,
			is_active, created_at, updated_at
		) VALUES(?, ?, 'Custom', ?, ?, ?, 0, ?, 'Custom', ?, ?, ?, 0, ?, 1, ?, ?)`,
		domainName, domainName,
		srcHost, srcPort, string(srcMode), srcPrefix,
		dstHost, dstPort, string(dstMode), dstPrefix,
		now, now,
	); err != nil {
		return fmt.Errorf("seed default domain: %w", err)
	}

	return nil
}

func deriveDomainName(srcSuffix, dstSuffix, srcHost string) string {
	for _, candidate := range []string{srcSuffix, dstSuffix} {
		c := strings.TrimSpace(candidate)
		c = strings.TrimPrefix(c, "@")
		if c != "" {
			return c
		}
	}
	if h := strings.TrimSpace(srcHost); h != "" {
		return h
	}
	return "default"
}

func normalizeServerAndTLS(rawServer string, port int, tlsMode model.TLSMode, legacyUseTLS bool) (string, int, model.TLSMode) {
	host := strings.TrimSpace(rawServer)
	parsedPort := 0

	if host != "" {
		if h, p, err := net.SplitHostPort(host); err == nil {
			if n, convErr := strconv.Atoi(p); convErr == nil && n > 0 && n <= 65535 {
				host = strings.TrimSpace(h)
				parsedPort = n
			}
		} else if strings.Count(host, ":") == 1 {
			parts := strings.SplitN(host, ":", 2)
			if n, convErr := strconv.Atoi(parts[1]); convErr == nil && n > 0 && n <= 65535 {
				host = strings.TrimSpace(parts[0])
				parsedPort = n
			}
		}
	}

	if port <= 0 {
		port = parsedPort
	}

	mode := tlsMode
	if !mode.Valid() {
		switch {
		case port == 993:
			mode = model.TLSModeTLS
		case port == 1143:
			mode = model.TLSModeNone
		case port == 143:
			mode = model.TLSModeStartTLS
		case legacyUseTLS:
			mode = model.TLSModeTLS
		default:
			mode = model.TLSModeStartTLS
		}
	}

	if port <= 0 {
		port = model.DefaultPortForTLSMode(mode)
	}

	return host, port, mode
}

func (s *Store) recoverOnStartup() error {
	now := time.Now().Unix()
	interruptedHint := i18n.T(config.Conf.Language, "errors.server_restart_interrupted")
	inProgRows, err := s.db.Query(
		`SELECT id, COALESCE(steps_json, '[]') FROM Tasks WHERE status = ?`,
		string(model.TaskStatusInProgress),
	)
	if err != nil {
		return fmt.Errorf("query in-progress tasks: %w", err)
	}
	type interruptedTask struct {
		id    int64
		steps string
	}
	var interrupted []interruptedTask
	for inProgRows.Next() {
		var item interruptedTask
		if err := inProgRows.Scan(&item.id, &item.steps); err != nil {
			_ = inProgRows.Close()
			return fmt.Errorf("scan in-progress task: %w", err)
		}
		interrupted = append(interrupted, item)
	}
	_ = inProgRows.Close()

	for _, item := range interrupted {
		stepsJSON := finalizeCancelledStepsJSON(item.steps, interruptedHint, now)
		if _, err := s.db.Exec(
			`UPDATE Tasks SET status = ?, phase = ?, error_hint = ?, steps_json = ?, ended_at = CASE WHEN COALESCE(ended_at, 0) = 0 THEN ? ELSE ended_at END WHERE id = ?`,
			string(model.TaskStatusCancelled),
			string(model.TaskPhaseCancelled),
			interruptedHint,
			stepsJSON,
			now,
			item.id,
		); err != nil {
			return fmt.Errorf("recover in-progress task %d: %w", item.id, err)
		}
	}

	activeDomain, _ := s.GetActiveDomain(context.Background())

	type legacyRow struct {
		id       int64
		srcSrv   string
		srcPort  int
		srcMode  string
		srcPass  string
		dstSrv   string
		dstPort  int
		dstMode  string
		dstPass  string
		created  int64
		started  int64
	}

	rows, err := s.db.Query(`
		SELECT id,
			COALESCE(source_server, ''), COALESCE(source_port, 0), COALESCE(source_tls_mode, ''), COALESCE(source_password, ''),
			COALESCE(destination_server, ''), COALESCE(dest_port, 0), COALESCE(dest_tls_mode, ''), COALESCE(destination_password, ''),
			COALESCE(created_at, 0), COALESCE(started_at, 0)
		FROM Tasks`)
	if err != nil {
		return fmt.Errorf("query tasks for startup recovery: %w", err)
	}

	var list []legacyRow
	for rows.Next() {
		var r legacyRow
		if scanErr := rows.Scan(
			&r.id,
			&r.srcSrv, &r.srcPort, &r.srcMode, &r.srcPass,
			&r.dstSrv, &r.dstPort, &r.dstMode, &r.dstPass,
			&r.created, &r.started,
		); scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("scan task recovery row: %w", scanErr)
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	encReady := crypto.IsEncryptionConfigured()
	if !encReady && len(list) > 0 {
		for _, r := range list {
			if (r.srcPass != "" && !crypto.IsEncrypted(r.srcPass)) || (r.dstPass != "" && !crypto.IsEncrypted(r.dstPass)) {
				log.Warn("MONOMAIL_SYNC_ENCRYPTION_KEY is not configured; legacy plaintext task passwords cannot be encrypted")
				break
			}
		}
	}

	for _, r := range list {
		// Encrypt each password column independently so already-encrypted columns are never corrupted.
		if encReady {
			if r.srcPass != "" && !crypto.IsEncrypted(r.srcPass) {
				encSrc, err := crypto.EncryptString(r.srcPass)
				if err != nil {
					return fmt.Errorf("encrypt legacy source password for task %d: %w", r.id, err)
				}
				if _, err := s.db.Exec("UPDATE Tasks SET source_password = ? WHERE id = ?", encSrc, r.id); err != nil {
					return fmt.Errorf("update encrypted source password for task %d: %w", r.id, err)
				}
			}
			if r.dstPass != "" && !crypto.IsEncrypted(r.dstPass) {
				encDst, err := crypto.EncryptString(r.dstPass)
				if err != nil {
					return fmt.Errorf("encrypt legacy destination password for task %d: %w", r.id, err)
				}
				if _, err := s.db.Exec("UPDATE Tasks SET destination_password = ? WHERE id = ?", encDst, r.id); err != nil {
					return fmt.Errorf("update encrypted destination password for task %d: %w", r.id, err)
				}
			}
		}

		// Backfill missing port/TLSMode from host:port or active domain.
		if r.srcPort == 0 || r.srcMode == "" || r.dstPort == 0 || r.dstMode == "" || r.created == 0 {
			srcHost, srcPort, srcMode := resolveTaskSideDefaults(r.srcSrv, r.srcPort, model.TLSMode(r.srcMode), activeDomain, true)
			dstHost, dstPort, dstMode := resolveTaskSideDefaults(r.dstSrv, r.dstPort, model.TLSMode(r.dstMode), activeDomain, false)
			created := r.created
			if created == 0 {
				if r.started > 0 {
					created = r.started
				} else {
					created = now
				}
			}
			if _, err := s.db.Exec(
				`UPDATE Tasks SET source_server = ?, source_port = ?, source_tls_mode = ?, destination_server = ?, dest_port = ?, dest_tls_mode = ?, created_at = ? WHERE id = ?`,
				srcHost, srcPort, string(srcMode), dstHost, dstPort, string(dstMode), created, r.id,
			); err != nil {
				return fmt.Errorf("backfill task %d metadata: %w", r.id, err)
			}
		}
	}

	return nil
}

func resolveTaskSideDefaults(rawServer string, port int, tlsMode model.TLSMode, domain *model.Domain, isSource bool) (string, int, model.TLSMode) {
	host := strings.TrimSpace(rawServer)
	parsedPort := 0
	if h, p, err := net.SplitHostPort(host); err == nil {
		if n, convErr := strconv.Atoi(p); convErr == nil && n > 0 && n <= 65535 {
			host = strings.TrimSpace(h)
			parsedPort = n
		}
	} else if strings.Count(host, ":") == 1 {
		parts := strings.SplitN(host, ":", 2)
		if n, convErr := strconv.Atoi(parts[1]); convErr == nil && n > 0 && n <= 65535 {
			host = strings.TrimSpace(parts[0])
			parsedPort = n
		}
	}

	if port <= 0 {
		port = parsedPort
	}

	mode := tlsMode
	if !mode.Valid() {
		switch port {
		case 993:
			mode = model.TLSModeTLS
		case 143:
			mode = model.TLSModeStartTLS
		case 1143:
			mode = model.TLSModeNone
		default:
			if domain != nil {
				if isSource && domain.SourceTLSMode.Valid() {
					mode = domain.SourceTLSMode
				} else if !isSource && domain.DestTLSMode.Valid() {
					mode = domain.DestTLSMode
				}
			}
			if !mode.Valid() {
				mode = model.TLSModeTLS
			}
		}
	}

	if port <= 0 {
		if domain != nil {
			if isSource && domain.SourcePort > 0 {
				port = domain.SourcePort
			} else if !isSource && domain.DestPort > 0 {
				port = domain.DestPort
			}
		}
		if port <= 0 {
			port = model.DefaultPortForTLSMode(mode)
		}
	}

	return host, port, mode
}

func (s *Store) GetSettingsCompat(ctx context.Context) (*model.SettingsCompat, error) {
	d, err := s.GetActiveDomain(ctx)
	if err == nil && d != nil {
		return &model.SettingsCompat{
			SourceServer:             d.SourceServer,
			SourceAccountPrefix:      d.SourceDomainSuffix,
			SourceUseTLS:             d.SourceTLSMode == model.TLSModeTLS,
			DestinationServer:        d.DestServer,
			DestinationAccountPrefix: d.DestDomainSuffix,
			DestinationUseTLS:        d.DestTLSMode == model.TLSModeTLS,
		}, nil
	}

	var out model.SettingsCompat
	var srcTLS, dstTLS int
	err = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(source_server, ''), COALESCE(source_account_prefix, ''), COALESCE(source_use_tls, 0), COALESCE(destination_server, ''), COALESCE(destination_account_prefix, ''), COALESCE(destination_use_tls, 0) FROM Settings ORDER BY id ASC LIMIT 1`,
	).Scan(&out.SourceServer, &out.SourceAccountPrefix, &srcTLS, &out.DestinationServer, &out.DestinationAccountPrefix, &dstTLS)
	if err != nil {
		return nil, err
	}
	out.SourceUseTLS = srcTLS == 1
	out.DestinationUseTLS = dstTLS == 1
	return &out, nil
}

func (s *Store) UpdateSettingsCompat(ctx context.Context, sc *model.SettingsCompat) error {
	if sc == nil {
		return ErrInvalidInput
	}

	srcHost, srcPort, srcMode := normalizeServerAndTLS(sc.SourceServer, 0, "", sc.SourceUseTLS)
	dstHost, dstPort, dstMode := normalizeServerAndTLS(sc.DestinationServer, 0, "", sc.DestinationUseTLS)

	d, err := s.GetActiveDomain(ctx)
	if err == nil && d != nil {
		d.SourceServer = srcHost
		d.SourcePort = srcPort
		d.SourceTLSMode = srcMode
		d.SourceDomainSuffix = strings.TrimSpace(sc.SourceAccountPrefix)
		d.DestServer = dstHost
		d.DestPort = dstPort
		d.DestTLSMode = dstMode
		d.DestDomainSuffix = strings.TrimSpace(sc.DestinationAccountPrefix)
		if _, err := s.UpdateDomain(ctx, d); err != nil {
			return err
		}
	}

	srcTLSInt := 0
	if sc.SourceUseTLS {
		srcTLSInt = 1
	}
	dstTLSInt := 0
	if sc.DestinationUseTLS {
		dstTLSInt = 1
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE Settings SET source_server = ?, source_account_prefix = ?, source_use_tls = ?, destination_server = ?, destination_account_prefix = ?, destination_use_tls = ? WHERE id = 1`,
		srcHost, strings.TrimSpace(sc.SourceAccountPrefix), srcTLSInt, dstHost, strings.TrimSpace(sc.DestinationAccountPrefix), dstTLSInt,
	)
	return err
}
