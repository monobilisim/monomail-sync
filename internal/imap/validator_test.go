package imap

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"imap-sync/internal/model"
)

func generateSelfSignedCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		IsCA:         true,
		BasicConstraintsValid: true,
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert, err := x509.ParseCertificate(derBytes)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}

	pool := x509.NewCertPool()
	pool.AddCert(cert)

	return tls.Certificate{
		Certificate: [][]byte{derBytes},
		PrivateKey:  priv,
		Leaf:        cert,
	}, pool
}

type mockFolder struct {
	name     string
	noselect bool
	sizes    []uint32
}

type mockIMAPServer struct {
	ln       net.Listener
	user     string
	pass     string
	folders  []mockFolder
	stallCmd string
	wg       sync.WaitGroup
}

func startMockIMAPServer(t *testing.T, tlsCfg *tls.Config, user, pass string, folders []mockFolder, stallCmd string) *mockIMAPServer {
	t.Helper()
	var ln net.Listener
	var err error
	if tlsCfg != nil {
		ln, err = tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatalf("listen mock imap: %v", err)
	}

	srv := &mockIMAPServer{
		ln:       ln,
		user:     user,
		pass:     pass,
		folders:  folders,
		stallCmd: strings.ToUpper(stallCmd),
	}

	srv.wg.Add(1)
	go srv.serve()

	t.Cleanup(func() {
		_ = ln.Close()
		srv.wg.Wait()
	})
	return srv
}

func (s *mockIMAPServer) port() int {
	return s.ln.Addr().(*net.TCPAddr).Port
}

func (s *mockIMAPServer) serve() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer c.Close()
			s.handleConn(c)
		}(conn)
	}
}

func (s *mockIMAPServer) handleConn(conn net.Conn) {
	_, _ = fmt.Fprint(conn, "* OK [CAPABILITY IMAP4rev1] Mock IMAP ready\r\n")
	reader := bufio.NewReader(conn)
	selected := ""

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		parts := strings.SplitN(line, " ", 3)
		if len(parts) < 2 {
			continue
		}
		tag := parts[0]
		cmd := strings.ToUpper(parts[1])
		args := ""
		if len(parts) == 3 {
			args = parts[2]
		}

		if s.stallCmd != "" && cmd == s.stallCmd {
			// Intentionally stall until client closes connection on deadline.
			buf := make([]byte, 1)
			_, _ = conn.Read(buf)
			return
		}

		switch cmd {
		case "CAPABILITY":
			_, _ = fmt.Fprint(conn, "* CAPABILITY IMAP4rev1\r\n")
			_, _ = fmt.Fprintf(conn, "%s OK CAPABILITY completed\r\n", tag)
		case "LOGIN":
			creds := parseIMAPArgs(args)
			if len(creds) >= 2 && creds[0] == s.user && creds[1] == s.pass {
				_, _ = fmt.Fprintf(conn, "%s OK LOGIN completed\r\n", tag)
			} else {
				_, _ = fmt.Fprintf(conn, "%s NO [AUTHENTICATIONFAILED] Invalid credentials\r\n", tag)
			}
		case "LIST":
			for _, f := range s.folders {
				attr := `\HasNoChildren`
				if f.noselect {
					attr = `\Noselect`
				}
				_, _ = fmt.Fprintf(conn, "* LIST (%s) \"/\" %q\r\n", attr, f.name)
			}
			_, _ = fmt.Fprintf(conn, "%s OK LIST completed\r\n", tag)
		case "EXAMINE", "SELECT":
			mbArgs := parseIMAPArgs(args)
			target := ""
			if len(mbArgs) > 0 {
				target = mbArgs[0]
			}
			var found *mockFolder
			for i := range s.folders {
				if s.folders[i].name == target && !s.folders[i].noselect {
					found = &s.folders[i]
					break
				}
			}
			if found == nil {
				_, _ = fmt.Fprintf(conn, "%s NO Mailbox not found\r\n", tag)
				continue
			}
			selected = found.name
			_, _ = fmt.Fprintf(conn, "* %d EXISTS\r\n", len(found.sizes))
			_, _ = fmt.Fprintf(conn, "* 0 RECENT\r\n")
			_, _ = fmt.Fprintf(conn, "%s OK [READ-ONLY] SELECT completed\r\n", tag)
		case "FETCH":
			for i := range s.folders {
				if s.folders[i].name == selected {
					for idx, sz := range s.folders[i].sizes {
						_, _ = fmt.Fprintf(conn, "* %d FETCH (RFC822.SIZE %d)\r\n", idx+1, sz)
					}
					break
				}
			}
			_, _ = fmt.Fprintf(conn, "%s OK FETCH completed\r\n", tag)
		case "LOGOUT":
			_, _ = fmt.Fprint(conn, "* BYE Mock IMAP logging out\r\n")
			_, _ = fmt.Fprintf(conn, "%s OK LOGOUT completed\r\n", tag)
			return
		default:
			_, _ = fmt.Fprintf(conn, "%s BAD Unsupported command %s\r\n", tag, cmd)
		}
	}
}

func parseIMAPArgs(raw string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		switch {
		case ch == '"':
			inQuote = !inQuote
		case ch == ' ' && !inQuote:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func TestValidateInputHelpers(t *testing.T) {
	host, port, err := ValidateServerAddress("imap.example.com", 993)
	if err != nil || host != "imap.example.com" || port != 993 {
		t.Fatalf("unexpected result: host=%q port=%d err=%v", host, port, err)
	}

	host, port, err = ValidateServerAddress("mail.example.com:143", 993)
	if err != nil || host != "mail.example.com" || port != 143 {
		t.Fatalf("unexpected host:port result: host=%q port=%d err=%v", host, port, err)
	}

	invalidServers := []string{
		"",
		"-oProxyCommand=bad",
		"imap.example.com\r\n",
		"imap.example.com\x00",
		"imap.example.com:0",
		"imap.example.com:70000",
		"imap.example.com:abc",
		"imap example.com",
	}
	for _, s := range invalidServers {
		if _, _, err := ValidateServerAddress(s, 993); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for server %q, got %v", s, err)
		}
	}

	if err := ValidateCredentialInput("imap.example.com", "-baduser", "pass"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for leading '-' account, got %v", err)
	}
	if err := ValidateCredentialInput("imap.example.com", "user@example.com", "bad\npass"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for newline in password, got %v", err)
	}
	if err := ValidateCredentialInput("imap.example.com", "user@example.com", "good pass with spaces!"); err != nil {
		t.Fatalf("expected password with spaces to be allowed, got %v", err)
	}
}

func TestStrictTLSVerification(t *testing.T) {
	cert, pool := generateSelfSignedCert(t)
	srv := startMockIMAPServer(t, &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, "alice@example.com", "s3cr3t", nil, "")

	ctx := context.Background()

	// 1. Default strict validator MUST reject untrusted self-signed cert.
	strictVal := NewValidator()
	res := strictVal.TestReachability(ctx, "127.0.0.1", srv.port(), model.TLSModeTLS, false)
	if res.Reachable {
		t.Fatalf("expected strict TLS reachability to reject self-signed cert")
	}
	err := strictVal.ValidateCredentials(ctx, Endpoint{
		Server:        "127.0.0.1",
		Port:          srv.port(),
		TLSMode:       model.TLSModeTLS,
		SkipTLSVerify: false,
		Account:       "alice@example.com",
		Password:      "s3cr3t",
	})
	if !errors.Is(err, ErrTLSFailed) {
		t.Fatalf("expected ErrTLSFailed when SkipTLSVerify=false, got %v", err)
	}

	// 2. Opt-in SkipTLSVerify=true succeeds.
	if err := strictVal.ValidateCredentials(ctx, Endpoint{
		Server:        "127.0.0.1",
		Port:          srv.port(),
		TLSMode:       model.TLSModeTLS,
		SkipTLSVerify: true,
		Account:       "alice@example.com",
		Password:      "s3cr3t",
	}); err != nil {
		t.Fatalf("expected SkipTLSVerify=true to succeed, got %v", err)
	}

	// 3. Trusted RootCAs with SkipTLSVerify=false succeeds.
	trustedVal := NewValidator()
	trustedVal.RootCAs = pool
	if res := trustedVal.TestReachability(ctx, "127.0.0.1", srv.port(), model.TLSModeTLS, false); !res.Reachable {
		t.Fatalf("expected trusted RootCA reachability to succeed: %+v", res)
	}
	if err := trustedVal.ValidateCredentials(ctx, Endpoint{
		Server:        "127.0.0.1",
		Port:          srv.port(),
		TLSMode:       model.TLSModeTLS,
		SkipTLSVerify: false,
		Account:       "alice@example.com",
		Password:      "s3cr3t",
	}); err != nil {
		t.Fatalf("expected trusted RootCA validation to succeed, got %v", err)
	}

	// 4. Wrong password returns ErrAuthFailed.
	err = trustedVal.ValidateCredentials(ctx, Endpoint{
		Server:   "127.0.0.1",
		Port:     srv.port(),
		TLSMode:  model.TLSModeTLS,
		Account:  "alice@example.com",
		Password: "wrong",
	})
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("expected ErrAuthFailed, got %v", err)
	}
}

func TestStalledServerEnforcesDeadline(t *testing.T) {
	srv := startMockIMAPServer(t, nil, "alice", "secret", nil, "LOGIN")

	v := &DefaultValidator{
		DialTimeout:       500 * time.Millisecond,
		ValidationTimeout: 150 * time.Millisecond,
		StatsTimeout:      150 * time.Millisecond,
	}

	start := time.Now()
	err := v.ValidateCredentials(context.Background(), Endpoint{
		Server:   "127.0.0.1",
		Port:     srv.port(),
		TLSMode:  model.TLSModeNone,
		Account:  "alice",
		Password: "secret",
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected timeout error on stalled LOGIN")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("deadline took too long: %v", elapsed)
	}
}

func TestMailboxStatsAndCompareFolders(t *testing.T) {
	cert, pool := generateSelfSignedCert(t)
	tlsCfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}

	srcSrv := startMockIMAPServer(t, tlsCfg, "src@old.com", "p1", []mockFolder{
		{name: "Public", noselect: true},
		{name: "INBOX", sizes: []uint32{1024, 2048}},
		{name: "Sent", sizes: []uint32{512}},
		{name: "Archive", sizes: []uint32{4096, 4096, 4096}},
	}, "")

	dstSrv := startMockIMAPServer(t, nil, "dst@new.com", "p2", []mockFolder{
		{name: "INBOX", sizes: []uint32{1024}},
		{name: "Sent", sizes: []uint32{512}},
	}, "")

	v := NewValidator()
	v.RootCAs = pool

	cmp, err := v.CompareFolders(context.Background(),
		Endpoint{
			Server:   "127.0.0.1",
			Port:     srcSrv.port(),
			TLSMode:  model.TLSModeTLS,
			Account:  "src@old.com",
			Password: "p1",
		},
		Endpoint{
			Server:   "127.0.0.1",
			Port:     dstSrv.port(),
			TLSMode:  model.TLSModeNone,
			Account:  "dst@new.com",
			Password: "p2",
		},
	)
	if err != nil {
		t.Fatalf("CompareFolders failed: %v", err)
	}

	if cmp.Source.TotalMessages != 6 || cmp.Source.TotalSize != 15872 {
		t.Fatalf("unexpected source totals: %+v", cmp.Source)
	}
	if cmp.Destination.TotalMessages != 2 || cmp.Destination.TotalSize != 1536 {
		t.Fatalf("unexpected destination totals: %+v", cmp.Destination)
	}
	if len(cmp.Folders) != 3 {
		t.Fatalf("expected 3 selectable folders (Noselect skipped), got %d: %+v", len(cmp.Folders), cmp.Folders)
	}
	// INBOX should be sorted first.
	if cmp.Folders[0].Folder != "INBOX" || cmp.Folders[0].DiffMessages != 1 {
		t.Fatalf("unexpected INBOX comparison: %+v", cmp.Folders[0])
	}
	if cmp.Folders[1].Folder != "Archive" || cmp.Folders[1].DiffMessages != 3 || cmp.Folders[1].DestMessages != 0 {
		t.Fatalf("unexpected Archive comparison: %+v", cmp.Folders[1])
	}
	if cmp.Folders[2].Folder != "Sent" || cmp.Folders[2].DiffMessages != 0 {
		t.Fatalf("unexpected Sent comparison: %+v", cmp.Folders[2])
	}
}
