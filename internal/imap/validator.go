package imap

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"imap-sync/internal/ews"
	"imap-sync/internal/model"

	goimap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

const (
	DefaultDialTimeout       = 15 * time.Second
	DefaultValidationTimeout = 30 * time.Second
	DefaultStatsTimeout      = 120 * time.Second
)

var (
	ErrInvalidInput     = errors.New("invalid imap input")
	ErrConnectionFailed = errors.New("imap connection failed")
	ErrTLSFailed        = errors.New("imap tls failed")
	ErrAuthFailed       = errors.New("imap authentication failed")
)

type Endpoint struct {
	Server        string        `json:"server"`
	Port          int           `json:"port"`
	TLSMode       model.TLSMode `json:"tls_mode"`
	SkipTLSVerify bool          `json:"skip_tls_verify"`
	Account       string        `json:"account"`
	Password      string        `json:"-"`
}

type ReachabilityResult struct {
	Reachable bool   `json:"reachable"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	TLSMode   string `json:"tls_mode"`
	LatencyMs int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

type CompareResult struct {
	Source      *model.MailboxStats      `json:"source,omitempty"`
	Destination *model.MailboxStats      `json:"destination,omitempty"`
	Folders     []model.FolderComparison `json:"folders"`
	SourceError string                   `json:"source_error,omitempty"`
	DestError   string                   `json:"dest_error,omitempty"`
}

type Validator interface {
	TestReachability(ctx context.Context, host string, port int, tlsMode model.TLSMode, skipTLSVerify bool) ReachabilityResult
	ValidateCredentials(ctx context.Context, ep Endpoint) error
	GetMailboxStats(ctx context.Context, ep Endpoint) (*model.MailboxStats, error)
	CompareFolders(ctx context.Context, source, dest Endpoint) (*CompareResult, error)
}

type DefaultValidator struct {
	DialTimeout       time.Duration
	ValidationTimeout time.Duration
	StatsTimeout      time.Duration
	RootCAs           *x509.CertPool
}

func NewValidator() *DefaultValidator {
	return &DefaultValidator{
		DialTimeout:       DefaultDialTimeout,
		ValidationTimeout: DefaultValidationTimeout,
		StatsTimeout:      DefaultStatsTimeout,
	}
}

func containsControlOrNull(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

func ValidateServerAddress(raw string, defaultPort int) (string, int, error) {
	if defaultPort <= 0 || defaultPort > 65535 {
		defaultPort = 993
	}
	if raw == "" {
		return "", 0, fmt.Errorf("%w: server address is required", ErrInvalidInput)
	}
	if containsControlOrNull(raw) {
		return "", 0, fmt.Errorf("%w: server address contains invalid control characters", ErrInvalidInput)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed != raw || strings.ContainsAny(trimmed, " \t\v\f") {
		return "", 0, fmt.Errorf("%w: server address must not contain whitespace", ErrInvalidInput)
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", 0, fmt.Errorf("%w: server address must not start with '-'", ErrInvalidInput)
	}

	host := trimmed
	port := defaultPort

	if strings.HasPrefix(strings.ToLower(trimmed), "https://") {
		if _, err := ews.BuildEndpointURL(trimmed, defaultPort); err != nil {
			return "", 0, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		return trimmed, defaultPort, nil
	}

	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]")
	} else if h, p, err := net.SplitHostPort(trimmed); err == nil {
		n, convErr := strconv.Atoi(p)
		if convErr != nil || n < 1 || n > 65535 {
			return "", 0, fmt.Errorf("%w: invalid port %q", ErrInvalidInput, p)
		}
		host = h
		port = n
	} else if strings.Count(trimmed, ":") == 1 {
		parts := strings.SplitN(trimmed, ":", 2)
		n, convErr := strconv.Atoi(parts[1])
		if convErr != nil || n < 1 || n > 65535 {
			return "", 0, fmt.Errorf("%w: invalid port %q", ErrInvalidInput, parts[1])
		}
		host = parts[0]
		port = n
	}

	if host == "" || strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t\r\n\x00") {
		return "", 0, fmt.Errorf("%w: invalid server host", ErrInvalidInput)
	}

	return host, port, nil
}

func ValidateCredentialInput(server, account, password string) error {
	if server == "" {
		return fmt.Errorf("%w: server address is required", ErrInvalidInput)
	}
	if account == "" {
		return fmt.Errorf("%w: account is required", ErrInvalidInput)
	}
	if password == "" {
		return fmt.Errorf("%w: password is required", ErrInvalidInput)
	}
	if containsControlOrNull(server) || containsControlOrNull(account) || containsControlOrNull(password) {
		return fmt.Errorf("%w: input contains invalid control characters", ErrInvalidInput)
	}
	if strings.HasPrefix(account, "-") || strings.ContainsAny(account, " \t\v\f") {
		return fmt.Errorf("%w: invalid account format", ErrInvalidInput)
	}
	if _, _, err := ValidateServerAddress(server, 993); err != nil {
		return err
	}
	return nil
}

func (v *DefaultValidator) dialTimeout() time.Duration {
	if v != nil && v.DialTimeout > 0 {
		return v.DialTimeout
	}
	return DefaultDialTimeout
}

func (v *DefaultValidator) validationTimeout() time.Duration {
	if v != nil && v.ValidationTimeout > 0 {
		return v.ValidationTimeout
	}
	return DefaultValidationTimeout
}

func (v *DefaultValidator) statsTimeout() time.Duration {
	if v != nil && v.StatsTimeout > 0 {
		return v.StatsTimeout
	}
	return DefaultStatsTimeout
}

func (v *DefaultValidator) tlsConfig(host string, skipVerify bool) *tls.Config {
	cfg := &tls.Config{
		InsecureSkipVerify: skipVerify,
		ServerName:         host,
		MinVersion:         tls.VersionTLS12,
	}
	if v != nil && v.RootCAs != nil {
		cfg.RootCAs = v.RootCAs
	}
	return cfg
}

func resolveHostPortMode(server string, port int, mode model.TLSMode) (string, int, model.TLSMode, error) {
	if !mode.Valid() {
		mode = model.TLSModeTLS
	}
	defaultPort := model.DefaultPortForTLSMode(mode)
	if port > 0 {
		if port < 1 || port > 65535 {
			return "", 0, "", fmt.Errorf("%w: port %d out of range", ErrInvalidInput, port)
		}
		defaultPort = port
	}

	host, parsedPort, err := ValidateServerAddress(server, defaultPort)
	if err != nil {
		return "", 0, "", err
	}
	if port > 0 {
		parsedPort = port
	}
	return host, parsedPort, mode, nil
}

func (v *DefaultValidator) connect(ctx context.Context, host string, port int, tlsMode model.TLSMode, skipVerify bool, opTimeout time.Duration) (*client.Client, func(), error) {
	opCtx, cancel := context.WithTimeout(ctx, opTimeout)
	deadline, _ := opCtx.Deadline()

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	dialer := &net.Dialer{Timeout: v.dialTimeout()}
	rawConn, err := dialer.DialContext(opCtx, "tcp", addr)
	if err != nil {
		cancel()
		return nil, func() {}, fmt.Errorf("%w: %v", ErrConnectionFailed, err)
	}

	done := make(chan struct{})
	go func() {
		select {
		case <-opCtx.Done():
			_ = rawConn.Close()
		case <-done:
		}
	}()

	_ = rawConn.SetDeadline(deadline)
	tlsCfg := v.tlsConfig(host, skipVerify)

	var c *client.Client
	switch tlsMode {
	case model.TLSModeTLS:
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(opCtx); err != nil {
			close(done)
			_ = rawConn.Close()
			cancel()
			return nil, func() {}, fmt.Errorf("%w: %v", ErrTLSFailed, err)
		}
		_ = tlsConn.SetDeadline(deadline)
		c, err = client.New(tlsConn)
		if err != nil {
			close(done)
			_ = tlsConn.Close()
			cancel()
			return nil, func() {}, fmt.Errorf("%w: %v", ErrConnectionFailed, err)
		}
	case model.TLSModeStartTLS:
		c, err = client.New(rawConn)
		if err != nil {
			close(done)
			_ = rawConn.Close()
			cancel()
			return nil, func() {}, fmt.Errorf("%w: %v", ErrConnectionFailed, err)
		}
		if !c.IsTLS() {
			if err := c.StartTLS(tlsCfg); err != nil {
				_ = c.Terminate()
				close(done)
				cancel()
				return nil, func() {}, fmt.Errorf("%w: %v", ErrTLSFailed, err)
			}
		}
	case model.TLSModeNone:
		c, err = client.New(rawConn)
		if err != nil {
			close(done)
			_ = rawConn.Close()
			cancel()
			return nil, func() {}, fmt.Errorf("%w: %v", ErrConnectionFailed, err)
		}
	default:
		close(done)
		_ = rawConn.Close()
		cancel()
		return nil, func() {}, fmt.Errorf("%w: unsupported tls mode %q", ErrInvalidInput, tlsMode)
	}

	c.Timeout = opTimeout

	cleanup := func() {
		if opCtx.Err() != nil {
			_ = c.Terminate()
		} else {
			_ = rawConn.SetDeadline(time.Now().Add(2 * time.Second))
			_ = c.Logout()
			_ = c.Terminate()
		}
		close(done)
		cancel()
	}

	return c, cleanup, nil
}

func (v *DefaultValidator) TestReachability(ctx context.Context, host string, port int, tlsMode model.TLSMode, skipTLSVerify bool) ReachabilityResult {
	start := time.Now()
	resolvedHost, resolvedPort, mode, err := resolveHostPortMode(host, port, tlsMode)
	if err != nil {
		return ReachabilityResult{
			Reachable: false,
			Host:      host,
			Port:      port,
			TLSMode:   string(tlsMode),
			LatencyMs: time.Since(start).Milliseconds(),
			Error:     err.Error(),
		}
	}

	if mode == model.TLSModeEWS {
		cli, cErr := ews.NewClient(ews.Config{
			Server:        resolvedHost,
			Port:          resolvedPort,
			SkipTLSVerify: skipTLSVerify,
			Timeout:       v.validationTimeout(),
			RootCAs:       v.RootCAs,
		})
		if cErr != nil {
			return ReachabilityResult{
				Reachable: false,
				Host:      resolvedHost,
				Port:      resolvedPort,
				TLSMode:   string(mode),
				LatencyMs: time.Since(start).Milliseconds(),
				Error:     cErr.Error(),
			}
		}
		defer cli.Close()
		lat, rErr := cli.CheckReachability(ctx)
		if rErr != nil {
			return ReachabilityResult{
				Reachable: false,
				Host:      resolvedHost,
				Port:      resolvedPort,
				TLSMode:   string(mode),
				LatencyMs: lat.Milliseconds(),
				Error:     mapEWSErr(rErr).Error(),
			}
		}
		return ReachabilityResult{
			Reachable: true,
			Host:      resolvedHost,
			Port:      resolvedPort,
			TLSMode:   string(mode),
			LatencyMs: lat.Milliseconds(),
		}
	}

	c, cleanup, err := v.connect(ctx, resolvedHost, resolvedPort, mode, skipTLSVerify, v.validationTimeout())
	if err != nil {
		return ReachabilityResult{
			Reachable: false,
			Host:      resolvedHost,
			Port:      resolvedPort,
			TLSMode:   string(mode),
			LatencyMs: time.Since(start).Milliseconds(),
			Error:     err.Error(),
		}
	}
	_ = c
	cleanup()

	return ReachabilityResult{
		Reachable: true,
		Host:      resolvedHost,
		Port:      resolvedPort,
		TLSMode:   string(mode),
		LatencyMs: time.Since(start).Milliseconds(),
	}
}

func (v *DefaultValidator) ValidateCredentials(ctx context.Context, ep Endpoint) error {
	if err := ValidateCredentialInput(ep.Server, ep.Account, ep.Password); err != nil {
		return err
	}
	host, port, mode, err := resolveHostPortMode(ep.Server, ep.Port, ep.TLSMode)
	if err != nil {
		return err
	}

	if mode == model.TLSModeEWS {
		cli, cErr := ews.NewClient(ews.Config{
			Server:        host,
			Port:          port,
			SkipTLSVerify: ep.SkipTLSVerify,
			Username:      ep.Account,
			Password:      ep.Password,
			Timeout:       v.validationTimeout(),
			RootCAs:       v.RootCAs,
		})
		if cErr != nil {
			return mapEWSErr(cErr)
		}
		defer cli.Close()
		if err := cli.ValidateCredentials(ctx); err != nil {
			return mapEWSErr(err)
		}
		return nil
	}

	c, cleanup, err := v.connect(ctx, host, port, mode, ep.SkipTLSVerify, v.validationTimeout())
	if err != nil {
		return err
	}
	defer cleanup()

	if err := c.Login(ep.Account, ep.Password); err != nil {
		return fmt.Errorf("%w: %v", ErrAuthFailed, err)
	}
	return nil
}

func (v *DefaultValidator) GetMailboxStats(ctx context.Context, ep Endpoint) (*model.MailboxStats, error) {
	if err := ValidateCredentialInput(ep.Server, ep.Account, ep.Password); err != nil {
		return nil, err
	}
	host, port, mode, err := resolveHostPortMode(ep.Server, ep.Port, ep.TLSMode)
	if err != nil {
		return nil, err
	}

	if mode == model.TLSModeEWS {
		cli, cErr := ews.NewClient(ews.Config{
			Server:        host,
			Port:          port,
			SkipTLSVerify: ep.SkipTLSVerify,
			Username:      ep.Account,
			Password:      ep.Password,
			Timeout:       v.statsTimeout(),
			RootCAs:       v.RootCAs,
		})
		if cErr != nil {
			return nil, mapEWSErr(cErr)
		}
		defer cli.Close()
		folders, fErr := cli.ListMailFolders(ctx)
		if fErr != nil {
			return nil, mapEWSErr(fErr)
		}
		stats := &model.MailboxStats{
			Mailboxes: make([]model.FolderStat, 0, len(folders)),
		}
		for _, f := range folders {
			cnt := uint32(0)
			if f.TotalCount > 0 {
				cnt = uint32(f.TotalCount)
			}
			stats.Mailboxes = append(stats.Mailboxes, model.FolderStat{
				Name:     f.IMAPPath,
				Messages: cnt,
			})
			stats.TotalMessages += cnt
		}
		return stats, nil
	}

	c, cleanup, err := v.connect(ctx, host, port, mode, ep.SkipTLSVerify, v.statsTimeout())
	if err != nil {
		return nil, err
	}
	defer cleanup()

	if err := c.Login(ep.Account, ep.Password); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAuthFailed, err)
	}

	mailboxesCh := make(chan *goimap.MailboxInfo, 100)
	listDone := make(chan error, 1)
	go func() {
		listDone <- c.List("", "*", mailboxesCh)
	}()

	type mbEntry struct {
		name     string
		noselect bool
	}
	var entries []mbEntry
	for m := range mailboxesCh {
		noselect := false
		for _, attr := range m.Attributes {
			if strings.EqualFold(attr, goimap.NoSelectAttr) {
				noselect = true
				break
			}
		}
		entries = append(entries, mbEntry{name: m.Name, noselect: noselect})
	}
	if err := <-listDone; err != nil {
		return nil, fmt.Errorf("LIST failed: %w", err)
	}

	stats := &model.MailboxStats{
		Mailboxes: make([]model.FolderStat, 0, len(entries)),
	}

	for _, entry := range entries {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if entry.noselect {
			continue
		}

		mbox, err := c.Select(entry.name, true)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}

		info := model.FolderStat{
			Name:     entry.name,
			Messages: mbox.Messages,
		}

		if mbox.Messages > 0 {
			seqset := new(goimap.SeqSet)
			seqset.AddRange(1, mbox.Messages)

			messages := make(chan *goimap.Message, 100)
			fetchDone := make(chan error, 1)
			go func() {
				fetchDone <- c.Fetch(seqset, []goimap.FetchItem{goimap.FetchRFC822Size}, messages)
			}()

			var totalSize uint64
			for msg := range messages {
				totalSize += uint64(msg.Size)
			}
			if fetchErr := <-fetchDone; fetchErr != nil {
				return nil, fmt.Errorf("FETCH %s failed: %w", entry.name, fetchErr)
			}

			info.Size = totalSize
			info.SizeMB = roundMB(totalSize)
		}

		stats.Mailboxes = append(stats.Mailboxes, info)
		stats.TotalMessages += info.Messages
		stats.TotalSize += info.Size
	}

	stats.TotalSizeMB = roundMB(stats.TotalSize)
	return stats, nil
}

func (v *DefaultValidator) CompareFolders(ctx context.Context, source, dest Endpoint) (*CompareResult, error) {
	var (
		srcStats *model.MailboxStats
		dstStats *model.MailboxStats
		srcErr   error
		dstErr   error
		wg       sync.WaitGroup
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		srcStats, srcErr = v.GetMailboxStats(ctx, source)
	}()
	go func() {
		defer wg.Done()
		dstStats, dstErr = v.GetMailboxStats(ctx, dest)
	}()
	wg.Wait()

	res := &CompareResult{
		Source:      srcStats,
		Destination: dstStats,
		Folders:     make([]model.FolderComparison, 0),
	}
	if srcErr != nil {
		res.SourceError = srcErr.Error()
	}
	if dstErr != nil {
		res.DestError = dstErr.Error()
	}

	folderMap := make(map[string]*model.FolderComparison)
	if srcStats != nil {
		for _, f := range srcStats.Mailboxes {
			fc, ok := folderMap[f.Name]
			if !ok {
				fc = &model.FolderComparison{Folder: f.Name}
				folderMap[f.Name] = fc
			}
			fc.SourceMessages = f.Messages
			fc.SourceSize = f.Size
			fc.SourceSizeMB = f.SizeMB
		}
	}
	if dstStats != nil {
		for _, f := range dstStats.Mailboxes {
			fc, ok := folderMap[f.Name]
			if !ok {
				fc = &model.FolderComparison{Folder: f.Name}
				folderMap[f.Name] = fc
			}
			fc.DestMessages = f.Messages
			fc.DestSize = f.Size
			fc.DestSizeMB = f.SizeMB
		}
	}

	for _, fc := range folderMap {
		fc.DiffMessages = int64(fc.SourceMessages) - int64(fc.DestMessages)
		res.Folders = append(res.Folders, *fc)
	}

	sort.Slice(res.Folders, func(i, j int) bool {
		a, b := res.Folders[i].Folder, res.Folders[j].Folder
		aInbox := strings.EqualFold(a, "INBOX")
		bInbox := strings.EqualFold(b, "INBOX")
		if aInbox != bInbox {
			return aInbox
		}
		return strings.ToLower(a) < strings.ToLower(b)
	})

	if srcErr != nil && dstErr != nil {
		return res, fmt.Errorf("source (%v) and destination (%v) stats failed", srcErr, dstErr)
	}
	if srcErr != nil {
		return res, fmt.Errorf("source stats failed: %w", srcErr)
	}
	if dstErr != nil {
		return res, fmt.Errorf("destination stats failed: %w", dstErr)
	}
	return res, nil
}

func roundMB(bytes uint64) float64 {
	return math.Round(float64(bytes)/(1024*1024)*100) / 100
}

func mapEWSErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, ews.ErrAuthFailed):
		return fmt.Errorf("%w: %v", ErrAuthFailed, err)
	case errors.Is(err, ews.ErrTLSFailed):
		return fmt.Errorf("%w: %v", ErrTLSFailed, err)
	case errors.Is(err, ews.ErrInvalidInput):
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	default:
		return fmt.Errorf("%w: %v", ErrConnectionFailed, err)
	}
}
