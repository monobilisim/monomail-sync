package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"imap-sync/config"
	"imap-sync/internal/crypto"
	"imap-sync/internal/i18n"
	"imap-sync/internal/imap"
	"imap-sync/internal/model"
	"imap-sync/internal/store"
	"imap-sync/internal/syncer"

	"github.com/gin-gonic/gin"
)

type fakeValidator struct {
	mu           sync.Mutex
	calls        int
	failAccounts map[string]error
	maxInFlight  int32
	curInFlight  int32
}

func (f *fakeValidator) TestReachability(_ context.Context, host string, port int, tlsMode model.TLSMode, _ bool) imap.ReachabilityResult {
	return imap.ReachabilityResult{
		Reachable: host != "unreachable.local",
		Host:      host,
		Port:      port,
		TLSMode:   string(tlsMode),
		LatencyMs: 3,
	}
}

func (f *fakeValidator) ValidateCredentials(_ context.Context, ep imap.Endpoint) error {
	cur := atomic.AddInt32(&f.curInFlight, 1)
	defer atomic.AddInt32(&f.curInFlight, -1)
	for {
		prev := atomic.LoadInt32(&f.maxInFlight)
		if cur <= prev || atomic.CompareAndSwapInt32(&f.maxInFlight, prev, cur) {
			break
		}
	}

	f.mu.Lock()
	f.calls++
	err := f.failAccounts[ep.Account]
	f.mu.Unlock()
	time.Sleep(15 * time.Millisecond)
	return err
}

func (f *fakeValidator) GetMailboxStats(_ context.Context, ep imap.Endpoint) (*model.MailboxStats, error) {
	return &model.MailboxStats{
		Mailboxes: []model.FolderStat{
			{Name: "INBOX", Messages: 12, Size: 2048, SizeMB: 0.01},
		},
		TotalMessages: 12,
		TotalSize:     2048,
		TotalSizeMB:   0.01,
	}, nil
}

func (f *fakeValidator) CompareFolders(ctx context.Context, source, dest imap.Endpoint) (*imap.CompareResult, error) {
	s, _ := f.GetMailboxStats(ctx, source)
	d, _ := f.GetMailboxStats(ctx, dest)
	return &imap.CompareResult{
		Source:      s,
		Destination: d,
		Folders: []model.FolderComparison{
			{
				Folder:         "INBOX",
				SourceMessages: 12,
				SourceSize:     2048,
				SourceSizeMB:   0.01,
				DestMessages:   12,
				DestSize:       2048,
				DestSizeMB:     0.01,
				DiffMessages:   0,
			},
		},
	}, nil
}

type fakeSyncRunner struct {
	blockCh chan struct{}
	started chan int64
}

func (r *fakeSyncRunner) Run(ctx context.Context, task model.Task, logBasename string, onProgress func(model.TaskProgress)) syncer.SyncResult {
	if r.started != nil {
		select {
		case r.started <- task.ID:
		default:
		}
	}
	parser := syncer.NewProgressParser(task.ID, "en")
	if onProgress != nil {
		onProgress(parser.Progress())
	}
	if r.blockCh != nil {
		select {
		case <-r.blockCh:
		case <-ctx.Done():
			p := parser.MarkCancelled("cancelled")
			if onProgress != nil {
				onProgress(p)
			}
			return syncer.SyncResult{
				Status:  model.TaskStatusCancelled,
				Phase:   model.TaskPhaseCancelled,
				LogFile: logBasename,
				Steps:   p.Steps,
			}
		}
	}
	p := parser.MarkCompleted()
	if onProgress != nil {
		onProgress(p)
	}
	return syncer.SyncResult{
		Status:         model.TaskStatusDone,
		Phase:          model.TaskPhaseCompleted,
		MessagesCopied: 5,
		LogFile:        logBasename,
		Steps:          p.Steps,
	}
}

func testTemplateFS() fstest.MapFS {
	return fstest.MapFS{
		"login.html":   &fstest.MapFile{Data: []byte(`<!doctype html><html><head><meta name="csrf-token" content="{{.CSRFToken}}"></head><body><h1>LOGIN</h1><p>{{.Error}}</p><form method="post" action="/auth/login"><input type="hidden" name="csrf_token" value="{{.CSRFToken}}"></form></body></html>`)},
		"index.html":   &fstest.MapFile{Data: []byte(`<!doctype html><html><head><meta name="csrf-token" content="{{.CSRFToken}}"></head><body><h1>INDEX {{.Lang}}</h1><div>{{if .ActiveDomain}}{{.ActiveDomain.Name}}{{end}}</div></body></html>`)},
		"domains.html": &fstest.MapFile{Data: []byte(`<!doctype html><html><head><meta name="csrf-token" content="{{.CSRFToken}}"></head><body><h1>DOMAINS</h1></body></html>`)},
		"admin.html":   &fstest.MapFile{Data: []byte(`<!doctype html><html><head><meta name="csrf-token" content="{{.CSRFToken}}"></head><body><h1>ADMIN {{.Username}}</h1></body></html>`)},
	}
}

func testStaticFS() fstest.MapFS {
	return fstest.MapFS{
		"css/app.css": &fstest.MapFile{Data: []byte(`body { margin: 0; }`)},
		"js/app.js":   &fstest.MapFile{Data: []byte(`console.log("ok");`)},
	}
}

type testEnv struct {
	router    *gin.Engine
	store     *store.Store
	manager   *syncer.Manager
	validator *fakeValidator
	logDir    string
}

func setupTestEnv(t *testing.T, rlCfg config.RateLimitConfig, trustedProxies []string, runner syncer.SyncRunner) *testEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	t.Setenv(crypto.EncryptionKeyEnv, "0123456789abcdef0123456789abcdef")
	config.Conf = config.Config{
		Language: "en",
		Port:     "8000",
		DatabaseInfo: config.DatabaseConfig{
			AdminName:    "admin",
			AdminPass:    "SecretPass123!",
			DatabasePath: filepath.Join(t.TempDir(), "test.db"),
		},
		SourceAndDestination: config.SourceAndDestinationConfig{
			SourceServer:      "imap.old.com",
			SourceMail:        "@old.com",
			DestinationServer: "imap.new.com",
			DestinationMail:   "@new.com",
		},
		RateLimit: rlCfg,
	}

	st, err := store.Open(config.Conf.DatabaseInfo.DatabasePath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	logDir := t.TempDir()
	val := &fakeValidator{failAccounts: map[string]error{}}

	var mgr *syncer.Manager
	if runner != nil {
		mgr = syncer.NewManager(st, runner, 2, logDir, syncer.WithLanguage("en"))
		mgr.Start()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = mgr.Shutdown(ctx)
		})
	}

	r, err := NewRouter(Options{
		TemplateFS:     testTemplateFS(),
		StaticFS:       testStaticFS(),
		Favicon:        []byte("ico"),
		Store:          st,
		Manager:        mgr,
		Validator:      val,
		LogDir:         logDir,
		TrustedProxies: trustedProxies,
		RateLimit:      rlCfg,
		Version:        "2.0.0-test",
	})
	if err != nil {
		t.Fatalf("new router: %v", err)
	}

	return &testEnv{
		router:    r,
		store:     st,
		manager:   mgr,
		validator: val,
		logDir:    logDir,
	}
}

var reCSRFMeta = regexp.MustCompile(`<meta name="csrf-token" content="([^"]+)"`)

func extractMetaCSRF(body string) string {
	m := reCSRFMeta.FindStringSubmatch(body)
	if len(m) > 1 {
		return m[1]
	}
	return ""
}

func performLogin(t *testing.T, router *gin.Engine, username, password string) ([]*http.Cookie, string) {
	t.Helper()
	w1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodGet, "/login", nil)
	router.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("GET /login status = %d", w1.Code)
	}
	loginCSRF := extractMetaCSRF(w1.Body.String())
	if loginCSRF == "" {
		t.Fatal("missing CSRF token on /login")
	}

	form := url.Values{}
	form.Set("username", username)
	form.Set("password", password)
	form.Set("csrf_token", loginCSRF)

	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(form.Encode()))
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req2.RemoteAddr = "127.0.0.1:12345"
	for _, c := range w1.Result().Cookies() {
		req2.AddCookie(c)
	}
	router.ServeHTTP(w2, req2)
	if w2.Code != http.StatusSeeOther {
		t.Fatalf("POST /auth/login status = %d, body = %s", w2.Code, w2.Body.String())
	}

	cookies := w2.Result().Cookies()
	w3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range cookies {
		req3.AddCookie(c)
	}
	router.ServeHTTP(w3, req3)
	if w3.Code != http.StatusOK {
		t.Fatalf("GET / after login status = %d", w3.Code)
	}
	sessCSRF := extractMetaCSRF(w3.Body.String())
	if sessCSRF == "" {
		t.Fatal("missing session CSRF token on /")
	}
	return cookies, sessCSRF
}

func doJSONReq(router *gin.Engine, method, path string, body any, cookies []*http.Cookie, csrf string) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		reader = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, reader)
	req.RemoteAddr = "127.0.0.1:22222"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestUnauthenticatedAndSecurityHeaders(t *testing.T) {
	env := setupTestEnv(t, config.RateLimitConfig{}, nil, nil)

	// Health check is public
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /health = %d", w.Code)
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header: %v", w.Header())
	}
	if w.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing X-Frame-Options: %v", w.Header())
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("missing CSP header: %v", w.Header())
	}

	// HTML pages redirect 303 to /login
	for _, p := range []string{"/", "/domains", "/admin"} {
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
			t.Fatalf("GET %s expected 303 -> /login, got %d (%s)", p, w.Code, w.Header().Get("Location"))
		}
	}

	// API routes return 401
	for _, p := range []string{"/api/tasks", "/api/domains", "/api/stats", "/api/sessions", "/api/audit", "/api/system", "/api/events"} {
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s expected 401, got %d", p, w.Code)
		}
	}

	// Static files served cleanly
	wStatic := httptest.NewRecorder()
	env.router.ServeHTTP(wStatic, httptest.NewRequest(http.MethodGet, "/static/css/app.css", nil))
	if wStatic.Code != http.StatusOK {
		t.Fatalf("GET /static/css/app.css = %d", wStatic.Code)
	}
}

func TestRateLimitingProxyTrustAndGenericLoginError(t *testing.T) {
	env := setupTestEnv(t, config.RateLimitConfig{
		LoginMaxPerIP:      5,
		LoginMaxPerAccount: 3,
		WindowMinutes:      5,
	}, nil, nil)

	// Fetch /login CSRF cookie
	w0 := httptest.NewRecorder()
	env.router.ServeHTTP(w0, httptest.NewRequest(http.MethodGet, "/login", nil))
	csrfTok := extractMetaCSRF(w0.Body.String())
	loginCookies := w0.Result().Cookies()

	tryLogin := func(user, pass, spoofedXFF string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		payload, _ := json.Marshal(map[string]string{
			"username": user,
			"password": pass,
		})
		req := httptest.NewRequest(http.MethodPost, "/auth/login", bytes.NewReader(payload))
		req.RemoteAddr = "10.0.0.50:5555"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-CSRF-Token", csrfTok)
		if spoofedXFF != "" {
			req.Header.Set("X-Forwarded-For", spoofedXFF)
		}
		for _, c := range loginCookies {
			req.AddCookie(c)
		}
		env.router.ServeHTTP(w, req)
		return w
	}

	// Generic login errors must match for non-existent user vs wrong password
	rUnknown := tryLogin("nonexistent", "wrong", "1.1.1.1")
	rWrongPass := tryLogin("admin", "wrong", "2.2.2.2")
	if rUnknown.Code != http.StatusUnauthorized || rWrongPass.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid logins, got %d / %d", rUnknown.Code, rWrongPass.Code)
	}
	if rUnknown.Body.String() != rWrongPass.Body.String() {
		t.Fatalf("user enumeration leak: %s vs %s", rUnknown.Body.String(), rWrongPass.Body.String())
	}

	// Trigger per-(IP, account) limit (3 attempts for "alice", spoofing XFF every time)
	for i := 0; i < 3; i++ {
		resp := tryLogin("alice", "bad", "9.9.9."+string(rune('1'+i)))
		if resp.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d expected 401, got %d", i+1, resp.Code)
		}
	}
	// 4th attempt for alice must be 429 even with new spoofed X-Forwarded-For (TrustedProxies=nil)
	r429Acc := tryLogin("alice", "bad", "8.8.8.8")
	if r429Acc.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on per-(IP, account) limit, got %d", r429Acc.Code)
	}

	// Total IP attempts so far = 5 (nonexistent, admin, alice x3), so next attempt from same IP for another user hits per-IP limit (5)
	r429IP := tryLogin("bob", "bad", "7.7.7.7")
	if r429IP.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on per-IP limit, got %d", r429IP.Code)
	}
}

func TestSessionFixationRotationRevocationPasswordChangeAndCSRF(t *testing.T) {
	env := setupTestEnv(t, config.RateLimitConfig{}, nil, nil)

	// Session fixation check: pre-existing bogus mms_session cookie must not be reused
	wGet := httptest.NewRecorder()
	env.router.ServeHTTP(wGet, httptest.NewRequest(http.MethodGet, "/login", nil))
	loginCSRF := extractMetaCSRF(wGet.Body.String())
	var csrfCookie *http.Cookie
	for _, c := range wGet.Result().Cookies() {
		if c.Name == csrfCookieName {
			csrfCookie = c
		}
	}

	payload, _ := json.Marshal(map[string]string{
		"username": "admin",
		"password": "SecretPass123!",
	})
	reqLogin := httptest.NewRequest(http.MethodPost, "/auth/login", bytes.NewReader(payload))
	reqLogin.RemoteAddr = "127.0.0.1:9000"
	reqLogin.Header.Set("Content-Type", "application/json")
	reqLogin.Header.Set("Accept", "application/json")
	reqLogin.Header.Set("X-CSRF-Token", loginCSRF)
	reqLogin.AddCookie(csrfCookie)
	reqLogin.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "attacker-fixed-token"})
	wLogin := httptest.NewRecorder()
	env.router.ServeHTTP(wLogin, reqLogin)
	if wLogin.Code != http.StatusOK {
		t.Fatalf("JSON login failed: %d %s", wLogin.Code, wLogin.Body.String())
	}

	var sess1Cookie *http.Cookie
	for _, c := range wLogin.Result().Cookies() {
		if c.Name == sessionCookieName {
			sess1Cookie = c
		}
	}
	if sess1Cookie == nil || sess1Cookie.Value == "attacker-fixed-token" {
		t.Fatalf("expected fresh session cookie, got %+v", sess1Cookie)
	}
	if !sess1Cookie.HttpOnly || sess1Cookie.SameSite != http.SameSiteLaxMode || sess1Cookie.Secure {
		t.Fatalf("unexpected cookie attributes: %+v", sess1Cookie)
	}

	// Second login session
	cookies2, csrf2 := performLogin(t, env.router, "admin", "SecretPass123!")

	// CSRF rejection (403)
	wNoCSRF := doJSONReq(env.router, http.MethodPost, "/auth/password", map[string]string{
		"current_password": "SecretPass123!",
		"new_password":     "NewStrongPass456!",
	}, cookies2, "wrong-csrf")
	if wNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on bad CSRF, got %d", wNoCSRF.Code)
	}

	// Short password rejected (400)
	wShort := doJSONReq(env.router, http.MethodPost, "/auth/password", map[string]string{
		"current_password": "SecretPass123!",
		"new_password":     "short",
	}, cookies2, csrf2)
	if wShort.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on short password, got %d", wShort.Code)
	}

	// >72 byte password rejected (400)
	wLong := doJSONReq(env.router, http.MethodPost, "/auth/password", map[string]string{
		"current_password": "SecretPass123!",
		"new_password":     strings.Repeat("a", 73),
	}, cookies2, csrf2)
	if wLong.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on >72B password, got %d", wLong.Code)
	}

	// Valid password change rotates session 2 and revokes session 1
	wChg := doJSONReq(env.router, http.MethodPost, "/auth/password", map[string]string{
		"current_password": "SecretPass123!",
		"new_password":     "NewStrongPass456!",
		"confirm_password": "NewStrongPass456!",
	}, cookies2, csrf2)
	if wChg.Code != http.StatusOK {
		t.Fatalf("password change failed: %d %s", wChg.Code, wChg.Body.String())
	}

	var chgResp struct {
		OK        bool   `json:"ok"`
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.Unmarshal(wChg.Body.Bytes(), &chgResp)
	if !chgResp.OK || chgResp.CSRFToken == "" || chgResp.CSRFToken == csrf2 {
		t.Fatalf("expected rotated CSRF token, got %+v", chgResp)
	}

	// Old session 1 must now be rejected (401)
	wOld1 := doJSONReq(env.router, http.MethodGet, "/api/sessions", nil, []*http.Cookie{sess1Cookie}, "")
	if wOld1.Code != http.StatusUnauthorized {
		t.Fatalf("expected revoked session 1 to return 401, got %d", wOld1.Code)
	}

	// Old session 2 token must also be rejected because session 2 rotated
	wOld2 := doJSONReq(env.router, http.MethodGet, "/api/sessions", nil, cookies2, "")
	if wOld2.Code != http.StatusUnauthorized {
		t.Fatalf("expected pre-rotation session 2 token to return 401, got %d", wOld2.Code)
	}

	// New rotated cookie works and lists current session
	rotatedCookies := wChg.Result().Cookies()
	wSess := doJSONReq(env.router, http.MethodGet, "/api/sessions", nil, rotatedCookies, "")
	if wSess.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions with rotated cookie failed: %d", wSess.Code)
	}
	var sessList struct {
		Sessions []model.SessionInfo `json:"sessions"`
	}
	_ = json.Unmarshal(wSess.Body.Bytes(), &sessList)
	if len(sessList.Sessions) != 1 || !sessList.Sessions[0].IsCurrent {
		t.Fatalf("expected 1 current session, got %+v", sessList.Sessions)
	}

	// Logout revokes current session
	wOut := doJSONReq(env.router, http.MethodPost, "/auth/logout", nil, rotatedCookies, chgResp.CSRFToken)
	if wOut.Code != http.StatusOK {
		t.Fatalf("POST /auth/logout = %d", wOut.Code)
	}
	wAfterOut := doJSONReq(env.router, http.MethodGet, "/api/sessions", nil, rotatedCookies, "")
	if wAfterOut.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", wAfterOut.Code)
	}

	// Terminate session via API
	cookiesA, _ := performLogin(t, env.router, "admin", "NewStrongPass456!")
	cookiesB, csrfB := performLogin(t, env.router, "admin", "NewStrongPass456!")
	wListB := doJSONReq(env.router, http.MethodGet, "/api/sessions", nil, cookiesB, "")
	_ = json.Unmarshal(wListB.Body.Bytes(), &sessList)
	var otherID int64
	for _, si := range sessList.Sessions {
		if !si.IsCurrent {
			otherID = si.ID
		}
	}
	if otherID == 0 {
		t.Fatal("expected other session ID")
	}
	wTerm := doJSONReq(env.router, http.MethodPost, "/api/sessions/"+formatInt(int(otherID))+"/terminate", nil, cookiesB, csrfB)
	if wTerm.Code != http.StatusOK {
		t.Fatalf("terminate session = %d", wTerm.Code)
	}
	wCheckA := doJSONReq(env.router, http.MethodGet, "/api/stats", nil, cookiesA, "")
	if wCheckA.Code != http.StatusUnauthorized {
		t.Fatalf("terminated session A should get 401, got %d", wCheckA.Code)
	}
}

func TestLanguageAndI18n(t *testing.T) {
	env := setupTestEnv(t, config.RateLimitConfig{}, nil, nil)

	w0 := httptest.NewRecorder()
	env.router.ServeHTTP(w0, httptest.NewRequest(http.MethodGet, "/login", nil))
	csrfTok := extractMetaCSRF(w0.Body.String())

	// Switch to Turkish on /login using double-submit CSRF cookie
	wLang := doJSONReq(env.router, http.MethodPost, "/api/language", map[string]string{"lang": "tr"}, w0.Result().Cookies(), csrfTok)
	if wLang.Code != http.StatusOK {
		t.Fatalf("POST /api/language = %d %s", wLang.Code, wLang.Body.String())
	}

	// Verify /api/i18n reflects cookie
	reqI18n := httptest.NewRequest(http.MethodGet, "/api/i18n", nil)
	for _, c := range wLang.Result().Cookies() {
		reqI18n.AddCookie(c)
	}
	wI18n := httptest.NewRecorder()
	env.router.ServeHTTP(wI18n, reqI18n)
	if wI18n.Code != http.StatusOK {
		t.Fatalf("GET /api/i18n = %d", wI18n.Code)
	}
	if !strings.Contains(wI18n.Body.String(), "Taşıma Merkezi") {
		t.Fatalf("expected Turkish translations in /api/i18n, got %s", wI18n.Body.String())
	}
}

func TestDomainsCRUDGuardsAndTestEndpoint(t *testing.T) {
	env := setupTestEnv(t, config.RateLimitConfig{}, nil, nil)
	cookies, csrf := performLogin(t, env.router, "admin", "SecretPass123!")

	// Default domain cannot be deleted (409 last domain)
	wList := doJSONReq(env.router, http.MethodGet, "/api/domains", nil, cookies, "")
	var listResp struct {
		Domains        []model.Domain `json:"domains"`
		ActiveDomainID int64          `json:"active_domain_id"`
	}
	_ = json.Unmarshal(wList.Body.Bytes(), &listResp)
	if len(listResp.Domains) != 1 {
		t.Fatalf("expected 1 seeded domain, got %d", len(listResp.Domains))
	}
	firstID := listResp.Domains[0].ID

	wDelLast := doJSONReq(env.router, http.MethodDelete, "/api/domains/"+formatInt(int(firstID)), nil, cookies, csrf)
	if wDelLast.Code != http.StatusConflict {
		t.Fatalf("expected 409 deleting last domain, got %d", wDelLast.Code)
	}

	// Create second domain
	wCreate := doJSONReq(env.router, http.MethodPost, "/api/domains", map[string]any{
		"name":                 "beta.org",
		"display_name":         "Beta Migration",
		"source_server":        "imap.beta-old.org",
		"source_port":          993,
		"source_tls_mode":      "tls",
		"source_domain_suffix": "@beta-old.org",
		"dest_server":          "imap.beta-new.org",
		"dest_port":            143,
		"dest_tls_mode":        "starttls",
		"dest_domain_suffix":   "@beta.org",
	}, cookies, csrf)
	if wCreate.Code != http.StatusCreated {
		t.Fatalf("POST /api/domains = %d %s", wCreate.Code, wCreate.Body.String())
	}
	var createResp struct {
		Domain model.Domain `json:"domain"`
	}
	_ = json.Unmarshal(wCreate.Body.Bytes(), &createResp)
	secondID := createResp.Domain.ID

	// Test reachability endpoint
	wTest := doJSONReq(env.router, http.MethodPost, "/api/domains/"+formatInt(int(secondID))+"/test", nil, cookies, csrf)
	if wTest.Code != http.StatusOK || !strings.Contains(wTest.Body.String(), `"ok":true`) {
		t.Fatalf("POST /api/domains/:id/test = %d %s", wTest.Code, wTest.Body.String())
	}

	// Activate second domain
	wAct := doJSONReq(env.router, http.MethodPost, "/api/domains/"+formatInt(int(secondID))+"/activate", nil, cookies, csrf)
	if wAct.Code != http.StatusOK {
		t.Fatalf("activate domain = %d", wAct.Code)
	}

	// Enqueue a pending task on second domain -> deleting second domain must return 409
	wTask := doJSONReq(env.router, http.MethodPost, "/api/tasks", map[string]any{
		"domain_id":            secondID,
		"source_account":       "ali",
		"source_password":      "srcpass",
		"destination_account":  "ali@custom.org",
		"destination_password": "dstpass",
	}, cookies, csrf)
	if wTask.Code != http.StatusCreated {
		t.Fatalf("POST /api/tasks = %d %s", wTask.Code, wTask.Body.String())
	}
	var taskResp struct {
		Task model.Task `json:"task"`
	}
	_ = json.Unmarshal(wTask.Body.Bytes(), &taskResp)
	if taskResp.Task.SourceAccount != "ali@beta-old.org" {
		t.Fatalf("expected suffix normalization ali@beta-old.org, got %q", taskResp.Task.SourceAccount)
	}
	if taskResp.Task.DestinationAccount != "ali@custom.org" {
		t.Fatalf("expected no double append on ali@custom.org, got %q", taskResp.Task.DestinationAccount)
	}

	wDelActiveTasks := doJSONReq(env.router, http.MethodDelete, "/api/domains/"+formatInt(int(secondID)), nil, cookies, csrf)
	if wDelActiveTasks.Code != http.StatusConflict {
		t.Fatalf("expected 409 deleting domain with pending task, got %d", wDelActiveTasks.Code)
	}

	// Delete pending task, then delete active second domain -> must auto-activate first domain
	wDelTask := doJSONReq(env.router, http.MethodDelete, "/api/tasks/"+formatInt(int(taskResp.Task.ID)), nil, cookies, csrf)
	if wDelTask.Code != http.StatusOK {
		t.Fatalf("delete pending task = %d", wDelTask.Code)
	}
	wDelSecond := doJSONReq(env.router, http.MethodDelete, "/api/domains/"+formatInt(int(secondID)), nil, cookies, csrf)
	if wDelSecond.Code != http.StatusOK {
		t.Fatalf("delete second domain = %d %s", wDelSecond.Code, wDelSecond.Body.String())
	}
	active, err := env.store.GetActiveDomain(context.Background())
	if err != nil || active.ID != firstID {
		t.Fatalf("expected first domain %d to be auto-activated, got %+v (%v)", firstID, active, err)
	}
}

func TestBulkPreviewValidateStartBulkActionsAndLogTraversal(t *testing.T) {
	runner := &fakeSyncRunner{
		blockCh: make(chan struct{}),
		started: make(chan int64, 10),
	}
	env := setupTestEnv(t, config.RateLimitConfig{}, nil, runner)
	cookies, csrf := performLogin(t, env.router, "admin", "SecretPass123!")

	// /api/stats must never return NaN when 0 finished tasks
	wStats := doJSONReq(env.router, http.MethodGet, "/api/stats", nil, cookies, "")
	if wStats.Code != http.StatusOK || strings.Contains(wStats.Body.String(), "NaN") {
		t.Fatalf("unexpected /api/stats response: %d %s", wStats.Code, wStats.Body.String())
	}

	// Bulk preview: suffix normalization without double append, never exposes passwords
	previewCSV := "ali,SecretOne1,ali@custom.com,SecretTwo2\nburak:Pass3:burak:Pass4\nbadline\nali,DupPass,ali2,Pass5\n"
	wPrev := doJSONReq(env.router, http.MethodPost, "/api/bulk/preview", map[string]any{
		"accounts": previewCSV,
	}, cookies, csrf)
	if wPrev.Code != http.StatusOK {
		t.Fatalf("POST /api/bulk/preview = %d %s", wPrev.Code, wPrev.Body.String())
	}
	prevBody := wPrev.Body.String()
	if strings.Contains(prevBody, "SecretOne1") || strings.Contains(prevBody, "Pass3") {
		t.Fatal("password leaked in bulk preview response")
	}
	var prevResp struct {
		Rows         []model.BulkPreviewRow `json:"rows"`
		ValidCount   int                    `json:"valid_count"`
		InvalidCount int                    `json:"invalid_count"`
	}
	_ = json.Unmarshal(wPrev.Body.Bytes(), &prevResp)
	if prevResp.ValidCount != 3 || prevResp.InvalidCount != 1 {
		t.Fatalf("expected 3 valid and 1 invalid preview rows, got %+v", prevResp)
	}
	if prevResp.Rows[0].SourceAccount != "ali@old.com" || prevResp.Rows[0].DestinationAccount != "ali@custom.com" {
		t.Fatalf("unexpected normalized accounts in preview: %+v", prevResp.Rows[0])
	}
	if len(prevResp.Rows[3].Warnings) == 0 {
		t.Fatalf("expected duplicate warning on row 4, got %+v", prevResp.Rows[3])
	}

	// Bulk validate bounded concurrency
	env.validator.failAccounts["bad@old.com"] = errors.New("bad auth")
	wVal := doJSONReq(env.router, http.MethodPost, "/api/bulk/validate", map[string]any{
		"accounts": "u1,p1,u1,p1\nbad,p2,bad,p2\n",
	}, cookies, csrf)
	if wVal.Code != http.StatusOK {
		t.Fatalf("POST /api/bulk/validate = %d %s", wVal.Code, wVal.Body.String())
	}
	if !strings.Contains(wVal.Body.String(), `"valid":true`) || !strings.Contains(wVal.Body.String(), `"valid":false`) {
		t.Fatalf("unexpected validate response: %s", wVal.Body.String())
	}

	// Start bulk job with 2 tasks (manager has 2 workers, runner blocks on blockCh so both become In Progress)
	wStart := doJSONReq(env.router, http.MethodPost, "/api/bulk", map[string]any{
		"name":     "Finance Batch",
		"accounts": "u1,p1,u1,p1\nu2,p2,u2,p2\n",
	}, cookies, csrf)
	if wStart.Code != http.StatusCreated {
		t.Fatalf("POST /api/bulk = %d %s", wStart.Code, wStart.Body.String())
	}
	var startResp struct {
		ID  int64         `json:"id"`
		Job model.BulkJob `json:"job"`
	}
	_ = json.Unmarshal(wStart.Body.Bytes(), &startResp)
	if len(startResp.Job.Tasks) != 2 {
		t.Fatalf("expected 2 tasks in bulk job, got %d", len(startResp.Job.Tasks))
	}

	// Wait for both workers to start
	for i := 0; i < 2; i++ {
		select {
		case <-runner.started:
		case <-time.After(3 * time.Second):
			t.Fatal("timeout waiting for worker tasks to start")
		}
	}

	// Bulk delete while In Progress must reject per-ID
	ids := []int64{startResp.Job.Tasks[0].ID, startResp.Job.Tasks[1].ID}
	wBulkDelRunning := doJSONReq(env.router, http.MethodPost, "/api/tasks/bulk", map[string]any{
		"action":   "delete",
		"task_ids": ids,
	}, cookies, csrf)
	if wBulkDelRunning.Code != http.StatusOK {
		t.Fatalf("POST /api/tasks/bulk = %d", wBulkDelRunning.Code)
	}
	var bulkRes model.BulkActionResult
	_ = json.Unmarshal(wBulkDelRunning.Body.Bytes(), &bulkRes)
	for _, r := range bulkRes.Results {
		if r.OK {
			t.Fatalf("expected In Progress task %d delete to be rejected", r.ID)
		}
	}

	// Bulk validate existing tasks
	wBulkVal := doJSONReq(env.router, http.MethodPost, "/api/tasks/bulk", map[string]any{
		"action":   "validate",
		"task_ids": ids,
	}, cookies, csrf)
	if wBulkVal.Code != http.StatusOK {
		t.Fatalf("bulk validate = %d %s", wBulkVal.Code, wBulkVal.Body.String())
	}
	_ = json.Unmarshal(wBulkVal.Body.Bytes(), &bulkRes)
	if len(bulkRes.Results) != 2 || !bulkRes.Results[0].OK || !bulkRes.Results[1].OK {
		t.Fatalf("expected both tasks valid, got %+v", bulkRes.Results)
	}

	// Unblock workers so tasks finish
	close(runner.blockCh)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		job, err := env.store.GetBulkJob(context.Background(), startResp.ID)
		if err == nil && job.Status == model.BulkStatusCompleted {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Bulk status reflects completed rollup
	wBulkStatus := doJSONReq(env.router, http.MethodGet, "/api/bulk/status?id="+formatInt(int(startResp.ID)), nil, cookies, "")
	if wBulkStatus.Code != http.StatusOK || !strings.Contains(wBulkStatus.Body.String(), `"status":"completed"`) {
		t.Fatalf("unexpected bulk status: %d %s", wBulkStatus.Code, wBulkStatus.Body.String())
	}

	// Path traversal in task log must be rejected (400)
	_, err := env.store.DB().Exec("UPDATE Tasks SET logfile = '../../etc/passwd' WHERE id = ?", ids[0])
	if err != nil {
		t.Fatalf("update logfile: %v", err)
	}
	wTrav := doJSONReq(env.router, http.MethodGet, "/api/tasks/"+formatInt(int(ids[0]))+"/log", nil, cookies, "")
	if wTrav.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on log path traversal, got %d %s", wTrav.Code, wTrav.Body.String())
	}

	// Valid log file inside logDir succeeds
	validLogName := "task_valid.log"
	if err := os.WriteFile(filepath.Join(env.logDir, validLogName), []byte("sync log line 1\n"), 0600); err != nil {
		t.Fatalf("write valid log: %v", err)
	}
	_, _ = env.store.DB().Exec("UPDATE Tasks SET logfile = ? WHERE id = ?", validLogName, ids[0])
	wLog := doJSONReq(env.router, http.MethodGet, "/api/tasks/"+formatInt(int(ids[0]))+"/log", nil, cookies, "")
	if wLog.Code != http.StatusOK || !strings.Contains(wLog.Body.String(), "sync log line 1") {
		t.Fatalf("expected valid log output, got %d %s", wLog.Code, wLog.Body.String())
	}

	// Bulk delete after completion succeeds
	wBulkDelDone := doJSONReq(env.router, http.MethodPost, "/api/tasks/bulk", map[string]any{
		"action":   "delete",
		"task_ids": ids,
	}, cookies, csrf)
	if wBulkDelDone.Code != http.StatusOK {
		t.Fatalf("bulk delete done = %d", wBulkDelDone.Code)
	}
	_ = json.Unmarshal(wBulkDelDone.Body.Bytes(), &bulkRes)
	for _, r := range bulkRes.Results {
		if !r.OK {
			t.Fatalf("expected completed task %d delete to succeed: %s", r.ID, r.Error)
		}
	}
}

func TestSSEEventsStream(t *testing.T) {
	runner := &fakeSyncRunner{}
	env := setupTestEnv(t, config.RateLimitConfig{}, nil, runner)

	ts := httptest.NewServer(env.router)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	respLoginPage, err := client.Get(ts.URL + "/login")
	if err != nil {
		t.Fatalf("GET /login: %v", err)
	}
	bodyBytes, _ := io.ReadAll(respLoginPage.Body)
	_ = respLoginPage.Body.Close()
	loginCSRF := extractMetaCSRF(string(bodyBytes))

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "SecretPass123!")
	form.Set("csrf_token", loginCSRF)
	respLogin, err := client.PostForm(ts.URL+"/auth/login", form)
	if err != nil {
		t.Fatalf("POST /auth/login: %v", err)
	}
	_ = respLogin.Body.Close()

	respIndex, err := client.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	idxBytes, _ := io.ReadAll(respIndex.Body)
	_ = respIndex.Body.Close()
	sessCSRF := extractMetaCSRF(string(idxBytes))

	sseCtx, sseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/events", nil)
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer sseResp.Body.Close()

	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("unexpected SSE Content-Type: %q", ct)
	}
	if sseResp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("unexpected SSE Cache-Control: %q", sseResp.Header.Get("Cache-Control"))
	}
	if sseResp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("unexpected SSE X-Accel-Buffering: %q", sseResp.Header.Get("X-Accel-Buffering"))
	}

	lineCh := make(chan string, 32)
	go func() {
		scanner := bufio.NewScanner(sseResp.Body)
		for scanner.Scan() {
			lineCh <- scanner.Text()
		}
		close(lineCh)
	}()

	// Trigger a task creation so SSE emits task_update
	taskPayload, _ := json.Marshal(map[string]any{
		"source_account":       "sseuser",
		"source_password":      "pass1",
		"destination_account":  "sseuser",
		"destination_password": "pass2",
	})
	taskReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/tasks", bytes.NewReader(taskPayload))
	taskReq.Header.Set("Content-Type", "application/json")
	taskReq.Header.Set("X-CSRF-Token", sessCSRF)
	taskResp, err := client.Do(taskReq)
	if err != nil {
		t.Fatalf("POST /api/tasks: %v", err)
	}
	_ = taskResp.Body.Close()
	if taskResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/tasks status = %d", taskResp.StatusCode)
	}

	sawTaskUpdate := false
	for !sawTaskUpdate {
		select {
		case line, ok := <-lineCh:
			if !ok {
				t.Fatal("SSE stream closed before receiving task_update")
			}
			if strings.HasPrefix(line, "event: task_update") {
				sawTaskUpdate = true
			}
		case <-sseCtx.Done():
			t.Fatal("timed out waiting for SSE task_update event")
		}
	}
}

func TestTaskLocalizationOnLangCookie(t *testing.T) {
	env := setupTestEnv(t, config.RateLimitConfig{}, nil, nil)
	// Config stays English; request carries mms_lang=tr cookie.
	config.Conf.Language = "en"

	cookies, _ := performLogin(t, env.router, "admin", "SecretPass123!")
	cookiesWithTR := append(append([]*http.Cookie{}, cookies...), &http.Cookie{
		Name:  langCookieName,
		Value: "tr",
	})

	initSteps := syncer.FinalizeSteps(syncer.NewInitialSteps("en"), model.TaskStatusError, "ERR_AUTHENTICATION_FAILURE", "en")
	created, err := env.store.CreateTask(context.Background(), &model.Task{
		SourceAccount:       "ali@old.com",
		SourceServer:        "imap.old.com",
		SourcePort:          993,
		SourceTLSMode:       model.TLSModeTLS,
		SourcePassword:      "p1",
		DestinationAccount:  "ali@new.com",
		DestinationServer:   "imap.new.com",
		DestinationPort:     993,
		DestTLSMode:         model.TLSModeTLS,
		DestinationPassword: "p2",
		SyncMail:            true,
		Status:              model.TaskStatusError,
		Phase:               model.TaskPhaseFailed,
		ErrorCategory:       model.ErrorCategoryAuth,
		ErrorDetail:         "ERR_AUTHENTICATION_FAILURE",
		ErrorHint:           i18n.ErrorHint("en", "auth"),
		Steps:               initSteps,
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}

	wTasks := doJSONReq(env.router, http.MethodGet, "/api/tasks", nil, cookiesWithTR, "")
	if wTasks.Code != http.StatusOK {
		t.Fatalf("GET /api/tasks = %d %s", wTasks.Code, wTasks.Body.String())
	}
	var tasksResp struct {
		Tasks []model.Task `json:"tasks"`
	}
	if err := json.Unmarshal(wTasks.Body.Bytes(), &tasksResp); err != nil {
		t.Fatalf("unmarshal tasks: %v", err)
	}
	if len(tasksResp.Tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasksResp.Tasks))
	}

	expectedHintTR := i18n.ErrorHint("tr", string(model.ErrorCategoryAuth))
	if tasksResp.Tasks[0].ErrorHint != expectedHintTR {
		t.Fatalf("expected Turkish error_hint %q, got %q", expectedHintTR, tasksResp.Tasks[0].ErrorHint)
	}
	if tasksResp.Tasks[0].Steps[0].Label != i18n.StepLabel("tr", "queued") {
		t.Fatalf("expected Turkish queued step label, got %q", tasksResp.Tasks[0].Steps[0].Label)
	}
	lastStep := tasksResp.Tasks[0].Steps[len(tasksResp.Tasks[0].Steps)-1]
	if lastStep.Key == "result" && lastStep.Label != i18n.StepLabel("tr", string(model.TaskPhaseFailed)) {
		t.Fatalf("expected Turkish failed result step label, got %q", lastStep.Label)
	}

	wLog := doJSONReq(env.router, http.MethodGet, "/api/tasks/"+formatInt(int(created.ID))+"/log", nil, cookiesWithTR, "")
	if wLog.Code != http.StatusOK {
		t.Fatalf("GET /api/tasks/:id/log = %d %s", wLog.Code, wLog.Body.String())
	}
	var logResp struct {
		ErrorHint string           `json:"error_hint"`
		Steps     []model.TaskStep `json:"steps"`
	}
	if err := json.Unmarshal(wLog.Body.Bytes(), &logResp); err != nil {
		t.Fatalf("unmarshal task log: %v", err)
	}
	if logResp.ErrorHint != expectedHintTR {
		t.Fatalf("expected Turkish error_hint in log response %q, got %q", expectedHintTR, logResp.ErrorHint)
	}
	if len(logResp.Steps) == 0 || logResp.Steps[0].Label != i18n.StepLabel("tr", "queued") {
		t.Fatalf("expected Turkish step labels in log response, got %+v", logResp.Steps)
	}
}

func TestSSECloseSubscribersOnShutdown(t *testing.T) {
	runner := &fakeSyncRunner{}
	env := setupTestEnv(t, config.RateLimitConfig{}, nil, runner)

	ts := httptest.NewServer(env.router)
	defer ts.Close()

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	respLoginPage, err := client.Get(ts.URL + "/login")
	if err != nil {
		t.Fatalf("GET /login: %v", err)
	}
	bodyBytes, _ := io.ReadAll(respLoginPage.Body)
	_ = respLoginPage.Body.Close()

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "SecretPass123!")
	form.Set("csrf_token", extractMetaCSRF(string(bodyBytes)))
	respLogin, err := client.PostForm(ts.URL+"/auth/login", form)
	if err != nil {
		t.Fatalf("POST /auth/login: %v", err)
	}
	_ = respLogin.Body.Close()

	sseCtx, sseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/events", nil)
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer sseResp.Body.Close()

	connectedCh := make(chan struct{})
	closedCh := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(sseResp.Body)
		signaled := false
		for scanner.Scan() {
			if !signaled && strings.Contains(scanner.Text(), ": connected") {
				signaled = true
				close(connectedCh)
			}
		}
		close(closedCh)
	}()

	select {
	case <-connectedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE : connected")
	}

	start := time.Now()
	env.manager.CloseSubscribers()

	select {
	case <-closedCh:
		if elapsed := time.Since(start); elapsed >= time.Second {
			t.Fatalf("SSE stream took too long to close after CloseSubscribers: %v", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("SSE stream did not close within 1s after CloseSubscribers")
	}
}

func TestLoginPageLatencyNoPerRequestBcrypt(t *testing.T) {
	env := setupTestEnv(t, config.RateLimitConfig{}, nil, nil)
	start := time.Now()
	w := httptest.NewRecorder()
	env.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/login", nil))
	elapsed := time.Since(start)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /login = %d", w.Code)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("GET /login took too long (%v); per-request bcrypt regression suspected", elapsed)
	}
}

func TestCreateTaskSyncScopeValidation(t *testing.T) {
	env := setupTestEnv(t, config.RateLimitConfig{}, nil, nil)
	cookies, csrf := performLogin(t, env.router, "admin", "SecretPass123!")

	// Active seeded domain uses IMAP (tls).
	// 1) Legacy request omitting sync_mail -> defaults to SyncMail=true, 201 Created.
	wLegacy := doJSONReq(env.router, http.MethodPost, "/api/tasks", map[string]any{
		"source_account":       "legacy",
		"source_password":      "p1",
		"destination_account":  "legacy",
		"destination_password": "p2",
	}, cookies, csrf)
	if wLegacy.Code != http.StatusCreated {
		t.Fatalf("legacy POST /api/tasks = %d %s", wLegacy.Code, wLegacy.Body.String())
	}
	var legacyResp struct {
		Task model.Task `json:"task"`
	}
	_ = json.Unmarshal(wLegacy.Body.Bytes(), &legacyResp)
	if !legacyResp.Task.SyncMail || legacyResp.Task.SyncCalendar || legacyResp.Task.SyncContacts {
		t.Fatalf("expected legacy task SyncMail=true only, got %+v", legacyResp.Task)
	}

	// 2) Request on IMAP domain with sync_calendar=true -> 400 Bad Request.
	wIMAPCal := doJSONReq(env.router, http.MethodPost, "/api/tasks", map[string]any{
		"source_account":       "imapcal",
		"source_password":      "p1",
		"destination_account":  "imapcal",
		"destination_password": "p2",
		"sync_mail":            true,
		"sync_calendar":        true,
	}, cookies, csrf)
	if wIMAPCal.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for IMAP with sync_calendar=true, got %d %s", wIMAPCal.Code, wIMAPCal.Body.String())
	}

	// Create an EWS domain.
	wDom := doJSONReq(env.router, http.MethodPost, "/api/domains", map[string]any{
		"name":            "ews.example.com",
		"source_server":   "mail.ews.example.com",
		"source_port":     443,
		"source_tls_mode": "ews",
		"dest_server":     "imap.dest.example.com",
		"dest_port":       993,
		"dest_tls_mode":   "tls",
		"dest_dav_url":    "https://dav.dest.example.com/dav/",
	}, cookies, csrf)
	if wDom.Code != http.StatusCreated {
		t.Fatalf("create EWS domain = %d %s", wDom.Code, wDom.Body.String())
	}
	var domResp struct {
		Domain model.Domain `json:"domain"`
	}
	_ = json.Unmarshal(wDom.Body.Bytes(), &domResp)
	ewsDomID := domResp.Domain.ID

	// 3) Request on EWS domain with all scopes false -> 400 Bad Request.
	wEmpty := doJSONReq(env.router, http.MethodPost, "/api/tasks", map[string]any{
		"domain_id":            ewsDomID,
		"source_account":       "u@ews.example.com",
		"source_password":      "p1",
		"destination_account":  "u@dest.example.com",
		"destination_password": "p2",
		"sync_mail":            false,
		"sync_calendar":        false,
		"sync_contacts":        false,
	}, cookies, csrf)
	if wEmpty.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when all sync scopes false, got %d %s", wEmpty.Code, wEmpty.Body.String())
	}

	// 4) Request on EWS domain with sync_mail=false, sync_calendar=true, sync_contacts=true -> 201 Created with flags persisted.
	wEWS := doJSONReq(env.router, http.MethodPost, "/api/tasks", map[string]any{
		"domain_id":            ewsDomID,
		"source_account":       "u@ews.example.com",
		"source_password":      "p1",
		"destination_account":  "u@dest.example.com",
		"destination_password": "p2",
		"sync_mail":            false,
		"sync_calendar":        true,
		"sync_contacts":        true,
	}, cookies, csrf)
	if wEWS.Code != http.StatusCreated {
		t.Fatalf("EWS POST /api/tasks = %d %s", wEWS.Code, wEWS.Body.String())
	}
	var ewsResp struct {
		Task model.Task `json:"task"`
	}
	_ = json.Unmarshal(wEWS.Body.Bytes(), &ewsResp)
	if ewsResp.Task.SyncMail || !ewsResp.Task.SyncCalendar || !ewsResp.Task.SyncContacts {
		t.Fatalf("expected SyncMail=false, SyncCalendar=true, SyncContacts=true, got %+v", ewsResp.Task)
	}
	persisted, err := env.store.GetTask(context.Background(), ewsResp.Task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if persisted.SyncMail || !persisted.SyncCalendar || !persisted.SyncContacts {
		t.Fatalf("persisted scope mismatch: %+v", persisted)
	}
	if persisted.DestDAVURL != "https://dav.dest.example.com/dav/" {
		t.Fatalf("expected inherited DestDAVURL, got %q", persisted.DestDAVURL)
	}
}

func TestBulkStartPassesSyncScopeToAllTasks(t *testing.T) {
	env := setupTestEnv(t, config.RateLimitConfig{}, nil, nil)
	cookies, csrf := performLogin(t, env.router, "admin", "SecretPass123!")

	// Bulk on IMAP domain with sync_calendar=true -> 400 Bad Request.
	wIMAP := doJSONReq(env.router, http.MethodPost, "/api/bulk", map[string]any{
		"name":          "IMAP Bad Bulk",
		"accounts":      "a,p1,a,p2\n",
		"sync_mail":     true,
		"sync_calendar": true,
	}, cookies, csrf)
	if wIMAP.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for IMAP bulk with sync_calendar=true, got %d %s", wIMAP.Code, wIMAP.Body.String())
	}

	// Create EWS domain.
	wDom := doJSONReq(env.router, http.MethodPost, "/api/domains", map[string]any{
		"name":            "ewsbulk.example.com",
		"source_server":   "mail.ewsbulk.example.com",
		"source_port":     443,
		"source_tls_mode": "ews",
		"dest_server":     "imap.dest.example.com",
		"dest_port":       993,
		"dest_tls_mode":   "tls",
	}, cookies, csrf)
	if wDom.Code != http.StatusCreated {
		t.Fatalf("create EWS domain = %d %s", wDom.Code, wDom.Body.String())
	}
	var domResp struct {
		Domain model.Domain `json:"domain"`
	}
	_ = json.Unmarshal(wDom.Body.Bytes(), &domResp)

	wBulk := doJSONReq(env.router, http.MethodPost, "/api/bulk", map[string]any{
		"name":          "EWS Calendar & Contacts",
		"domain_id":     domResp.Domain.ID,
		"accounts":      "u1@ews.com,p1,u1@dest.com,p2\nu2@ews.com,p3,u2@dest.com,p4\n",
		"sync_mail":     false,
		"sync_calendar": true,
		"sync_contacts": true,
		"dest_dav_url":  "https://dav.custom.example.com/dav",
	}, cookies, csrf)
	if wBulk.Code != http.StatusCreated {
		t.Fatalf("POST /api/bulk = %d %s", wBulk.Code, wBulk.Body.String())
	}
	var bulkResp struct {
		Job model.BulkJob `json:"job"`
	}
	_ = json.Unmarshal(wBulk.Body.Bytes(), &bulkResp)
	if len(bulkResp.Job.Tasks) != 2 {
		t.Fatalf("expected 2 tasks, got %d", len(bulkResp.Job.Tasks))
	}
	for _, tk := range bulkResp.Job.Tasks {
		if tk.SyncMail || !tk.SyncCalendar || !tk.SyncContacts {
			t.Fatalf("expected child task scope (false,true,true), got (%v,%v,%v)", tk.SyncMail, tk.SyncCalendar, tk.SyncContacts)
		}
		if tk.DestDAVURL != "https://dav.custom.example.com/dav" {
			t.Fatalf("expected DestDAVURL propagated, got %q", tk.DestDAVURL)
		}
	}
}

func TestDomainDestDAVURLAPI(t *testing.T) {
	env := setupTestEnv(t, config.RateLimitConfig{}, nil, nil)
	cookies, csrf := performLogin(t, env.router, "admin", "SecretPass123!")

	// Invalid http:// URL -> 400
	wBad := doJSONReq(env.router, http.MethodPost, "/api/domains", map[string]any{
		"name":            "baddav.example.com",
		"source_server":   "mail.baddav.example.com",
		"source_port":     443,
		"source_tls_mode": "ews",
		"dest_server":     "imap.dest.example.com",
		"dest_port":       993,
		"dest_tls_mode":   "tls",
		"dest_dav_url":    "http://mail.example.com/dav/",
	}, cookies, csrf)
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for http:// dest_dav_url, got %d %s", wBad.Code, wBad.Body.String())
	}

	// Valid https:// URL -> 201
	wGood := doJSONReq(env.router, http.MethodPost, "/api/domains", map[string]any{
		"name":            "gooddav.example.com",
		"source_server":   "mail.gooddav.example.com",
		"source_port":     443,
		"source_tls_mode": "ews",
		"dest_server":     "imap.dest.example.com",
		"dest_port":       993,
		"dest_tls_mode":   "tls",
		"dest_dav_url":    "https://mail.example.com/dav/",
	}, cookies, csrf)
	if wGood.Code != http.StatusCreated {
		t.Fatalf("expected 201 for https:// dest_dav_url, got %d %s", wGood.Code, wGood.Body.String())
	}
	var domResp struct {
		Domain model.Domain `json:"domain"`
	}
	_ = json.Unmarshal(wGood.Body.Bytes(), &domResp)
	if domResp.Domain.DestDAVURL != "https://mail.example.com/dav/" {
		t.Fatalf("expected DestDAVURL persisted, got %q", domResp.Domain.DestDAVURL)
	}

	// Update clears dest_dav_url to ""
	wUpd := doJSONReq(env.router, http.MethodPut, "/api/domains/"+formatInt(int(domResp.Domain.ID)), map[string]any{
		"name":            "gooddav.example.com",
		"source_server":   "mail.gooddav.example.com",
		"source_port":     443,
		"source_tls_mode": "ews",
		"dest_server":     "imap.dest.example.com",
		"dest_port":       993,
		"dest_tls_mode":   "tls",
		"dest_dav_url":    "",
	}, cookies, csrf)
	if wUpd.Code != http.StatusOK {
		t.Fatalf("PUT /api/domains/:id = %d %s", wUpd.Code, wUpd.Body.String())
	}
	var updResp struct {
		Domain model.Domain `json:"domain"`
	}
	_ = json.Unmarshal(wUpd.Body.Bytes(), &updResp)
	if updResp.Domain.DestDAVURL != "" {
		t.Fatalf("expected DestDAVURL cleared to empty, got %q", updResp.Domain.DestDAVURL)
	}
}

func TestDomainTestDAVReachability(t *testing.T) {
	davSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer davSrv.Close()

	env := setupTestEnv(t, config.RateLimitConfig{}, nil, nil)
	cookies, csrf := performLogin(t, env.router, "admin", "SecretPass123!")

	wDom := doJSONReq(env.router, http.MethodPost, "/api/domains", map[string]any{
		"name":                 "ews-dav-test.example.com",
		"source_server":        "mail.ews.example.com",
		"source_port":          443,
		"source_tls_mode":      "ews",
		"dest_server":          "imap.dest.example.com",
		"dest_port":            993,
		"dest_tls_mode":        "tls",
		"dest_skip_tls_verify": true,
		"dest_dav_url":         davSrv.URL + "/dav/",
	}, cookies, csrf)
	if wDom.Code != http.StatusCreated {
		t.Fatalf("create domain = %d %s", wDom.Code, wDom.Body.String())
	}
	var domResp struct {
		Domain model.Domain `json:"domain"`
	}
	_ = json.Unmarshal(wDom.Body.Bytes(), &domResp)

	wTest := doJSONReq(env.router, http.MethodPost, "/api/domains/"+formatInt(int(domResp.Domain.ID))+"/test", nil, cookies, csrf)
	if wTest.Code != http.StatusOK {
		t.Fatalf("POST /api/domains/:id/test = %d %s", wTest.Code, wTest.Body.String())
	}
	var testResp struct {
		OK  bool `json:"ok"`
		DAV *struct {
			Reachable bool   `json:"reachable"`
			URL       string `json:"url"`
			LatencyMs int64  `json:"latency_ms"`
			Error     string `json:"error"`
		} `json:"dav"`
	}
	_ = json.Unmarshal(wTest.Body.Bytes(), &testResp)
	if !testResp.OK || testResp.DAV == nil || !testResp.DAV.Reachable || testResp.DAV.URL != davSrv.URL+"/dav/" {
		t.Fatalf("unexpected DAV reachability test result: %+v (%s)", testResp, wTest.Body.String())
	}

	// Invalid override URL with embedded secret must fail without echoing the secret.
	wBadTest := doJSONReq(env.router, http.MethodPost, "/api/domains/"+formatInt(int(domResp.Domain.ID))+"/test", map[string]any{
		"dest_dav_url": "https://user:supersecret@bad.example.com/dav/",
	}, cookies, csrf)
	if wBadTest.Code != http.StatusOK {
		t.Fatalf("POST /api/domains/:id/test invalid override = %d %s", wBadTest.Code, wBadTest.Body.String())
	}
	if strings.Contains(wBadTest.Body.String(), "supersecret") {
		t.Fatalf("response leaked embedded credential: %s", wBadTest.Body.String())
	}
	var badResp struct {
		OK  bool `json:"ok"`
		DAV *struct {
			Reachable bool   `json:"reachable"`
			Error     string `json:"error"`
		} `json:"dav"`
	}
	_ = json.Unmarshal(wBadTest.Body.Bytes(), &badResp)
	if badResp.OK || badResp.DAV == nil || badResp.DAV.Reachable || badResp.DAV.Error == "" {
		t.Fatalf("expected invalid DAV URL to report reachable=false, got %+v", badResp)
	}
}

func TestValidateStepEWSCountsAndDestinationDAV(t *testing.T) {
	ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(body, `Id="calendar"`):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:CalendarFolder><t:FolderId Id="cal-primary"/></t:CalendarFolder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="deleted-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="root-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
</m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, `Id="contacts"`):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:ContactsFolder><t:FolderId Id="con-primary"/></t:ContactsFolder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="deleted-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="root-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
</m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "<m:FindFolder"):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindFolderResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="2" IncludesLastItemInRange="true"><t:Folders>
    <t:CalendarFolder><t:FolderId Id="cal-primary"/><t:ParentFolderId Id="root-id"/><t:DisplayName>Calendar</t:DisplayName><t:TotalCount>7</t:TotalCount><t:FolderClass>IPF.Appointment</t:FolderClass></t:CalendarFolder>
    <t:ContactsFolder><t:FolderId Id="con-primary"/><t:ParentFolderId Id="root-id"/><t:DisplayName>Contacts</t:DisplayName><t:TotalCount>15</t:TotalCount><t:FolderClass>IPF.Contact</t:FolderClass></t:ContactsFolder>
  </t:Folders></m:RootFolder>
</m:FindFolderResponseMessage></m:ResponseMessages></m:FindFolderResponse></s:Body></s:Envelope>`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer ewsSrv.Close()

	davSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "u@dest.example.com" || pass != "goodpass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		switch r.URL.Path {
		case "/dav/":
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response><D:href>/dav/</D:href><D:propstat><D:prop><D:current-user-principal><D:href>/dav/u/</D:href></D:current-user-principal></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`)
		default:
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
  <D:response><D:href>/dav/u/</D:href><D:propstat><D:prop>
    <C:calendar-home-set><D:href>/dav/u/</D:href></C:calendar-home-set>
    <CA:addressbook-home-set><D:href>/dav/u/</D:href></CA:addressbook-home-set>
  </D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`)
		}
	}))
	defer davSrv.Close()

	env := setupTestEnv(t, config.RateLimitConfig{}, nil, nil)
	cookies, csrf := performLogin(t, env.router, "admin", "SecretPass123!")

	wDom := doJSONReq(env.router, http.MethodPost, "/api/domains", map[string]any{
		"name":                   "ews-val.example.com",
		"source_server":          ewsSrv.URL + "/ews/exchange.asmx",
		"source_port":            443,
		"source_tls_mode":        "ews",
		"source_skip_tls_verify": true,
		"dest_server":            "imap.dest.example.com",
		"dest_port":              993,
		"dest_tls_mode":          "tls",
		"dest_skip_tls_verify":   true,
		"dest_dav_url":           davSrv.URL + "/dav/",
	}, cookies, csrf)
	if wDom.Code != http.StatusCreated {
		t.Fatalf("create EWS domain = %d %s", wDom.Code, wDom.Body.String())
	}
	var domResp struct {
		Domain model.Domain `json:"domain"`
	}
	_ = json.Unmarshal(wDom.Body.Bytes(), &domResp)

	// 1) Source EWS step returns calendar_count and contacts_count.
	wSrc := doJSONReq(env.router, http.MethodPost, "/api/validate/step", map[string]any{
		"side":            "source",
		"domain_id":       domResp.Domain.ID,
		"source_account":  "u@ews.example.com",
		"source_password": "p1",
		"sync_mail":       true,
		"sync_calendar":   true,
		"sync_contacts":   true,
	}, cookies, csrf)
	if wSrc.Code != http.StatusOK {
		t.Fatalf("source validate-step = %d %s", wSrc.Code, wSrc.Body.String())
	}
	var srcResp struct {
		Valid         bool `json:"valid"`
		CalendarCount *int `json:"calendar_count"`
		ContactsCount *int `json:"contacts_count"`
	}
	_ = json.Unmarshal(wSrc.Body.Bytes(), &srcResp)
	if !srcResp.Valid || srcResp.CalendarCount == nil || *srcResp.CalendarCount != 7 || srcResp.ContactsCount == nil || *srcResp.ContactsCount != 15 {
		t.Fatalf("unexpected source validate-step response: %s", wSrc.Body.String())
	}

	// 2) Destination with sync_mail=false skips IMAP login and validates DAV.
	env.validator.failAccounts["u@dest.example.com"] = errors.New("imap should not be called")
	callsBefore := env.validator.calls
	wDstOK := doJSONReq(env.router, http.MethodPost, "/api/validate/step", map[string]any{
		"side":                 "destination",
		"domain_id":            domResp.Domain.ID,
		"destination_account":  "u@dest.example.com",
		"destination_password": "goodpass",
		"sync_mail":            false,
		"sync_calendar":        true,
		"sync_contacts":        true,
	}, cookies, csrf)
	if wDstOK.Code != http.StatusOK {
		t.Fatalf("dest validate-step = %d %s", wDstOK.Code, wDstOK.Body.String())
	}
	if env.validator.calls != callsBefore {
		t.Fatalf("expected IMAP validator to be skipped when sync_mail=false")
	}
	var dstOKResp struct {
		Valid    bool  `json:"valid"`
		DAVValid *bool `json:"dav_valid"`
	}
	_ = json.Unmarshal(wDstOK.Body.Bytes(), &dstOKResp)
	if !dstOKResp.Valid || dstOKResp.DAVValid == nil || !*dstOKResp.DAVValid {
		t.Fatalf("expected valid=true, dav_valid=true, got %s", wDstOK.Body.String())
	}

	// 3) Destination DAV auth failure returns valid=false, dav_valid=false, dav_error non-empty.
	wDstBad := doJSONReq(env.router, http.MethodPost, "/api/validate/step", map[string]any{
		"side":                 "destination",
		"domain_id":            domResp.Domain.ID,
		"destination_account":  "u@dest.example.com",
		"destination_password": "wrongpass",
		"sync_mail":            false,
		"sync_calendar":        true,
	}, cookies, csrf)
	if wDstBad.Code != http.StatusOK {
		t.Fatalf("dest bad validate-step = %d %s", wDstBad.Code, wDstBad.Body.String())
	}
	var dstBadResp struct {
		Valid    bool   `json:"valid"`
		DAVValid *bool  `json:"dav_valid"`
		DAVError string `json:"dav_error"`
	}
	_ = json.Unmarshal(wDstBad.Body.Bytes(), &dstBadResp)
	if dstBadResp.Valid || dstBadResp.DAVValid == nil || *dstBadResp.DAVValid || dstBadResp.DAVError == "" {
		t.Fatalf("expected valid=false, dav_valid=false, dav_error set, got %s", wDstBad.Body.String())
	}

	// 4) Destination on IMAP domain with sync_calendar=true -> 400 Bad Request.
	wDstIMAPCal := doJSONReq(env.router, http.MethodPost, "/api/validate/step", map[string]any{
		"side":                 "destination",
		"destination_account":  "u@new.com",
		"destination_password": "goodpass",
		"sync_mail":            true,
		"sync_calendar":        true,
	}, cookies, csrf)
	if wDstIMAPCal.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for destination validate-step on IMAP domain with sync_calendar=true, got %d %s", wDstIMAPCal.Code, wDstIMAPCal.Body.String())
	}
}

func TestBulkValidateExistingTasksDAV(t *testing.T) {
	davSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "good@dest.example.com" || pass != "goodpass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		switch r.URL.Path {
		case "/dav/":
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response><D:href>/dav/</D:href><D:propstat><D:prop><D:current-user-principal><D:href>/dav/u/</D:href></D:current-user-principal></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`)
		default:
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
  <D:response><D:href>/dav/u/</D:href><D:propstat><D:prop>
    <C:calendar-home-set><D:href>/dav/u/</D:href></C:calendar-home-set>
    <CA:addressbook-home-set><D:href>/dav/u/</D:href></CA:addressbook-home-set>
  </D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`)
		}
	}))
	defer davSrv.Close()

	env := setupTestEnv(t, config.RateLimitConfig{}, nil, nil)
	cookies, csrf := performLogin(t, env.router, "admin", "SecretPass123!")

	wDom := doJSONReq(env.router, http.MethodPost, "/api/domains", map[string]any{
		"name":                 "ews-bulk-val.example.com",
		"source_server":        "mail.ews.example.com",
		"source_port":          443,
		"source_tls_mode":      "ews",
		"dest_server":          "imap.dest.example.com",
		"dest_port":            993,
		"dest_tls_mode":        "tls",
		"dest_skip_tls_verify": true,
		"dest_dav_url":         davSrv.URL + "/dav/",
	}, cookies, csrf)
	if wDom.Code != http.StatusCreated {
		t.Fatalf("create EWS domain = %d %s", wDom.Code, wDom.Body.String())
	}
	var domResp struct {
		Domain model.Domain `json:"domain"`
	}
	_ = json.Unmarshal(wDom.Body.Bytes(), &domResp)

	createTask := func(dstAcc, dstPass string) int64 {
		w := doJSONReq(env.router, http.MethodPost, "/api/tasks", map[string]any{
			"domain_id":            domResp.Domain.ID,
			"source_account":       "src@ews.example.com",
			"source_password":      "srcpass",
			"destination_account":  dstAcc,
			"destination_password": dstPass,
			"sync_mail":            false,
			"sync_calendar":        true,
			"sync_contacts":        true,
		}, cookies, csrf)
		if w.Code != http.StatusCreated {
			t.Fatalf("POST /api/tasks (%s) = %d %s", dstAcc, w.Code, w.Body.String())
		}
		var resp struct {
			Task model.Task `json:"task"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return resp.Task.ID
	}

	goodID := createTask("good@dest.example.com", "goodpass")
	badID := createTask("bad@dest.example.com", "badpass")

	// Mark destination accounts to fail if IMAP validator were wrongly invoked.
	env.validator.failAccounts["good@dest.example.com"] = errors.New("imap should not be called for sync_mail=false")
	env.validator.failAccounts["bad@dest.example.com"] = errors.New("imap should not be called for sync_mail=false")
	callsBefore := env.validator.calls

	wBulkVal := doJSONReq(env.router, http.MethodPost, "/api/tasks/bulk", map[string]any{
		"action":   "validate",
		"task_ids": []int64{goodID, badID},
	}, cookies, csrf)
	if wBulkVal.Code != http.StatusOK {
		t.Fatalf("POST /api/tasks/bulk validate = %d %s", wBulkVal.Code, wBulkVal.Body.String())
	}

	// Only the 2 source EWS calls should hit env.validator (not destination IMAP).
	if env.validator.calls-callsBefore != 2 {
		t.Fatalf("expected exactly 2 validator calls (source only), got %d", env.validator.calls-callsBefore)
	}

	var bulkRes model.BulkActionResult
	_ = json.Unmarshal(wBulkVal.Body.Bytes(), &bulkRes)
	if len(bulkRes.Results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(bulkRes.Results))
	}

	byID := map[int64]model.BulkActionItemResult{}
	for _, r := range bulkRes.Results {
		byID[r.ID] = r
	}
	goodRes := byID[goodID]
	if !goodRes.OK || goodRes.SourceValid == nil || !*goodRes.SourceValid || goodRes.DestValid == nil || !*goodRes.DestValid {
		t.Fatalf("expected good task DAV validation to succeed, got %+v", goodRes)
	}
	badRes := byID[badID]
	if badRes.OK || badRes.SourceValid == nil || !*badRes.SourceValid || badRes.DestValid == nil || *badRes.DestValid || !strings.Contains(badRes.Error, "DAV") {
		t.Fatalf("expected bad task DAV validation to fail with DAV error, got %+v", badRes)
	}
}

func TestRealTemplatesParse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv(crypto.EncryptionKeyEnv, "0123456789abcdef0123456789abcdef")
	st, err := store.Open(filepath.Join(t.TempDir(), "tmpl.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	r, err := NewRouter(Options{
		TemplateFS: os.DirFS(filepath.Join("..", "..", "templates")),
		StaticFS:   os.DirFS(filepath.Join("..", "..", "static")),
		Favicon:    []byte("ico"),
		Store:      st,
		Validator:  &fakeValidator{failAccounts: map[string]error{}},
	})
	if err != nil {
		t.Fatalf("NewRouter with real templates: %v", err)
	}
	cookies, _ := performLogin(t, r, "admin", "SecretPass123!")

	for _, p := range []string{"/", "/domains"} {
		w := doJSONReq(r, http.MethodGet, p, nil, cookies, "")
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", p, w.Code)
		}
	}
}

func TestDestDAVURLInheritanceOnDestServerOverride(t *testing.T) {
	var davHits atomic.Int32
	davSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		davHits.Add(1)
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		switch r.URL.Path {
		case "/dav/":
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response><D:href>/dav/</D:href><D:propstat><D:prop><D:current-user-principal><D:href>/dav/u/</D:href></D:current-user-principal></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`)
		default:
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
  <D:response><D:href>/dav/u/</D:href><D:propstat><D:prop>
    <C:calendar-home-set><D:href>/dav/u/</D:href></C:calendar-home-set>
    <CA:addressbook-home-set><D:href>/dav/u/</D:href></CA:addressbook-home-set>
  </D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`)
		}
	}))
	defer davSrv.Close()

	env := setupTestEnv(t, config.RateLimitConfig{}, nil, nil)
	cookies, csrf := performLogin(t, env.router, "admin", "SecretPass123!")

	wDom := doJSONReq(env.router, http.MethodPost, "/api/domains", map[string]any{
		"name":                 "override-check.example.com",
		"source_server":        "mail.ews.example.com",
		"source_port":          443,
		"source_tls_mode":      "ews",
		"dest_server":          "imap.dest.example.com",
		"dest_port":            993,
		"dest_tls_mode":        "tls",
		"dest_skip_tls_verify": true,
		"dest_dav_url":         davSrv.URL + "/dav/",
	}, cookies, csrf)
	if wDom.Code != http.StatusCreated {
		t.Fatalf("create EWS domain = %d %s", wDom.Code, wDom.Body.String())
	}
	var domResp struct {
		Domain model.Domain `json:"domain"`
	}
	_ = json.Unmarshal(wDom.Body.Bytes(), &domResp)
	domID := domResp.Domain.ID
	wantInherited := davSrv.URL + "/dav/"

	// 1) POST /api/tasks: empty or same-host destination_server inherits dom.DestDAVURL; different host does not.
	createTask := func(dstSrv, explicitDAV string) model.Task {
		body := map[string]any{
			"domain_id":            domID,
			"source_account":       "u@ews.example.com",
			"source_password":      "p1",
			"destination_account":  "u@dest.example.com",
			"destination_password": "p2",
			"sync_mail":            false,
			"sync_calendar":        true,
		}
		if dstSrv != "" {
			body["destination_server"] = dstSrv
		}
		if explicitDAV != "" {
			body["dest_dav_url"] = explicitDAV
		}
		w := doJSONReq(env.router, http.MethodPost, "/api/tasks", body, cookies, csrf)
		if w.Code != http.StatusCreated {
			t.Fatalf("POST /api/tasks (dstSrv=%q) = %d %s", dstSrv, w.Code, w.Body.String())
		}
		var resp struct {
			Task model.Task `json:"task"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return resp.Task
	}

	if tk := createTask("", ""); tk.DestDAVURL != wantInherited {
		t.Fatalf("task empty destination_server: DestDAVURL = %q, want %q", tk.DestDAVURL, wantInherited)
	}
	if tk := createTask("IMAP.DEST.EXAMPLE.COM:993", ""); tk.DestDAVURL != wantInherited {
		t.Fatalf("task same-host destination_server: DestDAVURL = %q, want %q", tk.DestDAVURL, wantInherited)
	}
	if tk := createTask("mail.other.example.com", ""); tk.DestDAVURL != "" {
		t.Fatalf("task overridden destination_server: DestDAVURL = %q, want empty", tk.DestDAVURL)
	}
	if tk := createTask("mail.other.example.com", "https://dav.other.example.com/dav/"); tk.DestDAVURL != "https://dav.other.example.com/dav/" {
		t.Fatalf("task overridden destination_server with explicit URL: DestDAVURL = %q", tk.DestDAVURL)
	}

	// 2) POST /api/bulk: empty or same-host inherits; different host does not.
	createBulk := func(dstSrv string) []model.Task {
		body := map[string]any{
			"name":          "Bulk Override Test",
			"domain_id":     domID,
			"accounts":      "u1@ews.com,p1,u1@dest.com,p2\n",
			"sync_mail":     false,
			"sync_calendar": true,
		}
		if dstSrv != "" {
			body["destination_server"] = dstSrv
		}
		w := doJSONReq(env.router, http.MethodPost, "/api/bulk", body, cookies, csrf)
		if w.Code != http.StatusCreated {
			t.Fatalf("POST /api/bulk (dstSrv=%q) = %d %s", dstSrv, w.Code, w.Body.String())
		}
		var resp struct {
			Job model.BulkJob `json:"job"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return resp.Job.Tasks
	}

	if tasks := createBulk(""); len(tasks) != 1 || tasks[0].DestDAVURL != wantInherited {
		t.Fatalf("bulk empty destination_server: got %+v, want %q", tasks, wantInherited)
	}
	if tasks := createBulk("IMAP.DEST.EXAMPLE.COM"); len(tasks) != 1 || tasks[0].DestDAVURL != wantInherited {
		t.Fatalf("bulk same-host destination_server: got %+v, want %q", tasks, wantInherited)
	}
	if tasks := createBulk("mail.other.example.com"); len(tasks) != 1 || tasks[0].DestDAVURL != "" {
		t.Fatalf("bulk overridden destination_server: got %+v, want empty DestDAVURL", tasks)
	}

	// 3) POST /api/validate/step (destination): same-host hits dom.DestDAVURL; overridden host does not hit dom.DestDAVURL.
	doStep := func(dstSrv string, timeout time.Duration) (int, string) {
		payload, _ := json.Marshal(map[string]any{
			"side":                 "destination",
			"domain_id":            domID,
			"destination_account":  "u@dest.example.com",
			"destination_password": "p2",
			"destination_server":   dstSrv,
			"sync_mail":            false,
			"sync_calendar":        true,
		})
		ctx := context.Background()
		var cancel context.CancelFunc
		if timeout > 0 {
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		req := httptest.NewRequest(http.MethodPost, "/api/validate/step", bytes.NewReader(payload)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	davHits.Store(0)
	if code, body := doStep("IMAP.DEST.EXAMPLE.COM:993", 0); code != http.StatusOK || davHits.Load() == 0 {
		t.Fatalf("expected same-host validate-step to hit dom.DestDAVURL, code=%d hits=%d body=%s", code, davHits.Load(), body)
	}
	davHits.Store(0)
	if code, body := doStep("192.0.2.1", 150*time.Millisecond); code != http.StatusOK || davHits.Load() != 0 {
		t.Fatalf("expected overridden-host validate-step NOT to hit dom.DestDAVURL, code=%d hits=%d body=%s", code, davHits.Load(), body)
	}

	// 4) POST /api/bulk/validate: same-host hits dom.DestDAVURL; overridden host does not.
	doBulkValidate := func(dstSrv string, timeout time.Duration) (int, string) {
		payload, _ := json.Marshal(map[string]any{
			"domain_id":          domID,
			"accounts":           "u1@ews.com,p1,u1@dest.com,p2\n",
			"destination_server": dstSrv,
			"sync_mail":          false,
			"sync_calendar":      true,
		})
		ctx := context.Background()
		var cancel context.CancelFunc
		if timeout > 0 {
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		req := httptest.NewRequest(http.MethodPost, "/api/bulk/validate", bytes.NewReader(payload)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		w := httptest.NewRecorder()
		env.router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	davHits.Store(0)
	if code, body := doBulkValidate("IMAP.DEST.EXAMPLE.COM", 0); code != http.StatusOK || davHits.Load() == 0 {
		t.Fatalf("expected same-host bulk validate to hit dom.DestDAVURL, code=%d hits=%d body=%s", code, davHits.Load(), body)
	}
	davHits.Store(0)
	if code, body := doBulkValidate("192.0.2.1", 150*time.Millisecond); code != http.StatusOK || davHits.Load() != 0 {
		t.Fatalf("expected overridden-host bulk validate NOT to hit dom.DestDAVURL, code=%d hits=%d body=%s", code, davHits.Load(), body)
	}
}
