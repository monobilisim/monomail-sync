package ews

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultPort          = 443
	DefaultTimeout       = 60 * time.Second
	FindItemPageSize     = 500
	FindFolderPageSize   = 500
	DefaultMIMEBatchSize = 10
	maxSOAPResponseBytes = 128 << 20
)

var (
	ErrInvalidInput     = errors.New("invalid ews input")
	ErrConnectionFailed = errors.New("ews connection failed")
	ErrTLSFailed        = errors.New("ews tls failed")
	ErrAuthFailed       = errors.New("ews authentication failed")
	ErrServerBusy       = errors.New("ews server busy")
)

type Config struct {
	Server        string
	Port          int
	SkipTLSVerify bool
	Username      string
	Password      string
	Timeout       time.Duration
	RootCAs       *x509.CertPool
}

type MailFolder struct {
	ID          string
	ParentID    string
	DisplayName string
	IMAPPath    string
	TotalCount  int
	FolderClass string
}

type ItemSummary struct {
	ID         string
	MessageID  string
	ReceivedAt time.Time
	Size       int64
	IsRead     bool
}

type MIMEMessage struct {
	ID         string
	MessageID  string
	RawMIME    []byte
	ReceivedAt time.Time
	IsRead     bool
	Err        error
}

type Client struct {
	endpointURL string
	username    string
	password    string
	httpClient  *http.Client
}

func BuildEndpointURL(server string, port int) (string, error) {
	if strings.ContainsAny(server, "\r\n\x00") {
		return "", fmt.Errorf("%w: server address contains invalid characters", ErrInvalidInput)
	}
	raw := strings.TrimSpace(server)
	if raw == "" {
		return "", fmt.Errorf("%w: server address is required", ErrInvalidInput)
	}
	if strings.ContainsAny(raw, " \t") {
		return "", fmt.Errorf("%w: server address contains invalid characters", ErrInvalidInput)
	}

	if strings.HasPrefix(strings.ToLower(raw), "https://") {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return "", fmt.Errorf("%w: invalid ews url", ErrInvalidInput)
		}
		if u.User != nil {
			return "", fmt.Errorf("%w: embedded credentials are not allowed in ews url", ErrInvalidInput)
		}
		u.RawQuery = ""
		u.Fragment = ""
		if u.Path == "" || u.Path == "/" {
			u.Path = "/ews/exchange.asmx"
		}
		return u.String(), nil
	}
	if strings.HasPrefix(strings.ToLower(raw), "http://") {
		return "", fmt.Errorf("%w: plaintext http:// is not allowed for EWS (use https://)", ErrInvalidInput)
	}

	host := raw
	if h, pStr, err := net.SplitHostPort(raw); err == nil {
		p, pErr := strconv.Atoi(pStr)
		if pErr != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("%w: invalid port %q", ErrInvalidInput, pStr)
		}
		host = h
		port = p
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return "", fmt.Errorf("%w: server host is empty", ErrInvalidInput)
	}
	if port <= 0 {
		port = DefaultPort
	}
	if port > 65535 {
		return "", fmt.Errorf("%w: invalid port %d", ErrInvalidInput, port)
	}

	hostPort := host
	if strings.Contains(host, ":") {
		hostPort = "[" + host + "]"
	}
	if port != 443 {
		hostPort = net.JoinHostPort(host, strconv.Itoa(port))
	}
	return "https://" + hostPort + "/ews/exchange.asmx", nil
}

func NewClient(cfg Config) (*Client, error) {
	epURL, err := BuildEndpointURL(cfg.Server, cfg.Port)
	if err != nil {
		return nil, err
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
		endpointURL: epURL,
		username:    strings.TrimSpace(cfg.Username),
		password:    cfg.Password,
		httpClient: &http.Client{
			Transport: tr,
			Timeout:   timeout,
			// Never follow redirects automatically so Basic Auth credentials are not leaked.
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

func (c *Client) EndpointURL() string {
	return c.endpointURL
}

func (c *Client) CheckReachability(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.endpointURL, nil)
	if err != nil {
		return time.Since(start), fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return time.Since(start), classifyTransportErr(err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	// EWS returns 401/405/200 on unauthenticated HEAD when the service is reachable.
	if resp.StatusCode >= 500 {
		return time.Since(start), fmt.Errorf("%w: http %d", ErrConnectionFailed, resp.StatusCode)
	}
	return time.Since(start), nil
}

func (c *Client) ValidateCredentials(ctx context.Context) error {
	if c.username == "" || c.password == "" {
		return fmt.Errorf("%w: username and password are required", ErrInvalidInput)
	}
	body := soapEnvelope(`<m:GetFolder>
  <m:FolderShape><t:BaseShape>IdOnly</t:BaseShape></m:FolderShape>
  <m:FolderIds><t:DistinguishedFolderId Id="inbox"/></m:FolderIds>
</m:GetFolder>`)
	raw, err := c.doSOAP(ctx, body)
	if err != nil {
		return err
	}
	var env getFolderEnvelope
	if err := xml.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("%w: invalid ews response: %v", ErrConnectionFailed, err)
	}
	for _, msg := range env.Body.Response.Messages.Items {
		if msg.ResponseClass == "Success" {
			return nil
		}
		return fmt.Errorf("%w: %s %s", ErrAuthFailed, msg.ResponseCode, msg.MessageText)
	}
	return fmt.Errorf("%w: empty ews response", ErrConnectionFailed)
}

func (c *Client) ListMailFolders(ctx context.Context) ([]MailFolder, error) {
	wellKnown, rootID, err := c.resolveDistinguishedFolders(ctx)
	if err != nil {
		return nil, err
	}

	var all []MailFolder
	offset := 0
	for {
		body := soapEnvelope(fmt.Sprintf(`<m:FindFolder Traversal="Deep">
  <m:FolderShape>
    <t:BaseShape>IdOnly</t:BaseShape>
    <t:AdditionalProperties>
      <t:FieldURI FieldURI="folder:DisplayName"/>
      <t:FieldURI FieldURI="folder:ParentFolderId"/>
      <t:FieldURI FieldURI="folder:TotalCount"/>
      <t:FieldURI FieldURI="folder:FolderClass"/>
    </t:AdditionalProperties>
  </m:FolderShape>
  <m:IndexedPageFolderView MaxEntriesReturned="%d" Offset="%d" BasePoint="Beginning"/>
  <m:ParentFolderIds><t:DistinguishedFolderId Id="msgfolderroot"/></m:ParentFolderIds>
</m:FindFolder>`, FindFolderPageSize, offset))

		raw, err := c.doSOAP(ctx, body)
		if err != nil {
			return nil, err
		}
		var env findFolderEnvelope
		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("parse FindFolder: %w", err)
		}
		if len(env.Body.Response.Messages.Items) == 0 {
			break
		}
		msg := env.Body.Response.Messages.Items[0]
		if msg.ResponseClass != "Success" {
			return nil, fmt.Errorf("FindFolder failed: %s %s", msg.ResponseCode, msg.MessageText)
		}
		for _, f := range msg.RootFolder.Folders.MailFolders {
			fc := strings.TrimSpace(f.FolderClass)
			if fc != "" && !strings.HasPrefix(strings.ToUpper(fc), "IPF.NOTE") {
				continue
			}
			all = append(all, MailFolder{
				ID:          f.FolderID.ID,
				ParentID:    f.ParentFolderID.ID,
				DisplayName: strings.TrimSpace(f.DisplayName),
				TotalCount:  f.TotalCount,
				FolderClass: fc,
			})
		}
		if strings.EqualFold(msg.RootFolder.IncludesLastItemInRange, "true") || msg.RootFolder.IndexedPagingOffset <= offset {
			break
		}
		offset = msg.RootFolder.IndexedPagingOffset
	}

	byID := make(map[string]MailFolder, len(all))
	for _, f := range all {
		byID[f.ID] = f
	}

	skipIDs := make(map[string]bool)
	for _, f := range all {
		if f.ParentID == rootID && isExcludedSystemFolder(f.DisplayName) {
			skipIDs[f.ID] = true
		}
	}

	var resolvePath func(id string, depth int) (string, bool)
	resolvePath = func(id string, depth int) (string, bool) {
		if depth > 20 || id == "" || id == rootID {
			return "", false
		}
		if skipIDs[id] {
			return "", true
		}
		if mapped, ok := wellKnown[id]; ok {
			return mapped, false
		}
		f, ok := byID[id]
		if !ok {
			return "", false
		}
		name := sanitizeFolderSegment(f.DisplayName)
		if name == "" {
			return "", true
		}
		if f.ParentID == "" || f.ParentID == rootID {
			return name, false
		}
		parentPath, excluded := resolvePath(f.ParentID, depth+1)
		if excluded {
			return "", true
		}
		if parentPath == "" {
			return name, false
		}
		return parentPath + "/" + name, false
	}

	// Process well-known system folders first so user folders never shadow INBOX/Sent/Trash.
	sort.SliceStable(all, func(i, j int) bool {
		_, wi := wellKnown[all[i].ID]
		_, wj := wellKnown[all[j].ID]
		return wi && !wj
	})

	out := make([]MailFolder, 0, len(all))
	seenPaths := make(map[string]bool, len(all))
	for _, f := range all {
		p, excluded := resolvePath(f.ID, 0)
		if excluded || p == "" {
			continue
		}
		basePath := p
		for suffix := 2; seenPaths[strings.ToLower(p)]; suffix++ {
			p = fmt.Sprintf("%s (%d)", basePath, suffix)
		}
		seenPaths[strings.ToLower(p)] = true
		f.IMAPPath = p
		out = append(out, f)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].IMAPPath == "INBOX" {
			return true
		}
		if out[j].IMAPPath == "INBOX" {
			return false
		}
		return out[i].IMAPPath < out[j].IMAPPath
	})

	return out, nil
}

func (c *Client) ListFolderItems(ctx context.Context, folderID string) ([]ItemSummary, error) {
	escapedID := xmlEscape(folderID)
	var items []ItemSummary
	offset := 0

	for {
		body := soapEnvelope(fmt.Sprintf(`<m:FindItem Traversal="Shallow">
  <m:ItemShape>
    <t:BaseShape>IdOnly</t:BaseShape>
    <t:AdditionalProperties>
      <t:FieldURI FieldURI="item:DateTimeReceived"/>
      <t:FieldURI FieldURI="item:Size"/>
      <t:FieldURI FieldURI="message:InternetMessageId"/>
      <t:FieldURI FieldURI="message:IsRead"/>
    </t:AdditionalProperties>
  </m:ItemShape>
  <m:IndexedPageItemView MaxEntriesReturned="%d" Offset="%d" BasePoint="Beginning"/>
  <m:ParentFolderIds><t:FolderId Id="%s"/></m:ParentFolderIds>
</m:FindItem>`, FindItemPageSize, offset, escapedID))

		raw, err := c.doSOAP(ctx, body)
		if err != nil {
			return nil, err
		}
		var env findItemEnvelope
		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("parse FindItem: %w", err)
		}
		if len(env.Body.Response.Messages.Items) == 0 {
			break
		}
		msg := env.Body.Response.Messages.Items[0]
		if msg.ResponseClass != "Success" {
			return nil, fmt.Errorf("FindItem failed: %s %s", msg.ResponseCode, msg.MessageText)
		}

		for _, it := range msg.RootFolder.Items.AllItems() {
			if it.ItemID.ID == "" {
				continue
			}
			tVal, _ := time.Parse(time.RFC3339, strings.TrimSpace(it.DateTimeReceived))
			items = append(items, ItemSummary{
				ID:         it.ItemID.ID,
				MessageID:  NormalizeMessageID(it.InternetMessageID),
				ReceivedAt: tVal,
				Size:       it.Size,
				IsRead:     it.IsRead,
			})
		}

		if strings.EqualFold(msg.RootFolder.IncludesLastItemInRange, "true") || msg.RootFolder.IndexedPagingOffset <= offset {
			break
		}
		offset = msg.RootFolder.IndexedPagingOffset
	}

	return items, nil
}

func (c *Client) FetchMIMEBatch(ctx context.Context, itemIDs []string) ([]MIMEMessage, error) {
	if len(itemIDs) == 0 {
		return nil, nil
	}
	msgs, err := c.fetchMIMEBatchOnce(ctx, itemIDs)
	if err == nil {
		return msgs, nil
	}
	if len(itemIDs) == 1 || ctx.Err() != nil || errors.Is(err, ErrAuthFailed) {
		return nil, err
	}

	// Fall back to per-item fetch so a single malformed Exchange item does not fail the batch.
	out := make([]MIMEMessage, 0, len(itemIDs))
	for _, id := range itemIDs {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		single, sErr := c.fetchMIMEBatchOnce(ctx, []string{id})
		if sErr != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			out = append(out, MIMEMessage{ID: id, Err: sErr})
			continue
		}
		out = append(out, single...)
	}
	return out, nil
}

func (c *Client) fetchMIMEBatchOnce(ctx context.Context, itemIDs []string) ([]MIMEMessage, error) {
	var idBuf strings.Builder
	for _, id := range itemIDs {
		idBuf.WriteString(`<t:ItemId Id="`)
		idBuf.WriteString(xmlEscape(id))
		idBuf.WriteString(`"/>`)
	}

	body := soapEnvelope(`<m:GetItem>
  <m:ItemShape>
    <t:BaseShape>IdOnly</t:BaseShape>
    <t:IncludeMimeContent>true</t:IncludeMimeContent>
    <t:AdditionalProperties>
      <t:FieldURI FieldURI="item:DateTimeReceived"/>
      <t:FieldURI FieldURI="message:InternetMessageId"/>
      <t:FieldURI FieldURI="message:IsRead"/>
    </t:AdditionalProperties>
  </m:ItemShape>
  <m:ItemIds>` + idBuf.String() + `</m:ItemIds>
</m:GetItem>`)

	raw, err := c.doSOAP(ctx, body)
	if err != nil {
		return nil, err
	}
	var env getItemEnvelope
	if err := xml.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parse GetItem: %w", err)
	}

	res := make([]MIMEMessage, 0, len(itemIDs))
	for i, msg := range env.Body.Response.Messages.Items {
		fallbackID := ""
		if i < len(itemIDs) {
			fallbackID = itemIDs[i]
		}
		if msg.ResponseClass != "Success" {
			res = append(res, MIMEMessage{
				ID:  fallbackID,
				Err: fmt.Errorf("ews GetItem %s: %s", msg.ResponseCode, msg.MessageText),
			})
			continue
		}
		all := msg.Items.AllItems()
		if len(all) == 0 {
			res = append(res, MIMEMessage{ID: fallbackID, Err: errors.New("empty GetItem payload")})
			continue
		}
		it := all[0]
		decoded, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(it.MimeContent))
		if decErr != nil {
			res = append(res, MIMEMessage{ID: it.ItemID.ID, Err: fmt.Errorf("decode mime: %w", decErr)})
			continue
		}
		tVal, _ := time.Parse(time.RFC3339, strings.TrimSpace(it.DateTimeReceived))
		res = append(res, MIMEMessage{
			ID:         it.ItemID.ID,
			MessageID:  NormalizeMessageID(it.InternetMessageID),
			RawMIME:    decoded,
			ReceivedAt: tVal,
			IsRead:     it.IsRead,
		})
	}
	return res, nil
}

func (c *Client) resolveDistinguishedFolders(ctx context.Context) (map[string]string, string, error) {
	dist := []struct {
		ewsID    string
		imapName string
	}{
		{"msgfolderroot", ""},
		{"inbox", "INBOX"},
		{"sentitems", "Sent"},
		{"drafts", "Drafts"},
		{"deleteditems", "Trash"},
		{"junkemail", "Junk"},
	}

	var idXML strings.Builder
	for _, d := range dist {
		idXML.WriteString(`<t:DistinguishedFolderId Id="`)
		idXML.WriteString(d.ewsID)
		idXML.WriteString(`"/>`)
	}
	body := soapEnvelope(`<m:GetFolder>
  <m:FolderShape><t:BaseShape>IdOnly</t:BaseShape></m:FolderShape>
  <m:FolderIds>` + idXML.String() + `</m:FolderIds>
</m:GetFolder>`)

	raw, err := c.doSOAP(ctx, body)
	if err != nil {
		return nil, "", err
	}
	var env getFolderEnvelope
	if err := xml.Unmarshal(raw, &env); err != nil {
		return nil, "", fmt.Errorf("parse GetFolder: %w", err)
	}

	mapped := make(map[string]string, len(dist))
	rootID := ""
	for i, msg := range env.Body.Response.Messages.Items {
		if i >= len(dist) || msg.ResponseClass != "Success" || len(msg.Folders.MailFolders) == 0 {
			continue
		}
		fid := msg.Folders.MailFolders[0].FolderID.ID
		if dist[i].ewsID == "msgfolderroot" {
			rootID = fid
		} else if fid != "" {
			mapped[fid] = dist[i].imapName
		}
	}
	return mapped, rootID, nil
}

func (c *Client) doSOAP(ctx context.Context, body []byte) ([]byte, error) {
	var lastErr error
	backoffs := []time.Duration{0, 1 * time.Second, 2 * time.Second, 4 * time.Second}

	for attempt, wait := range backoffs {
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpointURL, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		req.Header.Set("Content-Type", "text/xml; charset=utf-8")
		req.SetBasicAuth(c.username, c.password)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = classifyTransportErr(err)
			if errors.Is(lastErr, ErrTLSFailed) {
				return nil, lastErr
			}
			continue
		}

		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxSOAPResponseBytes))
		_ = resp.Body.Close()

		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			return nil, fmt.Errorf("%w: unexpected http redirect %d", ErrConnectionFailed, resp.StatusCode)
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("%w: http %d", ErrAuthFailed, resp.StatusCode)
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout {
			lastErr = fmt.Errorf("%w: http %d", ErrServerBusy, resp.StatusCode)
			if attempt < len(backoffs)-1 {
				continue
			}
			return nil, lastErr
		}
		if readErr != nil {
			lastErr = fmt.Errorf("%w: %v", ErrConnectionFailed, readErr)
			continue
		}
		if bytes.Contains(raw, []byte("ErrorServerBusy")) || bytes.Contains(raw, []byte("ErrorExceededConnectionCount")) {
			lastErr = fmt.Errorf("%w: exchange throttling", ErrServerBusy)
			if attempt < len(backoffs)-1 {
				continue
			}
			return nil, lastErr
		}
		if resp.StatusCode >= 400 {
			snippet := strings.TrimSpace(string(raw))
			if len(snippet) > 240 {
				snippet = snippet[:240]
			}
			return nil, fmt.Errorf("%w: http %d (%s)", ErrConnectionFailed, resp.StatusCode, snippet)
		}
		return raw, nil
	}
	return nil, lastErr
}

func classifyTransportErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var certErr x509.CertificateInvalidError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	if errors.As(err, &certErr) || errors.As(err, &unknownAuth) || errors.As(err, &hostErr) {
		return fmt.Errorf("%w: %v", ErrTLSFailed, err)
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "x509:") || strings.Contains(lower, "tls:") || strings.Contains(lower, "certificate") {
		return fmt.Errorf("%w: %v", ErrTLSFailed, err)
	}
	return fmt.Errorf("%w: %v", ErrConnectionFailed, err)
}

func NormalizeMessageID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimPrefix(s, "<")
	s = strings.TrimSuffix(s, ">")
	return strings.ToLower(strings.TrimSpace(s))
}

func isExcludedSystemFolder(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch lower {
	case "conversation action settings",
		"quick step settings",
		"yammer root",
		"yammer kök",
		"feeds",
		"sync issues",
		"eşitleme sorunları",
		"externalcontacts",
		"gal contacts",
		"organizational contacts",
		"recipient cache",
		"peoplecentricconversation buddies",
		"suggested contacts",
		"giden kutusu",
		"outbox":
		return true
	default:
		return false
	}
}

func sanitizeFolderSegment(name string) string {
	s := strings.TrimSpace(name)
	s = strings.ReplaceAll(s, "/", "-")
	return s
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func soapEnvelope(inner string) []byte {
	return []byte(`<?xml version="1.0" encoding="utf-8"?>` +
		`<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" ` +
		`xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" ` +
		`xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">` +
		`<soap:Header><t:RequestServerVersion Version="Exchange2013_SP1"/></soap:Header>` +
		`<soap:Body>` + inner + `</soap:Body></soap:Envelope>`)
}

type xmlID struct {
	ID string `xml:"Id,attr"`
}

type xmlMailFolder struct {
	FolderID       xmlID  `xml:"FolderId"`
	ParentFolderID xmlID  `xml:"ParentFolderId"`
	DisplayName    string `xml:"DisplayName"`
	TotalCount     int    `xml:"TotalCount"`
	FolderClass    string `xml:"FolderClass"`
}

type xmlFoldersContainer struct {
	MailFolders []xmlMailFolder `xml:"Folder"`
}

type getFolderEnvelope struct {
	Body struct {
		Response struct {
			Messages struct {
				Items []struct {
					ResponseClass string              `xml:"ResponseClass,attr"`
					ResponseCode  string              `xml:"ResponseCode"`
					MessageText   string              `xml:"MessageText"`
					Folders       xmlFoldersContainer `xml:"Folders"`
				} `xml:"GetFolderResponseMessage"`
			} `xml:"ResponseMessages"`
		} `xml:"GetFolderResponse"`
	} `xml:"Body"`
}

type findFolderEnvelope struct {
	Body struct {
		Response struct {
			Messages struct {
				Items []struct {
					ResponseClass string `xml:"ResponseClass,attr"`
					ResponseCode  string `xml:"ResponseCode"`
					MessageText   string `xml:"MessageText"`
					RootFolder    struct {
						IndexedPagingOffset     int                 `xml:"IndexedPagingOffset,attr"`
						IncludesLastItemInRange string              `xml:"IncludesLastItemInRange,attr"`
						Folders                 xmlFoldersContainer `xml:"Folders"`
					} `xml:"RootFolder"`
				} `xml:"FindFolderResponseMessage"`
			} `xml:"ResponseMessages"`
		} `xml:"FindFolderResponse"`
	} `xml:"Body"`
}

type xmlMessageItem struct {
	ItemID            xmlID  `xml:"ItemId"`
	DateTimeReceived  string `xml:"DateTimeReceived"`
	Size              int64  `xml:"Size"`
	InternetMessageID string `xml:"InternetMessageId"`
	IsRead            bool   `xml:"IsRead"`
	MimeContent       string `xml:"MimeContent"`
}

type xmlItemsContainer struct {
	Messages         []xmlMessageItem `xml:"Message"`
	Items            []xmlMessageItem `xml:"Item"`
	MeetingRequests  []xmlMessageItem `xml:"MeetingRequest"`
	MeetingResponses []xmlMessageItem `xml:"MeetingResponse"`
	MeetingCancels   []xmlMessageItem `xml:"MeetingCancellation"`
	MeetingMessages  []xmlMessageItem `xml:"MeetingMessage"`
	PostItems        []xmlMessageItem `xml:"PostItem"`
}

func (c xmlItemsContainer) AllItems() []xmlMessageItem {
	out := make([]xmlMessageItem, 0, len(c.Messages)+len(c.Items)+len(c.MeetingRequests)+len(c.MeetingResponses)+len(c.MeetingCancels)+len(c.MeetingMessages)+len(c.PostItems))
	out = append(out, c.Messages...)
	out = append(out, c.Items...)
	out = append(out, c.MeetingRequests...)
	out = append(out, c.MeetingResponses...)
	out = append(out, c.MeetingCancels...)
	out = append(out, c.MeetingMessages...)
	out = append(out, c.PostItems...)
	return out
}

type findItemEnvelope struct {
	Body struct {
		Response struct {
			Messages struct {
				Items []struct {
					ResponseClass string `xml:"ResponseClass,attr"`
					ResponseCode  string `xml:"ResponseCode"`
					MessageText   string `xml:"MessageText"`
					RootFolder    struct {
						IndexedPagingOffset     int               `xml:"IndexedPagingOffset,attr"`
						IncludesLastItemInRange string            `xml:"IncludesLastItemInRange,attr"`
						Items                   xmlItemsContainer `xml:"Items"`
					} `xml:"RootFolder"`
				} `xml:"FindItemResponseMessage"`
			} `xml:"ResponseMessages"`
		} `xml:"FindItemResponse"`
	} `xml:"Body"`
}

type getItemEnvelope struct {
	Body struct {
		Response struct {
			Messages struct {
				Items []struct {
					ResponseClass string            `xml:"ResponseClass,attr"`
					ResponseCode  string            `xml:"ResponseCode"`
					MessageText   string            `xml:"MessageText"`
					Items         xmlItemsContainer `xml:"Items"`
				} `xml:"GetItemResponseMessage"`
			} `xml:"ResponseMessages"`
		} `xml:"GetItemResponse"`
	} `xml:"Body"`
}
