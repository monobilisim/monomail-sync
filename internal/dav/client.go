package dav

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	DefaultTimeout   = 60 * time.Second
	maxWellKnownHops = 3
)

var (
	maxDAVResponseBytes int64 = 64 << 20

	ErrInvalidInput     = errors.New("invalid dav input")
	ErrConnectionFailed = errors.New("dav connection failed")
	ErrTLSFailed        = errors.New("dav tls failed")
	ErrAuthFailed       = errors.New("dav authentication failed")
	ErrForbidden        = errors.New("dav forbidden")
	ErrNotFound         = errors.New("dav resource not found")
	ErrConflict         = errors.New("dav conflict")

	errResponseTooLarge = fmt.Errorf("%w: response exceeded max size", ErrConnectionFailed)
)

type Config struct {
	BaseURL       string
	DestServer    string
	Username      string
	Password      string
	SkipTLSVerify bool
	Timeout       time.Duration
	RootCAs       *x509.CertPool
}

type Collection struct {
	Href          string
	DisplayName   string
	IsCalendar    bool
	IsAddressBook bool
}

type DiscoveryResult struct {
	PrincipalURL       string
	CalendarHomeURL    string
	AddressBookHomeURL string
	IsZimbra           bool
}

type Client struct {
	baseURL        string
	parsedBase     *url.URL
	explicitURLSet bool
	username       string
	password       string
	httpClient     *http.Client
}

func BuildBaseURL(explicitURL, destServer string) (string, error) {
	if containsControlChar(explicitURL) || containsControlChar(destServer) {
		return "", fmt.Errorf("%w: input contains control characters", ErrInvalidInput)
	}

	trimmedExplicit := strings.TrimSpace(explicitURL)
	if trimmedExplicit != "" {
		if strings.IndexFunc(trimmedExplicit, unicode.IsSpace) >= 0 {
			return "", fmt.Errorf("%w: DAV URL must not contain whitespace", ErrInvalidInput)
		}
		u, err := url.Parse(trimmedExplicit)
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
		if err := validateHostPort(u.Host); err != nil {
			return "", err
		}
		if u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
			return "", fmt.Errorf("%w: DAV URL must not contain query or fragment", ErrInvalidInput)
		}
		if u.Path == "" {
			u.Path = "/"
		} else if !strings.HasSuffix(u.Path, "/") {
			u.Path += "/"
			if u.RawPath != "" {
				u.RawPath += "/"
			}
		}
		return u.String(), nil
	}

	trimmedServer := strings.TrimSpace(destServer)
	if trimmedServer == "" {
		return "", fmt.Errorf("%w: server address or DAV URL is required", ErrInvalidInput)
	}
	if strings.IndexFunc(trimmedServer, unicode.IsSpace) >= 0 {
		return "", fmt.Errorf("%w: server address must not contain whitespace", ErrInvalidInput)
	}
	if strings.Contains(trimmedServer, "@") {
		return "", fmt.Errorf("%w: embedded credentials are not allowed", ErrInvalidInput)
	}
	if strings.ContainsAny(trimmedServer, "/?#\\") {
		return "", fmt.Errorf("%w: invalid server address", ErrInvalidInput)
	}

	host, err := normalizeDestHost(trimmedServer)
	if err != nil {
		return "", err
	}
	return "https://" + host + "/dav/", nil
}

func validateHostPort(hostPort string) error {
	if host, portStr, splitErr := net.SplitHostPort(hostPort); splitErr == nil {
		if host == "" {
			return fmt.Errorf("%w: DAV URL must include a valid host", ErrInvalidInput)
		}
		p, convErr := strconv.Atoi(portStr)
		if convErr != nil || p < 1 || p > 65535 {
			return fmt.Errorf("%w: DAV URL port must be between 1 and 65535", ErrInvalidInput)
		}
		return nil
	}
	if strings.HasSuffix(hostPort, ":") {
		return fmt.Errorf("%w: DAV URL port must be between 1 and 65535", ErrInvalidInput)
	}
	return nil
}

func normalizeDestHost(raw string) (string, error) {
	if ip := net.ParseIP(raw); ip != nil {
		if ip.To4() != nil {
			return raw, nil
		}
		return "[" + raw + "]", nil
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		inner := raw[1 : len(raw)-1]
		if inner == "" || net.ParseIP(inner) == nil {
			return "", fmt.Errorf("%w: invalid IPv6 host", ErrInvalidInput)
		}
		return "[" + inner + "]", nil
	}
	if h, pStr, err := net.SplitHostPort(raw); err == nil {
		if h == "" || pStr == "" {
			return "", fmt.Errorf("%w: invalid server host or port", ErrInvalidInput)
		}
		p, convErr := strconv.Atoi(pStr)
		if convErr != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("%w: server port must be between 1 and 65535", ErrInvalidInput)
		}
		if strings.Contains(h, ":") {
			if net.ParseIP(h) == nil {
				return "", fmt.Errorf("%w: invalid IPv6 host", ErrInvalidInput)
			}
			return "[" + h + "]", nil
		}
		return h, nil
	}
	if strings.Contains(raw, ":") {
		return "", fmt.Errorf("%w: invalid server host or port", ErrInvalidInput)
	}
	return raw, nil
}

func NewClient(cfg Config) (*Client, error) {
	baseURL, err := BuildBaseURL(cfg.BaseURL, cfg.DestServer)
	if err != nil {
		return nil, err
	}
	parsedBase, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid DAV base URL", ErrInvalidInput)
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: cfg.SkipTLSVerify,
			RootCAs:            cfg.RootCAs,
		},
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 16,
		MaxConnsPerHost:     16,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 15 * time.Second,
	}

	return &Client{
		baseURL:        baseURL,
		parsedBase:     parsedBase,
		explicitURLSet: strings.TrimSpace(cfg.BaseURL) != "",
		username:       strings.TrimSpace(cfg.Username),
		password:       cfg.Password,
		httpClient: &http.Client{
			Transport: tr,
			Timeout:   timeout,
			// Never follow redirects automatically so Basic Auth credentials cannot cross hosts or downgrade to HTTP.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (c *Client) Close() {
	if c != nil && c.httpClient != nil {
		if tr, ok := c.httpClient.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
}

func (c *Client) BaseURL() string {
	return c.baseURL
}

func (c *Client) CheckReachability(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	resp, _, err := c.doRequest(ctx, http.MethodOptions, c.baseURL, nil, nil, false)
	if err != nil {
		return time.Since(start), err
	}
	if c.explicitURLSet && resp.StatusCode == http.StatusNotFound {
		return time.Since(start), fmt.Errorf("%w: http 404", ErrNotFound)
	}
	if resp.StatusCode >= 500 {
		return time.Since(start), fmt.Errorf("%w: http %d", ErrConnectionFailed, resp.StatusCode)
	}
	return time.Since(start), nil
}

func (c *Client) Discover(ctx context.Context) (*DiscoveryResult, error) {
	propBody := []byte(`<?xml version="1.0" encoding="utf-8"?>
<D:propfind xmlns:D="DAV:">
  <D:prop>
    <D:current-user-principal/>
  </D:prop>
</D:propfind>`)

	respURL := c.baseURL
	resp, raw, err := c.propfind(ctx, c.baseURL, "0", propBody)
	if err != nil {
		return nil, err
	}

	sawZimbra := hasZimbraHeader(resp)
	usedWellKnown := false
	probedCardDAV := false

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w: http %d", ErrAuthFailed, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		if c.explicitURLSet {
			if resp.StatusCode == http.StatusNotFound {
				return nil, fmt.Errorf("%w: http 404", ErrNotFound)
			}
			return nil, fmt.Errorf("%w: unexpected http %d", ErrConnectionFailed, resp.StatusCode)
		}
		usedWellKnown = true
		var wkResp *http.Response
		var wkRaw []byte
		var wkURL string
		wkResp, wkRaw, wkURL, err = c.probeWellKnown(ctx, "/.well-known/caldav", propBody)
		if err != nil {
			return nil, err
		}
		if wkResp.StatusCode == http.StatusNotFound || wkResp.StatusCode == http.StatusMethodNotAllowed {
			probedCardDAV = true
			wkResp, wkRaw, wkURL, err = c.probeWellKnown(ctx, "/.well-known/carddav", propBody)
			if err != nil {
				return nil, err
			}
		}
		if wkResp.StatusCode == http.StatusUnauthorized || wkResp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("%w: http %d", ErrAuthFailed, wkResp.StatusCode)
		}
		if wkResp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: http 404", ErrNotFound)
		}
		resp = wkResp
		raw = wkRaw
		respURL = wkURL
		if hasZimbraHeader(resp) {
			sawZimbra = true
		}
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusMultiStatus {
		return nil, fmt.Errorf("%w: unexpected http %d", ErrConnectionFailed, resp.StatusCode)
	}

	ms, err := parseMultistatus(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid multistatus response", ErrConnectionFailed)
	}

	var principalURL string
	for _, r := range ms.Responses {
		for _, ps := range r.PropStats {
			if !propStatOK(ps.Status) {
				continue
			}
			if ps.Prop.CurrentUserPrincipal != nil {
				if ps.Prop.CurrentUserPrincipal.Unauthenticated != nil && strings.TrimSpace(ps.Prop.CurrentUserPrincipal.Href) == "" {
					return nil, fmt.Errorf("%w: server reported unauthenticated principal", ErrAuthFailed)
				}
				if href := strings.TrimSpace(ps.Prop.CurrentUserPrincipal.Href); href != "" {
					resolved, resErr := c.resolveSameOriginHTTPS(respURL, href)
					if resErr != nil {
						return nil, resErr
					}
					principalURL = resolved
					break
				}
			}
		}
		if principalURL != "" {
			break
		}
	}

	var calHomeURL, abHomeURL string
	if principalURL != "" {
		calHomeURL, abHomeURL, err = c.discoverHomes(ctx, principalURL, &sawZimbra)
		if err != nil {
			return nil, err
		}
	}

	if !c.explicitURLSet && !probedCardDAV && abHomeURL == "" {
		probedCardDAV = true
		wkResp, wkRaw, wkURL, wkErr := c.probeWellKnown(ctx, "/.well-known/carddav", propBody)
		if wkErr != nil {
			return nil, wkErr
		}
		if wkResp.StatusCode == http.StatusOK || wkResp.StatusCode == http.StatusMultiStatus {
			if wkMS, pErr := parseMultistatus(wkRaw); pErr == nil {
				for _, r := range wkMS.Responses {
					for _, ps := range r.PropStats {
						if propStatOK(ps.Status) && ps.Prop.CurrentUserPrincipal != nil {
							if href := strings.TrimSpace(ps.Prop.CurrentUserPrincipal.Href); href != "" {
								if wkPrincipal, resErr := c.resolveSameOriginHTTPS(wkURL, href); resErr == nil {
									_, wkAB, hErr := c.discoverHomes(ctx, wkPrincipal, &sawZimbra)
									if hErr == nil && wkAB != "" {
										abHomeURL = wkAB
									}
								}
								break
							}
						}
					}
					if abHomeURL != "" {
						break
					}
				}
			}
		}
	}

	if !usedWellKnown {
		fallback := c.fallbackUserHomeURL()
		if principalURL == "" && fallback != "" {
			principalURL = fallback
		}
		if calHomeURL == "" && fallback != "" {
			calHomeURL = fallback
		}
		if abHomeURL == "" && fallback != "" {
			abHomeURL = fallback
		}
	}

	isZimbra := sawZimbra
	if !isZimbra && !usedWellKnown && principalURL != "" && calHomeURL != "" && strings.HasPrefix(c.parsedBase.Path, "/dav/") {
		if pu, pErr := url.Parse(principalURL); pErr == nil {
			calPath := ""
			if cu, cErr := url.Parse(calHomeURL); cErr == nil {
				calPath = cu.Path
			}
			zimbra10 := strings.HasPrefix(pu.Path, "/principals/users/") &&
				abHomeURL != "" &&
				strings.HasPrefix(calPath, "/dav/") &&
				sameURLPath(calHomeURL, abHomeURL)
			zimbraLegacy := strings.HasPrefix(pu.Path, "/dav/") &&
				!strings.Contains(strings.ToLower(pu.Path), "/principals/") &&
				sameURLPath(principalURL, calHomeURL)
			if zimbra10 || zimbraLegacy {
				isZimbra = true
			}
		}
	}

	return &DiscoveryResult{
		PrincipalURL:       principalURL,
		CalendarHomeURL:    calHomeURL,
		AddressBookHomeURL: abHomeURL,
		IsZimbra:           isZimbra,
	}, nil
}

func (c *Client) discoverHomes(ctx context.Context, principalURL string, sawZimbra *bool) (calHome, abHome string, err error) {
	homesBody := []byte(`<?xml version="1.0" encoding="utf-8"?>
<D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
  <D:prop>
    <C:calendar-home-set/>
    <CA:addressbook-home-set/>
  </D:prop>
</D:propfind>`)

	resp, raw, err := c.propfind(ctx, principalURL, "0", homesBody)
	if err != nil {
		return "", "", err
	}
	if hasZimbraHeader(resp) {
		*sawZimbra = true
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", "", fmt.Errorf("%w: http %d", ErrAuthFailed, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusMultiStatus {
		return "", "", fmt.Errorf("%w: principal propfind http %d", ErrConnectionFailed, resp.StatusCode)
	}

	ms, err := parseMultistatus(raw)
	if err != nil {
		return "", "", fmt.Errorf("%w: invalid principal multistatus", ErrConnectionFailed)
	}

	for _, r := range ms.Responses {
		for _, ps := range r.PropStats {
			if !propStatOK(ps.Status) {
				continue
			}
			if calHome == "" && ps.Prop.CalendarHomeSet != nil {
				for _, h := range ps.Prop.CalendarHomeSet.Hrefs {
					if trimmed := strings.TrimSpace(h); trimmed != "" {
						resolved, resErr := c.resolveSameOriginHTTPS(principalURL, trimmed)
						if resErr != nil {
							return "", "", resErr
						}
						calHome = resolved
						break
					}
				}
			}
			if abHome == "" && ps.Prop.AddressBookHomeSet != nil {
				for _, h := range ps.Prop.AddressBookHomeSet.Hrefs {
					if trimmed := strings.TrimSpace(h); trimmed != "" {
						resolved, resErr := c.resolveSameOriginHTTPS(principalURL, trimmed)
						if resErr != nil {
							return "", "", resErr
						}
						abHome = resolved
						break
					}
				}
			}
		}
	}
	return calHome, abHome, nil
}

func (c *Client) probeWellKnown(ctx context.Context, wkPath string, propBody []byte) (*http.Response, []byte, string, error) {
	currentURL := "https://" + c.parsedBase.Host + wkPath
	for hop := 0; hop <= maxWellKnownHops; hop++ {
		resp, raw, err := c.propfind(ctx, currentURL, "0", propBody)
		if err != nil {
			return nil, nil, currentURL, err
		}
		if !isRedirectStatus(resp.StatusCode) {
			return resp, raw, currentURL, nil
		}
		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if loc == "" {
			return nil, nil, currentURL, fmt.Errorf("%w: empty redirect location", ErrConnectionFailed)
		}
		nextURL, err := c.resolveSameOriginHTTPS(currentURL, loc)
		if err != nil {
			return nil, nil, currentURL, err
		}
		currentURL = nextURL
	}
	return nil, nil, currentURL, fmt.Errorf("%w: too many well-known redirects", ErrConnectionFailed)
}

func (c *Client) fallbackUserHomeURL() string {
	if c.username == "" {
		return ""
	}
	return strings.TrimRight(c.baseURL, "/") + "/" + url.PathEscape(c.username) + "/"
}

func effectiveHTTPSPort(u *url.URL) string {
	p := u.Port()
	if p == "" {
		return "443"
	}
	return p
}

func sameHTTPSOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, "https") || !strings.EqualFold(b.Scheme, "https") {
		return false
	}
	return strings.EqualFold(a.Hostname(), b.Hostname()) && effectiveHTTPSPort(a) == effectiveHTTPSPort(b)
}

func (c *Client) resolveSameOriginHTTPS(baseStr, refStr string) (string, error) {
	baseU, err := url.Parse(baseStr)
	if err != nil {
		return "", fmt.Errorf("%w: invalid base URL", ErrInvalidInput)
	}
	refU, err := url.Parse(strings.TrimSpace(refStr))
	if err != nil {
		return "", fmt.Errorf("%w: invalid reference URL", ErrConnectionFailed)
	}
	resolved := baseU.ResolveReference(refU)
	if !sameHTTPSOrigin(resolved, c.parsedBase) {
		return "", fmt.Errorf("%w: cross-host or non-https URL rejected", ErrConnectionFailed)
	}
	if resolved.User != nil {
		return "", fmt.Errorf("%w: embedded credentials rejected", ErrConnectionFailed)
	}
	resolved.Scheme = "https"
	return resolved.String(), nil
}

func (c *Client) propfind(ctx context.Context, targetURL, depth string, body []byte) (*http.Response, []byte, error) {
	headers := map[string]string{
		"Depth":        depth,
		"Content-Type": "application/xml; charset=utf-8",
	}
	return c.doRequest(ctx, "PROPFIND", targetURL, body, headers, true)
}

func (c *Client) report(ctx context.Context, targetURL, depth string, body []byte) (*http.Response, []byte, error) {
	headers := map[string]string{
		"Depth":        depth,
		"Content-Type": "application/xml; charset=utf-8",
	}
	return c.doRequest(ctx, "REPORT", targetURL, body, headers, true)
}

func (c *Client) doRequest(ctx context.Context, method, targetURL string, body []byte, headers map[string]string, sendAuth bool) (*http.Response, []byte, error) {
	u, err := url.Parse(targetURL)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: invalid request URL", ErrInvalidInput)
	}
	if !sameHTTPSOrigin(u, c.parsedBase) {
		return nil, nil, fmt.Errorf("%w: target URL must match configured HTTPS host", ErrConnectionFailed)
	}
	if u.User != nil {
		return nil, nil, fmt.Errorf("%w: embedded credentials are not allowed", ErrInvalidInput)
	}

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bodyReader)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: failed to build request", ErrInvalidInput)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if sendAuth && (c.username != "" || c.password != "") {
		req.SetBasicAuth(c.username, c.password)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, classifyTransportErr(err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxDAVResponseBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return resp, nil, fmt.Errorf("%w: %v", ErrConnectionFailed, readErr)
	}
	if int64(len(raw)) > maxDAVResponseBytes {
		return resp, nil, errResponseTooLarge
	}
	return resp, raw, nil
}

func classifyTransportErr(err error) error {
	if err == nil {
		return nil
	}
	inner := err
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		inner = urlErr.Err
	}
	if errors.Is(inner, context.Canceled) {
		return inner
	}
	if errors.Is(inner, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %v", ErrConnectionFailed, inner)
	}
	var netErr net.Error
	if errors.As(inner, &netErr) && netErr.Timeout() {
		return fmt.Errorf("%w: %v", ErrConnectionFailed, inner)
	}
	var certErr x509.CertificateInvalidError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	if errors.As(inner, &certErr) || errors.As(inner, &unknownAuth) || errors.As(inner, &hostErr) {
		return fmt.Errorf("%w: %v", ErrTLSFailed, inner)
	}
	lower := strings.ToLower(inner.Error())
	if strings.Contains(lower, "x509:") || strings.Contains(lower, "tls:") || strings.Contains(lower, "certificate") {
		return fmt.Errorf("%w: %v", ErrTLSFailed, inner)
	}
	return fmt.Errorf("%w: %v", ErrConnectionFailed, inner)
}

// ResourceHash returns the deterministic 32-char hex stem used for CalDAV/CardDAV item filenames.
func ResourceHash(uid string) string {
	sum := sha256.Sum256([]byte(uid))
	return hex.EncodeToString(sum[:16])
}

func containsControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasZimbraHeader(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Server")), "zimbra") {
		return true
	}
	for _, v := range resp.Header.Values("WWW-Authenticate") {
		if strings.Contains(strings.ToLower(v), "zimbra") {
			return true
		}
	}
	return false
}

func isRedirectStatus(code int) bool {
	return code == http.StatusMovedPermanently ||
		code == http.StatusFound ||
		code == http.StatusTemporaryRedirect ||
		code == http.StatusPermanentRedirect
}

func propStatOK(status string) bool {
	trimmed := strings.TrimSpace(status)
	if trimmed == "" {
		return true
	}
	return strings.Contains(trimmed, " 200 ") || strings.HasSuffix(trimmed, " 200")
}

func sanitizeCollectionName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		if unicode.IsControl(r) {
			continue
		}
		if r == '/' {
			b.WriteByte('-')
			continue
		}
		b.WriteRune(r)
	}
	s := strings.TrimSpace(b.String())
	if s == "." || s == ".." {
		return ""
	}
	return s
}

func joinCollectionURL(homeURL, segment string) (string, error) {
	u, err := url.Parse(homeURL)
	if err != nil {
		return "", fmt.Errorf("%w: invalid home URL", ErrInvalidInput)
	}
	baseEscaped := strings.TrimRight(u.EscapedPath(), "/")
	return u.Scheme + "://" + u.Host + baseEscaped + "/" + url.PathEscape(segment) + "/", nil
}

func joinResourceURL(colHref, filename string) (string, error) {
	u, err := url.Parse(colHref)
	if err != nil {
		return "", fmt.Errorf("%w: invalid collection href", ErrInvalidInput)
	}
	baseEscaped := strings.TrimRight(u.EscapedPath(), "/")
	return u.Scheme + "://" + u.Host + baseEscaped + "/" + url.PathEscape(filename), nil
}

func decodedLastSegment(href string) string {
	u, err := url.Parse(strings.TrimSpace(href))
	if err != nil {
		return ""
	}
	p := strings.Trim(u.EscapedPath(), "/")
	if p == "" {
		return ""
	}
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		p = p[idx+1:]
	}
	decoded, err := url.PathUnescape(p)
	if err != nil {
		return p
	}
	return decoded
}

func sameURLPath(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return strings.TrimRight(ua.Path, "/") == strings.TrimRight(ub.Path, "/")
}

func matchCollection(cols []Collection, names ...string) (Collection, bool) {
	for _, target := range names {
		if target == "" {
			continue
		}
		for _, col := range cols {
			if strings.EqualFold(col.DisplayName, target) || strings.EqualFold(decodedLastSegment(col.Href), target) {
				return col, true
			}
		}
	}
	return Collection{}, false
}

func extractUIDsFromComponentData(data string) []string {
	unfolded := strings.ReplaceAll(data, "\r\n ", "")
	unfolded = strings.ReplaceAll(unfolded, "\r\n\t", "")
	unfolded = strings.ReplaceAll(unfolded, "\n ", "")
	unfolded = strings.ReplaceAll(unfolded, "\n\t", "")

	var uids []string
	for _, line := range strings.Split(unfolded, "\n") {
		line = strings.TrimSuffix(line, "\r")
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		prop := line[:colon]
		if semi := strings.IndexByte(prop, ';'); semi >= 0 {
			prop = prop[:semi]
		}
		if strings.EqualFold(strings.TrimSpace(prop), "UID") {
			if val := strings.TrimSpace(line[colon+1:]); val != "" {
				uids = append(uids, val)
			}
		}
	}
	return uids
}

func addHrefStemUID(uids map[string]struct{}, href, ext string) {
	seg := decodedLastSegment(href)
	if len(seg) <= len(ext) || !strings.EqualFold(seg[len(seg)-len(ext):], ext) {
		return
	}
	stem := seg[:len(seg)-len(ext)]
	if stem == "" {
		return
	}
	if isHex32(stem) {
		uids[strings.ToLower(stem)] = struct{}{}
		return
	}
	uids[stem] = struct{}{}
}

func isHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	return true
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func parseMultistatus(raw []byte) (xmlMultistatus, error) {
	var ms xmlMultistatus
	if err := xml.Unmarshal(raw, &ms); err != nil {
		return ms, err
	}
	return ms, nil
}

type xmlMultistatus struct {
	Responses []xmlResponse `xml:"response"`
}

type xmlResponse struct {
	Href      string        `xml:"href"`
	PropStats []xmlPropStat `xml:"propstat"`
}

type xmlPropStat struct {
	Prop   xmlProp `xml:"prop"`
	Status string  `xml:"status"`
}

type xmlProp struct {
	DisplayName                   string                  `xml:"displayname"`
	GetETag                       string                  `xml:"getetag"`
	ResourceType                  xmlResourceType         `xml:"resourcetype"`
	SupportedCalendarComponentSet *xmlSupportedComponents `xml:"supported-calendar-component-set"`
	CurrentUserPrincipal          *xmlPrincipalProp       `xml:"current-user-principal"`
	CalendarHomeSet               *xmlHrefContainer       `xml:"calendar-home-set"`
	AddressBookHomeSet            *xmlHrefContainer       `xml:"addressbook-home-set"`
	CalendarData                  string                  `xml:"calendar-data"`
	AddressData                   string                  `xml:"address-data"`
}

type xmlSupportedComponents struct {
	Comps []xmlComp `xml:"comp"`
}

type xmlComp struct {
	Name string `xml:"name,attr"`
}

type xmlPrincipalProp struct {
	Href            string    `xml:"href"`
	Unauthenticated *struct{} `xml:"unauthenticated"`
}

type xmlHrefContainer struct {
	Hrefs []string `xml:"href"`
}

type xmlResourceType struct {
	Collection  *struct{} `xml:"collection"`
	Calendar    *struct{} `xml:"calendar"`
	AddressBook *struct{} `xml:"addressbook"`
}
