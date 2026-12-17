package dav

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTLSClientForTest(t *testing.T, srv *httptest.Server, explicitBaseURL, destServer, user, pass string) *Client {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	c, err := NewClient(Config{
		BaseURL:    explicitBaseURL,
		DestServer: destServer,
		Username:   user,
		Password:   pass,
		RootCAs:    pool,
		Timeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	if explicitBaseURL == "" {
		// Map port-stripped :443 requests in tests to the httptest server's ephemeral port.
		tr := c.httpClient.Transport.(*http.Transport)
		targetAddr := srv.Listener.Addr().String()
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, targetAddr)
		}
	}
	t.Cleanup(c.Close)
	return c
}

func TestBuildBaseURLValidation(t *testing.T) {
	tests := []struct {
		name        string
		explicitURL string
		destServer  string
		want        string
		wantErr     error
		noLeak      string
	}{
		{
			name:       "dest server with port",
			destServer: "mail.eyupsultan.bel.tr:993",
			want:       "https://mail.eyupsultan.bel.tr/dav/",
		},
		{
			name:       "dest server ipv6 with port",
			destServer: "[::1]:993",
			want:       "https://[::1]/dav/",
		},
		{
			name:       "dest server bare ipv6",
			destServer: "::1",
			want:       "https://[::1]/dav/",
		},
		{
			name:        "explicit url trailing slash added",
			explicitURL: "https://dav.example.com:8443/cal",
			want:        "https://dav.example.com:8443/cal/",
		},
		{
			name:        "explicit uppercase scheme normalized",
			explicitURL: "HTTPS://dav.example.com/dav",
			want:        "https://dav.example.com/dav/",
		},
		{
			name:        "plaintext http rejected",
			explicitURL: "http://mail.example.com/dav/",
			wantErr:     ErrInvalidInput,
			noLeak:      "mail.example.com",
		},
		{
			name:        "embedded creds rejected without leaking",
			explicitURL: "https://secretuser:secretpass@mail.example.com/dav/",
			wantErr:     ErrInvalidInput,
			noLeak:      "secretpass",
		},
		{
			name:        "query rejected",
			explicitURL: "https://mail.example.com/dav/?foo=bar",
			wantErr:     ErrInvalidInput,
		},
		{
			name:        "fragment rejected",
			explicitURL: "https://mail.example.com/dav/#frag",
			wantErr:     ErrInvalidInput,
		},
		{
			name:        "control char rejected",
			explicitURL: "https://mail.example.com/dav/\x00",
			wantErr:     ErrInvalidInput,
		},
		{
			name:        "whitespace rejected",
			explicitURL: "https://mail.example.com/da v/",
			wantErr:     ErrInvalidInput,
		},
		{
			name:        "empty port rejected",
			explicitURL: "https://mail.example.com:/dav/",
			wantErr:     ErrInvalidInput,
		},
		{
			name:        "out of range port rejected",
			explicitURL: "https://mail.example.com:70000/dav/",
			wantErr:     ErrInvalidInput,
		},
		{
			name:       "dest server invalid port rejected",
			destServer: "mail.example.com:99999",
			wantErr:    ErrInvalidInput,
		},
		{
			name:       "both empty rejected",
			destServer: "",
			wantErr:    ErrInvalidInput,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BuildBaseURL(tc.explicitURL, tc.destServer)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("expected error %v, got %v (url=%q)", tc.wantErr, err, got)
				}
				if tc.noLeak != "" && strings.Contains(err.Error(), tc.noLeak) {
					t.Fatalf("error leaked sensitive/raw input %q: %v", tc.noLeak, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDiscoverPrincipalAndWellKnownFallback(t *testing.T) {
	t.Run("zimbra principal and home sets", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "PROPFIND" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Server", "Zimbra/10.0")
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			switch r.URL.Path {
			case "/dav/":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/</D:href>
    <D:propstat>
      <D:prop>
        <D:current-user-principal><D:href>/dav/alice%40example.com/</D:href></D:current-user-principal>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			case "/dav/alice@example.com/":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
  <D:response>
    <D:href>/dav/alice%40example.com/</D:href>
    <D:propstat>
      <D:prop>
        <C:calendar-home-set><D:href>/dav/alice%40example.com/</D:href></C:calendar-home-set>
        <CA:addressbook-home-set><D:href>/dav/alice%40example.com/</D:href></CA:addressbook-home-set>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, "", "127.0.0.1:993", "alice@example.com", "secret")
		res, err := c.Discover(context.Background())
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		if !res.IsZimbra {
			t.Fatalf("expected IsZimbra=true")
		}
		wantPrincipal := "https://127.0.0.1/dav/alice%40example.com/"
		if res.PrincipalURL != wantPrincipal {
			t.Fatalf("PrincipalURL=%q, want %q", res.PrincipalURL, wantPrincipal)
		}
		if res.CalendarHomeURL != wantPrincipal || res.AddressBookHomeURL != wantPrincipal {
			t.Fatalf("unexpected home URLs: cal=%q ab=%q", res.CalendarHomeURL, res.AddressBookHomeURL)
		}
	})

	t.Run("non-zimbra dav principals path without headers sets IsZimbra false", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "PROPFIND" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			switch r.URL.Path {
			case "/dav/":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/</D:href>
    <D:propstat>
      <D:prop>
        <D:current-user-principal><D:href>/dav/principals/user/u/</D:href></D:current-user-principal>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			case "/dav/principals/user/u/":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
  <D:response>
    <D:href>/dav/principals/user/u/</D:href>
    <D:propstat>
      <D:prop>
        <C:calendar-home-set><D:href>/dav/calendars/user/u/</D:href></C:calendar-home-set>
        <CA:addressbook-home-set><D:href>/dav/addressbooks/user/u/</D:href></CA:addressbook-home-set>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, "", "127.0.0.1:993", "u", "secret")
		res, err := c.Discover(context.Background())
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		if res.IsZimbra {
			t.Fatalf("expected IsZimbra=false for Cyrus/SabreDAV /dav/principals/ layout without Zimbra headers")
		}
		if res.CalendarHomeURL != "https://127.0.0.1/dav/calendars/user/u/" {
			t.Fatalf("unexpected CalendarHomeURL=%q", res.CalendarHomeURL)
		}
	})

	t.Run("zimbra same principal and calendar-home without headers sets IsZimbra true", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "PROPFIND" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			switch r.URL.Path {
			case "/dav/":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/</D:href>
    <D:propstat>
      <D:prop>
        <D:current-user-principal><D:href>/dav/user%40ex.com/</D:href></D:current-user-principal>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			case "/dav/user@ex.com/":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
  <D:response>
    <D:href>/dav/user%40ex.com/</D:href>
    <D:propstat>
      <D:prop>
        <C:calendar-home-set><D:href>/dav/user%40ex.com/</D:href></C:calendar-home-set>
        <CA:addressbook-home-set><D:href>/dav/user%40ex.com/</D:href></CA:addressbook-home-set>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, "", "127.0.0.1:993", "user@ex.com", "secret")
		res, err := c.Discover(context.Background())
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		if !res.IsZimbra {
			t.Fatalf("expected IsZimbra=true when principal and calendar-home share /dav/<user>/ without headers")
		}
	})

	t.Run("zimbra 10 principals users path and shared dav home without headers sets IsZimbra true", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "PROPFIND" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			switch r.URL.Path {
			case "/dav/":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/</D:href>
    <D:propstat>
      <D:prop>
        <D:current-user-principal><D:href>/principals/users/user%40ex.com/</D:href></D:current-user-principal>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			case "/principals/users/user@ex.com/":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
  <D:response>
    <D:href>/principals/users/user%40ex.com/</D:href>
    <D:propstat>
      <D:prop>
        <C:calendar-home-set><D:href>/dav/user%40ex.com/</D:href></C:calendar-home-set>
        <CA:addressbook-home-set><D:href>/dav/user%40ex.com/</D:href></CA:addressbook-home-set>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, "", "127.0.0.1:993", "user@ex.com", "secret")
		res, err := c.Discover(context.Background())
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		if !res.IsZimbra {
			t.Fatalf("expected IsZimbra=true for Zimbra 10 /principals/users/ + /dav/<user>/ layout without headers")
		}
		wantHome := "https://127.0.0.1/dav/user%40ex.com/"
		if res.CalendarHomeURL != wantHome || res.AddressBookHomeURL != wantHome {
			t.Fatalf("unexpected home URLs: cal=%q ab=%q", res.CalendarHomeURL, res.AddressBookHomeURL)
		}
	})

	t.Run("well-known same-host https redirect succeeds", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/dav/":
				w.WriteHeader(http.StatusNotFound)
			case "/.well-known/caldav":
				w.Header().Set("Location", "/caldav/")
				w.WriteHeader(http.StatusMovedPermanently)
			case "/caldav/":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/caldav/</D:href>
    <D:propstat>
      <D:prop>
        <D:current-user-principal><D:href>/principals/alice/</D:href></D:current-user-principal>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			case "/principals/alice/":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
  <D:response>
    <D:href>/principals/alice/</D:href>
    <D:propstat>
      <D:prop>
        <C:calendar-home-set><D:href>/calendars/alice/</D:href></C:calendar-home-set>
        <CA:addressbook-home-set><D:href>/addressbooks/alice/</D:href></CA:addressbook-home-set>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, "", "127.0.0.1:993", "alice", "secret")
		res, err := c.Discover(context.Background())
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		if res.CalendarHomeURL != "https://127.0.0.1/calendars/alice/" {
			t.Fatalf("CalendarHomeURL=%q", res.CalendarHomeURL)
		}
		if res.AddressBookHomeURL != "https://127.0.0.1/addressbooks/alice/" {
			t.Fatalf("AddressBookHomeURL=%q", res.AddressBookHomeURL)
		}
	})

	t.Run("cross-host redirect rejected without leaking basic auth", func(t *testing.T) {
		evilHit := false
		evilSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			evilHit = true
			w.WriteHeader(http.StatusOK)
		}))
		defer evilSrv.Close()

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/dav/":
				w.WriteHeader(http.StatusNotFound)
			case "/.well-known/caldav":
				w.Header().Set("Location", evilSrv.URL+"/caldav/")
				w.WriteHeader(http.StatusMovedPermanently)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, "", "127.0.0.1:993", "alice", "secret")
		_, err := c.Discover(context.Background())
		if err == nil {
			t.Fatalf("expected error on cross-host redirect")
		}
		if evilHit {
			t.Fatalf("client followed cross-host redirect")
		}
	})

	t.Run("explicit URL does not probe well-known on 404", func(t *testing.T) {
		wkHit := false
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/.well-known/") {
				wkHit = true
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, srv.URL+"/custom-dav/", "", "alice", "secret")
		_, err := c.Discover(context.Background())
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
		if wkHit {
			t.Fatalf("explicit URL should not probe .well-known")
		}
	})

	t.Run("http downgrade redirect on well-known rejected", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/dav/":
				w.WriteHeader(http.StatusNotFound)
			case "/.well-known/caldav":
				w.Header().Set("Location", "http://127.0.0.1/caldav/")
				w.WriteHeader(http.StatusMovedPermanently)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, "", "127.0.0.1:993", "alice", "secret")
		_, err := c.Discover(context.Background())
		if err == nil {
			t.Fatalf("expected error on http downgrade redirect")
		}
	})

	t.Run("401 returns ErrAuthFailed", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Basic realm="Zimbra"`)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, "", "127.0.0.1:993", "alice", "wrong")
		_, err := c.Discover(context.Background())
		if !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("expected ErrAuthFailed, got %v", err)
		}
	})

	t.Run("empty principal falls back to baseURL + escaped username", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/</D:href>
    <D:propstat><D:prop/><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, "", "127.0.0.1:993", "alice smith@example.com", "secret")
		res, err := c.Discover(context.Background())
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		want := "https://127.0.0.1/dav/alice%20smith@example.com/"
		if res.PrincipalURL != want || res.CalendarHomeURL != want || res.AddressBookHomeURL != want {
			t.Fatalf("unexpected fallback urls: %+v", res)
		}
	})
}

func TestEnsureCalendarUTF8CollisionAndIdempotentRetry(t *testing.T) {
	var mu sync.Mutex
	calendars := map[string]string{} // raw escaped path -> displayName
	mkcalCalls := []string{}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch r.Method {
		case "PROPFIND":
			w.WriteHeader(http.StatusMultiStatus)
			var b strings.Builder
			b.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">`)
			b.WriteString(`<D:response><D:href>/dav/u/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
			for path, dn := range calendars {
				b.WriteString(`<D:response><D:href>` + path + `</D:href><D:propstat><D:prop><D:displayname>` + dn + `</D:displayname><D:resourcetype><D:collection/><C:calendar/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
			}
			b.WriteString(`</D:multistatus>`)
			_, _ = io.WriteString(w, b.String())
		case "MKCALENDAR":
			escPath := r.URL.EscapedPath()
			mkcalCalls = append(mkcalCalls, escPath)
			if escPath == "/dav/u/Projeler/" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			bodyBytes, _ := io.ReadAll(r.Body)
			body := string(bodyBytes)
			dn := ""
			if start := strings.Index(body, "<D:displayname>"); start >= 0 {
				rest := body[start+len("<D:displayname>"):]
				if end := strings.Index(rest, "</D:displayname>"); end >= 0 {
					dn = rest[:end]
				}
			}
			calendars[escPath] = dn
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "u", "p")
	homeURL := srv.URL + "/dav/u/"

	// 1) UTF-8 name uses percent-encoded path, not ASCII slug
	col1, err := c.EnsureCalendar(context.Background(), homeURL, "Özel Takvim", false)
	if err != nil {
		t.Fatalf("EnsureCalendar UTF-8 failed: %v", err)
	}
	if !strings.HasSuffix(col1.Href, "/dav/u/%C3%96zel%20Takvim/") {
		t.Fatalf("expected percent-encoded UTF-8 href, got %q", col1.Href)
	}

	// 2) Collision 405 retries with "Projeler (Calendar)"
	col2, err := c.EnsureCalendar(context.Background(), homeURL, "Projeler", false)
	if err != nil {
		t.Fatalf("EnsureCalendar collision failed: %v", err)
	}
	if col2.DisplayName != "Projeler (Calendar)" {
		t.Fatalf("expected DisplayName 'Projeler (Calendar)', got %q", col2.DisplayName)
	}

	// 3) Second EnsureCalendar("Projeler") finds existing "Projeler (Calendar)" without MKCALENDAR
	callsBefore := len(mkcalCalls)
	col3, err := c.EnsureCalendar(context.Background(), homeURL, "Projeler", false)
	if err != nil {
		t.Fatalf("EnsureCalendar retry failed: %v", err)
	}
	if col3.Href != col2.Href {
		t.Fatalf("expected same href %q, got %q", col2.Href, col3.Href)
	}
	if len(mkcalCalls) != callsBefore {
		t.Fatalf("expected no additional MKCALENDAR calls, got %d new calls", len(mkcalCalls)-callsBefore)
	}
}

func TestEnsureAddressBookSuggestedMapsToEmailedContacts(t *testing.T) {
	t.Run("maps suggested to existing Emailed Contacts", func(t *testing.T) {
		mkcolCalled := false
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case "PROPFIND":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:CA="urn:ietf:params:xml:ns:carddav">
  <D:response>
    <D:href>/dav/u/Emailed%20Contacts/</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>Emailed Contacts</D:displayname>
        <D:resourcetype><D:collection/><CA:addressbook/></D:resourcetype>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			case "MKCOL":
				mkcolCalled = true
				w.WriteHeader(http.StatusCreated)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "u", "p")
		col, err := c.EnsureAddressBook(context.Background(), srv.URL+"/dav/u/", "Suggested Contacts", false, true)
		if err != nil {
			t.Fatalf("EnsureAddressBook failed: %v", err)
		}
		if mkcolCalled {
			t.Fatalf("MKCOL should not be called when Emailed Contacts exists")
		}
		if col.DisplayName != "Emailed Contacts" {
			t.Fatalf("expected Emailed Contacts, got %q", col.DisplayName)
		}
	})

	t.Run("creates MKCOL with addressbook resourcetype when missing", func(t *testing.T) {
		var mkcolBody string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case "PROPFIND":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"></D:multistatus>`)
			case "MKCOL":
				b, _ := io.ReadAll(r.Body)
				mkcolBody = string(b)
				w.WriteHeader(http.StatusCreated)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "u", "p")
		col, err := c.EnsureAddressBook(context.Background(), srv.URL+"/dav/u/", "Suggested Contacts", false, true)
		if err != nil {
			t.Fatalf("EnsureAddressBook failed: %v", err)
		}
		if !strings.Contains(mkcolBody, "<C:addressbook/>") {
			t.Fatalf("expected <C:addressbook/> in MKCOL body, got: %s", mkcolBody)
		}
		if col.DisplayName != "Suggested Contacts" || !col.IsAddressBook {
			t.Fatalf("unexpected collection: %+v", col)
		}
	})
}

func TestListUIDsAndPutIdempotency(t *testing.T) {
	t.Run("REPORT extracts folded UIDs and href hashes", func(t *testing.T) {
		uid := "urn:uuid:very-long-calendar-event-identifier-12345"
		hash := ResourceHash(uid)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "REPORT" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">
  <D:response>
    <D:href>/dav/u/cal/`+hash+`.ics</D:href>
    <D:propstat>
      <D:prop>
        <C:calendar-data>BEGIN:VCALENDAR&#13;&#10;BEGIN:VEVENT&#13;&#10;UID:urn:uuid:very-long-&#13;&#10; calendar-event-identifier-12345&#13;&#10;SUMMARY:Test &amp; Demo&#13;&#10;END:VEVENT&#13;&#10;END:VCALENDAR</C:calendar-data>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "u", "p")
		uids, err := c.ListCalendarUIDs(context.Background(), srv.URL+"/dav/u/cal/")
		if err != nil {
			t.Fatalf("ListCalendarUIDs failed: %v", err)
		}
		if _, ok := uids[uid]; !ok {
			t.Fatalf("expected unfolded UID %q in map: %+v", uid, uids)
		}
		if _, ok := uids[hash]; !ok {
			t.Fatalf("expected resource hash %q in map: %+v", hash, uids)
		}
	})

	t.Run("REPORT 501 falls back to PROPFIND href hashes", func(t *testing.T) {
		uid := "contact-uid-42"
		hash := ResourceHash(uid)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case "REPORT":
				w.WriteHeader(http.StatusNotImplemented)
			case "PROPFIND":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/u/contacts/</D:href>
    <D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/u/contacts/`+hash+`.vcf</D:href>
    <D:propstat><D:prop><D:getetag>"1"</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "u", "p")
		uids, err := c.ListContactUIDs(context.Background(), srv.URL+"/dav/u/contacts/")
		if err != nil {
			t.Fatalf("ListContactUIDs fallback failed: %v", err)
		}
		if _, ok := uids[hash]; !ok {
			t.Fatalf("expected hash %q in map: %+v", hash, uids)
		}
	})

	t.Run("PutCalendarEvent and PutContact If-None-Match and 412 idempotency", func(t *testing.T) {
		var seenPaths []string
		var seenIfNoneMatch []string
		callCount := 0
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPut {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			callCount++
			seenPaths = append(seenPaths, r.URL.Path)
			seenIfNoneMatch = append(seenIfNoneMatch, r.Header.Get("If-None-Match"))
			if callCount == 2 || callCount == 4 {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			w.WriteHeader(http.StatusCreated)
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "u", "p")

		created, err := c.PutCalendarEvent(context.Background(), srv.URL+"/dav/u/cal/", "evt-1", []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"))
		if err != nil || !created {
			t.Fatalf("PutCalendarEvent 1: created=%v err=%v", created, err)
		}
		created, err = c.PutCalendarEvent(context.Background(), srv.URL+"/dav/u/cal/", "evt-1", []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"))
		if err != nil || created {
			t.Fatalf("PutCalendarEvent 412: created=%v err=%v", created, err)
		}

		created, err = c.PutContact(context.Background(), srv.URL+"/dav/u/contacts/", "cnt-1", []byte("BEGIN:VCARD\r\nEND:VCARD\r\n"))
		if err != nil || !created {
			t.Fatalf("PutContact 1: created=%v err=%v", created, err)
		}
		created, err = c.PutContact(context.Background(), srv.URL+"/dav/u/contacts/", "cnt-1", []byte("BEGIN:VCARD\r\nEND:VCARD\r\n"))
		if err != nil || created {
			t.Fatalf("PutContact 412: created=%v err=%v", created, err)
		}

		wantCalPath := "/dav/u/cal/" + ResourceHash("evt-1") + ".ics"
		wantVCFPath := "/dav/u/contacts/" + ResourceHash("cnt-1") + ".vcf"
		if seenPaths[0] != wantCalPath || seenPaths[2] != wantVCFPath {
			t.Fatalf("unexpected paths: %v", seenPaths)
		}
		for i, hdr := range seenIfNoneMatch {
			if hdr != "*" {
				t.Fatalf("call %d missing If-None-Match: * (got %q)", i, hdr)
			}
		}
	})
}

func TestPutCalendarEventZimbraREST(t *testing.T) {
	var gotPath, gotQuery, gotCT string
	var gotUser, gotPass string
	var hasAuth bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotQuery = r.URL.RawQuery
		gotCT = r.Header.Get("Content-Type")
		gotUser, gotPass, hasAuth = r.BasicAuth()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "alice@example.com", "pw")
	if err := c.PutCalendarEventZimbraREST(context.Background(), "Özel Takvim", []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")); err != nil {
		t.Fatalf("PutCalendarEventZimbraREST failed: %v", err)
	}
	if gotPath != "/home/alice@example.com/%C3%96zel%20Takvim" {
		t.Fatalf("gotPath=%q", gotPath)
	}
	if gotQuery != "fmt=ics&resolve=skip" {
		t.Fatalf("gotQuery=%q", gotQuery)
	}
	if gotCT != "text/calendar; charset=utf-8" {
		t.Fatalf("gotCT=%q", gotCT)
	}
	if !hasAuth || gotUser != "alice@example.com" || gotPass != "pw" {
		t.Fatalf("missing basic auth")
	}

	if err := c.PutCalendarEventZimbraREST(context.Background(), "Work/Özel Takvim", []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")); err != nil {
		t.Fatalf("PutCalendarEventZimbraREST multi-segment failed: %v", err)
	}
	if gotPath != "/home/alice@example.com/Work/%C3%96zel%20Takvim" {
		t.Fatalf("multi-segment gotPath=%q", gotPath)
	}

	if err := c.PutCalendarEventZimbraREST(context.Background(), "../etc/passwd", []byte("x")); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for traversal, got %v", err)
	}
	if err := c.PutCalendarEventZimbraREST(context.Background(), "cal\x00", []byte("x")); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for control char, got %v", err)
	}
}

func TestTLSFailureAndCheckReachability(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	untrusted, err := NewClient(Config{
		BaseURL: srv.URL + "/dav/",
		Timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer untrusted.Close()

	if _, err := untrusted.CheckReachability(context.Background()); !errors.Is(err, ErrTLSFailed) {
		t.Fatalf("expected ErrTLSFailed for untrusted cert, got %v", err)
	}

	trusted := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "", "")
	dur, err := trusted.CheckReachability(context.Background())
	if err != nil {
		t.Fatalf("CheckReachability failed: %v", err)
	}
	if dur <= 0 {
		t.Fatalf("expected positive duration, got %v", dur)
	}
}

func TestDefaultCollectionsAndContactReportAndCollision(t *testing.T) {
	t.Run("default calendar and addressbook matching", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
  <D:response>
    <D:href>/dav/u/Calendar/</D:href>
    <D:propstat><D:prop><D:displayname>Takvim</D:displayname><D:resourcetype><D:collection/><C:calendar/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/u/Contacts/</D:href>
    <D:propstat><D:prop><D:displayname>Kişiler</D:displayname><D:resourcetype><D:collection/><CA:addressbook/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "u", "p")
		cal, err := c.EnsureCalendar(context.Background(), srv.URL+"/dav/u/", "Takvim", true)
		if err != nil || !strings.HasSuffix(cal.Href, "/dav/u/Calendar/") {
			t.Fatalf("default calendar match failed: col=%+v err=%v", cal, err)
		}
		ab, err := c.EnsureAddressBook(context.Background(), srv.URL+"/dav/u/", "Kişiler", true, false)
		if err != nil || !strings.HasSuffix(ab.Href, "/dav/u/Contacts/") {
			t.Fatalf("default addressbook match failed: col=%+v err=%v", ab, err)
		}
	})

	t.Run("addressbook 409 collision retries with Contacts suffix", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case "PROPFIND":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"></D:multistatus>`)
			case "MKCOL":
				if r.URL.Path == "/dav/u/VIP/" {
					w.WriteHeader(http.StatusConflict)
					return
				}
				w.WriteHeader(http.StatusCreated)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "u", "p")
		col, err := c.EnsureAddressBook(context.Background(), srv.URL+"/dav/u/", "VIP", false, false)
		if err != nil {
			t.Fatalf("EnsureAddressBook collision failed: %v", err)
		}
		if col.DisplayName != "VIP (Contacts)" {
			t.Fatalf("expected VIP (Contacts), got %q", col.DisplayName)
		}
	})

	t.Run("REPORT extracts folded vCard UID", func(t *testing.T) {
		uid := "vcard-uid-folded-99999"
		var sawPropFilterUID bool
		var sawEmptyFilter bool
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqBody, _ := io.ReadAll(r.Body)
			bodyStr := string(reqBody)
			if strings.Contains(bodyStr, `<C:prop-filter name="UID"/>`) {
				sawPropFilterUID = true
			}
			if strings.Contains(bodyStr, `<C:filter/>`) {
				sawEmptyFilter = true
			}
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav">
  <D:response>
    <D:href>/dav/u/contacts/item.vcf</D:href>
    <D:propstat>
      <D:prop>
        <C:address-data>BEGIN:VCARD&#13;&#10;VERSION:3.0&#13;&#10;UID:vcard-uid-&#13;&#10; folded-99999&#13;&#10;FN:Test&#13;&#10;END:VCARD</C:address-data>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "u", "p")
		uids, err := c.ListContactUIDs(context.Background(), srv.URL+"/dav/u/contacts/")
		if err != nil {
			t.Fatalf("ListContactUIDs failed: %v", err)
		}
		if !sawPropFilterUID || sawEmptyFilter {
			t.Fatalf("expected non-empty UID prop-filter in addressbook-query (propFilterUID=%v emptyFilter=%v)", sawPropFilterUID, sawEmptyFilter)
		}
		if _, ok := uids[uid]; !ok {
			t.Fatalf("expected %q in uids map: %+v", uid, uids)
		}
	})

	t.Run("REPORT 500 falls back to PROPFIND", func(t *testing.T) {
		calHash := ResourceHash("cal-uid-500")
		abHash := ResourceHash("ab-uid-500")
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case "REPORT":
				w.WriteHeader(http.StatusInternalServerError)
			case "PROPFIND":
				w.WriteHeader(http.StatusMultiStatus)
				if strings.Contains(r.URL.Path, "/cal/") {
					_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/u/cal/</D:href>
    <D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/u/cal/`+calHash+`.ics</D:href>
    <D:propstat><D:prop><D:getetag>"1"</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
					return
				}
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/u/contacts/</D:href>
    <D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/u/contacts/`+abHash+`.vcf</D:href>
    <D:propstat><D:prop><D:getetag>"1"</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "u", "p")
		calUIDs, err := c.ListCalendarUIDs(context.Background(), srv.URL+"/dav/u/cal/")
		if err != nil {
			t.Fatalf("ListCalendarUIDs 500 fallback failed: %v", err)
		}
		if _, ok := calUIDs[calHash]; !ok {
			t.Fatalf("expected calHash %q in map: %+v", calHash, calUIDs)
		}
		abUIDs, err := c.ListContactUIDs(context.Background(), srv.URL+"/dav/u/contacts/")
		if err != nil {
			t.Fatalf("ListContactUIDs 500 fallback failed: %v", err)
		}
		if _, ok := abUIDs[abHash]; !ok {
			t.Fatalf("expected abHash %q in map: %+v", abHash, abUIDs)
		}
	})
}

func TestListCalendarsFiltersVTODOOnly(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "supported-calendar-component-set") {
			t.Errorf("expected supported-calendar-component-set in PROPFIND body: %s", body)
			http.Error(w, "missing supported-calendar-component-set", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">
  <D:response>
    <D:href>/dav/u/Calendar/</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>Calendar</D:displayname>
        <D:resourcetype><D:collection/><C:calendar/></D:resourcetype>
        <C:supported-calendar-component-set><C:comp name="VEVENT"/></C:supported-calendar-component-set>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/u/Tasks/</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>Tasks</D:displayname>
        <D:resourcetype><D:collection/><C:calendar/></D:resourcetype>
        <C:supported-calendar-component-set><C:comp name="VTODO"/></C:supported-calendar-component-set>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/u/Legacy/</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>Legacy</D:displayname>
        <D:resourcetype><D:collection/><C:calendar/></D:resourcetype>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
	}))
	defer srv.Close()

	c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "u", "p")
	cols, err := c.ListCalendars(context.Background(), srv.URL+"/dav/u/")
	if err != nil {
		t.Fatalf("ListCalendars failed: %v", err)
	}
	if len(cols) != 2 {
		t.Fatalf("expected 2 calendars (Calendar + Legacy), got %d: %+v", len(cols), cols)
	}
	if cols[0].DisplayName != "Calendar" || cols[1].DisplayName != "Legacy" {
		t.Fatalf("unexpected calendars: %+v", cols)
	}
}

func TestWriteForbiddenReturnsErrForbidden(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" {
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"></D:multistatus>`)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "u", "p")

	if _, err := c.EnsureCalendar(context.Background(), srv.URL+"/dav/u/", "Team", false); !errors.Is(err, ErrForbidden) || errors.Is(err, ErrAuthFailed) {
		t.Fatalf("MKCALENDAR 403: expected ErrForbidden (not ErrAuthFailed), got %v", err)
	}
	if _, err := c.EnsureAddressBook(context.Background(), srv.URL+"/dav/u/", "Team", false, false); !errors.Is(err, ErrForbidden) || errors.Is(err, ErrAuthFailed) {
		t.Fatalf("MKCOL 403: expected ErrForbidden (not ErrAuthFailed), got %v", err)
	}
	if _, err := c.PutCalendarEvent(context.Background(), srv.URL+"/dav/u/cal/", "evt-1", []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")); !errors.Is(err, ErrForbidden) || errors.Is(err, ErrAuthFailed) {
		t.Fatalf("PutCalendarEvent 403: expected ErrForbidden (not ErrAuthFailed), got %v", err)
	}
	if _, err := c.PutContact(context.Background(), srv.URL+"/dav/u/contacts/", "cnt-1", []byte("BEGIN:VCARD\r\nEND:VCARD\r\n")); !errors.Is(err, ErrForbidden) || errors.Is(err, ErrAuthFailed) {
		t.Fatalf("PutContact 403: expected ErrForbidden (not ErrAuthFailed), got %v", err)
	}
	if err := c.PutCalendarEventZimbraREST(context.Background(), "Calendar", []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")); !errors.Is(err, ErrForbidden) || errors.Is(err, ErrAuthFailed) {
		t.Fatalf("PutCalendarEventZimbraREST 403: expected ErrForbidden (not ErrAuthFailed), got %v", err)
	}
}

func TestNextcloudWellKnownNotZimbraAndExplicitPort443AndNoRedundantProbes(t *testing.T) {
	t.Run("Nextcloud via .well-known sets IsZimbra=false and normalizes :443", func(t *testing.T) {
		carddavProbes := 0
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/dav/":
				// Also verify minor #7: 405 triggers .well-known
				w.WriteHeader(http.StatusMethodNotAllowed)
			case "/.well-known/caldav":
				w.Header().Set("Location", "https://127.0.0.1:443/remote.php/dav/")
				w.WriteHeader(http.StatusMovedPermanently)
			case "/.well-known/carddav":
				carddavProbes++
				w.WriteHeader(http.StatusNotFound)
			case "/remote.php/dav/":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>https://127.0.0.1:443/remote.php/dav/</D:href>
    <D:propstat>
      <D:prop>
        <D:current-user-principal><D:href>https://127.0.0.1:443/remote.php/dav/principals/users/u/</D:href></D:current-user-principal>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			case "/remote.php/dav/principals/users/u/":
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
  <D:response>
    <D:href>/remote.php/dav/principals/users/u/</D:href>
    <D:propstat>
      <D:prop>
        <C:calendar-home-set><D:href>https://127.0.0.1:443/remote.php/dav/calendars/u/</D:href></C:calendar-home-set>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, "", "127.0.0.1:993", "u", "p")
		res, err := c.Discover(context.Background())
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		if res.IsZimbra {
			t.Fatalf("expected IsZimbra=false for Nextcloud")
		}
		if res.CalendarHomeURL != "https://127.0.0.1:443/remote.php/dav/calendars/u/" {
			t.Fatalf("unexpected CalendarHomeURL=%q", res.CalendarHomeURL)
		}
		if res.AddressBookHomeURL != "" {
			t.Fatalf("expected empty AddressBookHomeURL instead of /dav/u/ fallback after .well-known, got %q", res.AddressBookHomeURL)
		}
		if carddavProbes != 1 {
			t.Fatalf("expected 1 carddav probe, got %d", carddavProbes)
		}
	})

	t.Run("does not probe .well-known/carddav twice when caldav returned 404", func(t *testing.T) {
		carddavProbes := 0
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/dav/", "/.well-known/caldav":
				w.WriteHeader(http.StatusNotFound)
			case "/.well-known/carddav":
				carddavProbes++
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>/.well-known/carddav</D:href><D:propstat><D:prop/><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		c := newTLSClientForTest(t, srv, "", "127.0.0.1:993", "u", "p")
		res, err := c.Discover(context.Background())
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		if carddavProbes != 1 {
			t.Fatalf("expected 1 carddav probe, got %d", carddavProbes)
		}
		if res.PrincipalURL != "" {
			t.Fatalf("expected empty principal after .well-known without /dav/ fallback, got %q", res.PrincipalURL)
		}
	})
}

func TestOversizedReportFallbackAndCrossOriginSkip(t *testing.T) {
	origMax := maxDAVResponseBytes
	maxDAVResponseBytes = 400
	defer func() { maxDAVResponseBytes = origMax }()

	calHash := ResourceHash("evt-oversized-1")
	abHash := ResourceHash("cnt-oversized-1")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "REPORT":
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, strings.Repeat("A", 500))
		case "PROPFIND":
			w.WriteHeader(http.StatusMultiStatus)
			if strings.Contains(r.URL.Path, "/contacts/") {
				_, _ = io.WriteString(w, `<D:multistatus xmlns:D="DAV:"><D:response><D:href>https://evil.example.com/y.vcf</D:href></D:response><D:response><D:href>/dav/u/contacts/`+abHash+`.vcf</D:href></D:response></D:multistatus>`)
				return
			}
			_, _ = io.WriteString(w, `<D:multistatus xmlns:D="DAV:"><D:response><D:href>https://evil.example.com/x.ics</D:href></D:response><D:response><D:href>/dav/u/cal/`+calHash+`.ics</D:href></D:response></D:multistatus>`)
		}
	}))
	defer srv.Close()

	c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "u", "p")
	calUIDs, err := c.ListCalendarUIDs(context.Background(), srv.URL+"/dav/u/cal/")
	if err != nil {
		t.Fatalf("ListCalendarUIDs oversized fallback failed: %v", err)
	}
	if _, ok := calUIDs[calHash]; !ok {
		t.Fatalf("expected hash %q from PROPFIND fallback: %+v", calHash, calUIDs)
	}
	if _, bad := calUIDs["x"]; bad {
		t.Fatalf("cross-origin href should have been skipped")
	}

	abUIDs, err := c.ListContactUIDs(context.Background(), srv.URL+"/dav/u/contacts/")
	if err != nil {
		t.Fatalf("ListContactUIDs oversized fallback failed: %v", err)
	}
	if _, ok := abUIDs[abHash]; !ok {
		t.Fatalf("expected hash %q from PROPFIND fallback: %+v", abHash, abUIDs)
	}
	if _, bad := abUIDs["y"]; bad {
		t.Fatalf("cross-origin href should have been skipped")
	}
}

func TestPerRequestTimeoutClassifiedAsConnectionFailed(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	c, err := NewClient(Config{
		BaseURL:  srv.URL + "/dav/",
		Username: "u",
		Password: "p",
		RootCAs:  pool,
		Timeout:  40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer c.Close()

	_, err = c.CheckReachability(context.Background())
	if !errors.Is(err, ErrConnectionFailed) {
		t.Fatalf("expected ErrConnectionFailed on http.Client timeout, got %v", err)
	}
	if strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("timeout error leaked request URL: %v", err)
	}
}

func TestCheckReachabilityExplicit404ReturnsErrNotFound(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := newTLSClientForTest(t, srv, srv.URL+"/dav/", "", "", "")
	if _, err := c.CheckReachability(context.Background()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestZimbraCollectionPath(t *testing.T) {
	cases := []struct {
		name    string
		homeURL string
		colHref string
		want    string
	}{
		{
			name:    "default Calendar",
			homeURL: "https://mail.example.com/dav/user%40ex.com/",
			colHref: "/dav/user%40ex.com/Calendar/",
			want:    "Calendar",
		},
		{
			name:    "percent-encoded UTF-8",
			homeURL: "https://mail.example.com/dav/user%40ex.com/",
			colHref: "/dav/user%40ex.com/%C3%96zel%20Takvim/",
			want:    "Özel Takvim",
		},
		{
			name:    "absolute URL colHref with multi-segment",
			homeURL: "https://mail.example.com/dav/user%40ex.com/",
			colHref: "https://mail.example.com/dav/user%40ex.com/Work/Team%20Cal/",
			want:    "Work/Team Cal",
		},
		{
			name:    "empty fallback",
			homeURL: "https://mail.example.com/dav/user%40ex.com/",
			colHref: "",
			want:    "Calendar",
		},
		{
			name:    "same as homeURL fallback",
			homeURL: "https://mail.example.com/dav/user%40ex.com/",
			colHref: "/dav/user%40ex.com/",
			want:    "Calendar",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ZimbraCollectionPath(tc.homeURL, tc.colHref); got != tc.want {
				t.Fatalf("ZimbraCollectionPath(%q, %q) = %q, want %q", tc.homeURL, tc.colHref, got, tc.want)
			}
		})
	}
}
