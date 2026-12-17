package syncer

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"imap-sync/internal/model"
)

func TestNewInitialStepsForScopeAndFailurePreservation(t *testing.T) {
	steps := NewInitialStepsForScope("tr", false, true, true)
	var keys []string
	for _, s := range steps {
		keys = append(keys, s.Key)
	}
	wantKeys := []string{"queued", "connecting", "scanning", "sync_calendar", "sync_contacts", "verifying", "result"}
	if strings.Join(keys, ",") != strings.Join(wantKeys, ",") {
		t.Fatalf("unexpected step keys: got %v, want %v", keys, wantKeys)
	}
	if steps[0].Status != "running" {
		t.Fatalf("expected queued step running, got %s", steps[0].Status)
	}

	full := NewInitialStepsForScope("en", true, true, true)
	now := time.Now().Unix()
	full = advanceStepsToPhase(full, "sync_mail", "INBOX", now)
	full = markStepFailed(full, "sync_mail", "mail: 1; OVERQUOTA", now)
	full = advanceStepsToPhase(full, "sync_calendar", "[Calendar] Calendar", now)

	stepMap := make(map[string]model.TaskStep, len(full))
	for _, s := range full {
		stepMap[s.Key] = s
	}
	if stepMap["sync_mail"].Status != "failed" {
		t.Fatalf("expected sync_mail to stay failed after advancing to sync_calendar, got %s", stepMap["sync_mail"].Status)
	}
	if stepMap["sync_calendar"].Status != "running" {
		t.Fatalf("expected sync_calendar running, got %s", stepMap["sync_calendar"].Status)
	}

	full = markStepCompleted(full, "sync_calendar", "", now)
	finalized := FinalizeSteps(full, model.TaskStatusError, "mail: 1, calendar: 0; OVERQUOTA", "en")
	finMap := make(map[string]model.TaskStep, len(finalized))
	for _, s := range finalized {
		finMap[s.Key] = s
	}
	if finMap["sync_mail"].Status != "failed" {
		t.Fatalf("expected FinalizeSteps to preserve failed sync_mail, got %s", finMap["sync_mail"].Status)
	}
	if finMap["sync_calendar"].Status != "completed" {
		t.Fatalf("expected FinalizeSteps to preserve completed sync_calendar, got %s", finMap["sync_calendar"].Status)
	}
	if finMap["sync_contacts"].Status != "skipped" {
		t.Fatalf("expected pending sync_contacts to become skipped, got %s", finMap["sync_contacts"].Status)
	}
	if finMap["verifying"].Status != "skipped" {
		t.Fatalf("expected pending verifying to become skipped, got %s", finMap["verifying"].Status)
	}
	if finMap["result"].Status != "failed" {
		t.Fatalf("expected result step failed, got %s", finMap["result"].Status)
	}

	// FinalizeSteps with TaskStatusDone must also preserve an already-failed step.
	donePreserved := FinalizeSteps(full, model.TaskStatusDone, "", "en")
	for _, s := range donePreserved {
		if s.Key == "sync_mail" && s.Status != "failed" {
			t.Fatalf("expected FinalizeSteps(Done) to preserve failed sync_mail, got %s", s.Status)
		}
		if s.Key == "sync_calendar" && s.Status != "completed" {
			t.Fatalf("expected FinalizeSteps(Done) to mark sync_calendar completed, got %s", s.Status)
		}
	}

	// ValidateTaskInputs scope and DestDAVURL checks.
	invalidScope := model.Task{
		SourceAccount:       "a@old.com",
		SourceServer:        "mail.old.com",
		SourceTLSMode:       model.TLSModeEWS,
		SourcePassword:      "p1",
		DestinationAccount:  "a@new.com",
		DestinationServer:   "mail.new.com",
		DestinationPassword: "p2",
	}
	if err := ValidateTaskInputs(invalidScope); err == nil {
		t.Fatal("expected ValidateTaskInputs to reject empty sync scope")
	}

	badDAVURL := invalidScope
	badDAVURL.SyncCalendar = true
	badDAVURL.DestDAVURL = "https://dav.new.com/dav/\nX-Evil: 1"
	if err := ValidateTaskInputs(badDAVURL); err == nil {
		t.Fatal("expected ValidateTaskInputs to reject control characters in DestDAVURL")
	}

	validCalOnlyExplicitDAV := model.Task{
		SourceAccount:       "a@old.com",
		SourceServer:        "mail.old.com",
		SourceTLSMode:       model.TLSModeEWS,
		SourcePassword:      "p1",
		DestinationAccount:  "a@new.com",
		DestinationPassword: "p2",
		SyncCalendar:        true,
		DestDAVURL:          "https://dav.new.com/dav/",
	}
	if err := ValidateTaskInputs(validCalOnlyExplicitDAV); err != nil {
		t.Fatalf("expected calendar-only task with DestDAVURL and empty DestinationServer to validate, got %v", err)
	}
}

type mockEWSDAVHarness struct {
	ewsSrv       *httptest.Server
	davSrv       *httptest.Server
	mu           sync.Mutex
	calPutCount  int
	abPutCount   int
	calItems     map[string]string
	abItems      map[string]string
	failFirstCal bool
	failedOnce   bool
	authAfterErr bool
	davAuthFail  bool
}

func newMockEWSDAVHarness(t *testing.T) *mockEWSDAVHarness {
	t.Helper()
	h := &mockEWSDAVHarness{
		calItems: make(map[string]string),
		abItems:  make(map[string]string),
	}

	ics1 := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:cal-uid-1\r\nSUMMARY:Sprint Planning\r\nDTSTART:20261218T090000Z\r\nDTEND:20261218T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	ics2 := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:cal-uid-2\r\nSUMMARY:Design Review\r\nDTSTART:20261219T110000Z\r\nDTEND:20261219T120000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	h.ewsSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")

		switch {
		case strings.Contains(body, "<m:GetFolder>") && strings.Contains(body, `Id="calendar"`):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:CalendarFolder><t:FolderId Id="cal-root"/></t:CalendarFolder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="deleted-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="msg-root"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
</m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:GetFolder>") && strings.Contains(body, `Id="contacts"`):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:ContactsFolder><t:FolderId Id="contacts-root"/></t:ContactsFolder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="deleted-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="msg-root"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
</m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:GetFolder>"):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="msg-root"/></t:Folder></m:Folders></m:GetFolderResponseMessage></m:ResponseMessages>
</m:GetFolderResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:FindFolder"):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindFolderResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="2" IncludesLastItemInRange="true"><t:Folders>
    <t:CalendarFolder><t:FolderId Id="cal-root"/><t:ParentFolderId Id="msg-root"/><t:DisplayName>Takvim</t:DisplayName><t:TotalCount>2</t:TotalCount><t:FolderClass>IPF.Appointment</t:FolderClass></t:CalendarFolder>
    <t:ContactsFolder><t:FolderId Id="contacts-root"/><t:ParentFolderId Id="msg-root"/><t:DisplayName>Kişiler</t:DisplayName><t:TotalCount>3</t:TotalCount><t:FolderClass>IPF.Contact</t:FolderClass></t:ContactsFolder>
  </t:Folders></m:RootFolder>
</m:FindFolderResponseMessage></m:ResponseMessages></m:FindFolderResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:FindItem") && strings.Contains(body, `Id="cal-root"`):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="2" IncludesLastItemInRange="true"><t:Items>
    <t:CalendarItem><t:ItemId Id="ev-1"/><t:UID>cal-uid-1</t:UID><t:Subject>Sprint Planning</t:Subject><t:Size>200</t:Size><t:CalendarItemType>Single</t:CalendarItemType></t:CalendarItem>
    <t:CalendarItem><t:ItemId Id="ev-2"/><t:UID>cal-uid-2</t:UID><t:Subject>Design Review</t:Subject><t:Size>200</t:Size><t:CalendarItemType>Single</t:CalendarItemType></t:CalendarItem>
  </t:Items></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:FindItem") && strings.Contains(body, `Id="contacts-root"`):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="3" IncludesLastItemInRange="true"><t:Items>
    <t:Contact><t:ItemId Id="c-1"/><t:ItemClass>IPM.Contact</t:ItemClass><t:DisplayName>Ayşe Yılmaz</t:DisplayName></t:Contact>
    <t:Contact><t:ItemId Id="c-2"/><t:ItemClass>IPM.Contact</t:ItemClass><t:DisplayName>Mehmet Kaya</t:DisplayName></t:Contact>
    <t:DistributionList><t:ItemId Id="dl-1"/><t:ItemClass>IPM.DistList</t:ItemClass><t:Subject>Ekip Listesi</t:Subject></t:DistributionList>
  </t:Items></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:GetItem>") && (strings.Contains(body, `Id="ev-1"`) || strings.Contains(body, `Id="ev-2"`)):
			var msgs strings.Builder
			if strings.Contains(body, `Id="ev-1"`) {
				msgs.WriteString(`<m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:CalendarItem><t:ItemId Id="ev-1"/><t:MimeContent>` + b64(ics1) + `</t:MimeContent><t:Subject>Sprint Planning</t:Subject><t:UID>cal-uid-1</t:UID></t:CalendarItem></m:Items></m:GetItemResponseMessage>`)
			}
			if strings.Contains(body, `Id="ev-2"`) {
				msgs.WriteString(`<m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:CalendarItem><t:ItemId Id="ev-2"/><t:MimeContent>` + b64(ics2) + `</t:MimeContent><t:Subject>Design Review</t:Subject><t:UID>cal-uid-2</t:UID></t:CalendarItem></m:Items></m:GetItemResponseMessage>`)
			}
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>`+msgs.String()+`</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:GetItem>") && (strings.Contains(body, `Id="c-1"`) || strings.Contains(body, `Id="c-2"`)):
			var msgs strings.Builder
			if strings.Contains(body, `Id="c-1"`) {
				msgs.WriteString(`<m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Contact><t:ItemId Id="c-1"/><t:DisplayName>Ayşe Yılmaz</t:DisplayName><t:GivenName>Ayşe</t:GivenName><t:Surname>Yılmaz</t:Surname><t:EmailAddresses><t:Entry Key="EmailAddress1">ayse@example.com</t:Entry></t:EmailAddresses></t:Contact></m:Items></m:GetItemResponseMessage>`)
			}
			if strings.Contains(body, `Id="c-2"`) {
				msgs.WriteString(`<m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Contact><t:ItemId Id="c-2"/><t:DisplayName>Mehmet Kaya</t:DisplayName><t:GivenName>Mehmet</t:GivenName><t:Surname>Kaya</t:Surname><t:EmailAddresses><t:Entry Key="EmailAddress1">mehmet@example.com</t:Entry></t:EmailAddresses></t:Contact></m:Items></m:GetItemResponseMessage>`)
			}
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>`+msgs.String()+`</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))

	h.davSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		authFail := h.davAuthFail
		h.mu.Unlock()
		if authFail {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		reqPath := r.URL.Path
		depth := r.Header.Get("Depth")
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)

		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			if reqPath == "/dav/" {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>/dav/</D:href><D:propstat><D:prop>
  <D:current-user-principal><D:href>/dav/ali@example.com/</D:href></D:current-user-principal>
</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
				return
			}
			if reqPath == "/dav/ali@example.com/" && depth == "0" {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
<D:response><D:href>/dav/ali@example.com/</D:href><D:propstat><D:prop>
  <C:calendar-home-set><D:href>/dav/ali@example.com/</D:href></C:calendar-home-set>
  <CA:addressbook-home-set><D:href>/dav/ali@example.com/</D:href></CA:addressbook-home-set>
</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
				return
			}
			if reqPath == "/dav/ali@example.com/" && depth == "1" {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
<D:response><D:href>/dav/ali@example.com/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
<D:response><D:href>/dav/ali@example.com/Calendar/</D:href><D:propstat><D:prop><D:displayname>Calendar</D:displayname><D:resourcetype><D:collection/><C:calendar/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
<D:response><D:href>/dav/ali@example.com/Contacts/</D:href><D:propstat><D:prop><D:displayname>Contacts</D:displayname><D:resourcetype><D:collection/><CA:addressbook/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`)
				return
			}
		case "REPORT":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			h.mu.Lock()
			var items map[string]string
			var tag string
			if strings.Contains(reqPath, "/Calendar/") {
				items = h.calItems
				tag = "C:calendar-data"
			} else {
				items = h.abItems
				tag = "CA:address-data"
			}
			var sb strings.Builder
			sb.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">`)
			for href, payload := range items {
				sb.WriteString(`<D:response><D:href>` + href + `</D:href><D:propstat><D:prop><D:getetag>"etag-1"</D:getetag><` + tag + `><![CDATA[` + payload + `]]></` + tag + `></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
			}
			sb.WriteString(`</D:multistatus>`)
			h.mu.Unlock()
			_, _ = io.WriteString(w, sb.String())
			return
		case http.MethodPut:
			if strings.Contains(reqPath, "/Calendar/") {
				h.mu.Lock()
				if h.failFirstCal && !h.failedOnce {
					h.failedOnce = true
					h.mu.Unlock()
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if h.authAfterErr && h.failedOnce {
					h.mu.Unlock()
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				h.calPutCount++
				h.calItems[reqPath] = body
				h.mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				return
			}
			if strings.Contains(reqPath, "/Contacts/") {
				h.mu.Lock()
				h.abPutCount++
				h.abItems[reqPath] = body
				h.mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				return
			}
		default:
			_ = path.Base(reqPath)
		}
		w.WriteHeader(http.StatusNotFound)
	}))

	t.Cleanup(func() {
		h.ewsSrv.Close()
		h.davSrv.Close()
	})
	return h
}

func (h *mockEWSDAVHarness) ewsHostPort() (string, int) {
	addr := strings.TrimPrefix(h.ewsSrv.URL, "https://")
	host, portStr, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(portStr)
	return host, port
}

func (h *mockEWSDAVHarness) rootPools() (*x509.CertPool, *x509.CertPool) {
	ewsPool := x509.NewCertPool()
	ewsPool.AddCert(h.ewsSrv.Certificate())
	davPool := x509.NewCertPool()
	davPool.AddCert(h.davSrv.Certificate())
	return ewsPool, davPool
}

func TestRunEWSMigrationCalendarAndContactsOnly(t *testing.T) {
	h := newMockEWSDAVHarness(t)
	ewsHost, ewsPort := h.ewsHostPort()
	ewsPool, davPool := h.rootPools()

	// Ensure no IMAP server is dialed by using an unreachable/closed port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	_, deadPortStr, _ := net.SplitHostPort(ln.Addr().String())
	deadPort, _ := strconv.Atoi(deadPortStr)
	_ = ln.Close()

	runner := NewImapsyncRunner(t.TempDir())
	runner.Language = "tr"
	runner.EWSRootCAs = ewsPool
	runner.DAVRootCAs = davPool

	task := model.Task{
		ID:                  101,
		SourceAccount:       "ali@example.com",
		SourcePassword:      "src-pass",
		SourceServer:        ewsHost,
		SourcePort:          ewsPort,
		SourceTLSMode:       model.TLSModeEWS,
		DestinationAccount:  "ali@example.com",
		DestinationPassword: "dst-pass",
		DestinationServer:   "127.0.0.1",
		DestinationPort:     deadPort,
		DestTLSMode:         model.TLSModeTLS,
		SyncMail:            false,
		SyncCalendar:        true,
		SyncContacts:        true,
		DestDAVURL:          h.davSrv.URL + "/dav/",
	}

	var updates []model.TaskProgress
	res := runner.Run(context.Background(), task, "task_101.log", func(p model.TaskProgress) {
		updates = append(updates, p)
	})

	if res.Status != model.TaskStatusDone || res.Phase != model.TaskPhaseCompleted {
		t.Fatalf("expected Done/completed, got status=%s phase=%s err=%q (%s)", res.Status, res.Phase, res.ErrorDetail, res.ErrorCategory)
	}
	if res.CalendarEventsCopied != 2 || res.ContactsCopied != 2 || res.MessagesCopied != 0 {
		t.Fatalf("unexpected counts: mail=%d cal=%d contacts=%d", res.MessagesCopied, res.CalendarEventsCopied, res.ContactsCopied)
	}
	if res.BytesTransferred <= 0 {
		t.Fatalf("expected positive BytesTransferred, got %d", res.BytesTransferred)
	}
	if len(updates) == 0 || updates[len(updates)-1].Percent != 100 {
		t.Fatalf("expected final progress percent 100, got %+v", updates)
	}
	lastPct := -1
	var sawCalPrefix, sawContactsPrefix bool
	for _, u := range updates {
		if u.Percent < lastPct {
			t.Fatalf("progress percent jumped backwards: %d -> %d", lastPct, u.Percent)
		}
		lastPct = u.Percent
		if strings.HasPrefix(u.CurrentFolder, "[Takvim] ") {
			sawCalPrefix = true
		}
		if strings.HasPrefix(u.CurrentFolder, "[Kişiler] ") {
			sawContactsPrefix = true
		}
	}
	if !sawCalPrefix || !sawContactsPrefix {
		t.Fatalf("expected [Takvim] and [Kişiler] prefixes in progress updates, got cal=%v contacts=%v", sawCalPrefix, sawContactsPrefix)
	}

	// Second run: deduplication must skip all 4 items with 0 PUT calls.
	h.mu.Lock()
	h.calPutCount = 0
	h.abPutCount = 0
	h.mu.Unlock()

	res2 := runner.Run(context.Background(), task, "task_101_run2.log", nil)
	if res2.Status != model.TaskStatusDone {
		t.Fatalf("expected second run Done, got status=%s err=%q", res2.Status, res2.ErrorDetail)
	}
	if res2.CalendarEventsCopied != 0 || res2.ContactsCopied != 0 || res2.MessagesCopied != 0 {
		t.Fatalf("expected 0 copied on second run, got mail=%d cal=%d contacts=%d", res2.MessagesCopied, res2.CalendarEventsCopied, res2.ContactsCopied)
	}
	h.mu.Lock()
	putsAfterSecond := h.calPutCount + h.abPutCount
	h.mu.Unlock()
	if putsAfterSecond != 0 {
		t.Fatalf("expected 0 PUTs on second run, got %d", putsAfterSecond)
	}

	// Verify Manager persists CalendarEventsCopied and ContactsCopied via CompleteTaskWithCounts.
	st := openTestStore(t)
	mgr := NewManager(st, runner, 1, runner.LogDir, WithLanguage("tr"))
	mgr.Start()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = mgr.Shutdown(shutCtx)
	}()

	// Clear DAV server items so Manager's run copies all 4 items again.
	h.mu.Lock()
	h.calItems = make(map[string]string)
	h.abItems = make(map[string]string)
	h.mu.Unlock()

	created, err := mgr.EnqueueTask(context.Background(), &model.Task{
		SourceAccount:       "ali@example.com",
		SourcePassword:      "src-pass",
		SourceServer:        fmt.Sprintf("%s:%d", ewsHost, ewsPort),
		SourcePort:          ewsPort,
		SourceTLSMode:       model.TLSModeEWS,
		DestinationAccount:  "ali@example.com",
		DestinationPassword: "dst-pass",
		DestinationServer:   "127.0.0.1",
		DestinationPort:     deadPort,
		DestTLSMode:         model.TLSModeTLS,
		SyncMail:            false,
		SyncCalendar:        true,
		SyncContacts:        true,
		DestDAVURL:          h.davSrv.URL + "/dav/",
	})
	if err != nil {
		t.Fatalf("EnqueueTask failed: %v", err)
	}
	if len(created.Steps) != 7 {
		t.Fatalf("expected 7 EWS scope steps on created task, got %d", len(created.Steps))
	}

	deadline := time.Now().Add(5 * time.Second)
	var persisted *model.Task
	for time.Now().Before(deadline) {
		got, gErr := st.GetTask(context.Background(), created.ID)
		if gErr == nil && got.Status == model.TaskStatusDone {
			persisted = got
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if persisted == nil {
		t.Fatal("timed out waiting for Manager task completion")
	}
	if persisted.CalendarEventsCopied != 2 || persisted.ContactsCopied != 2 || persisted.MessagesCopied != 0 {
		t.Fatalf("unexpected persisted counts: mail=%d cal=%d contacts=%d",
			persisted.MessagesCopied, persisted.CalendarEventsCopied, persisted.ContactsCopied)
	}
}

func TestRunEWSMigrationStageErrorIsolation(t *testing.T) {
	h := newMockEWSDAVHarness(t)
	h.failFirstCal = true
	ewsHost, ewsPort := h.ewsHostPort()
	ewsPool, davPool := h.rootPools()

	runner := NewImapsyncRunner(t.TempDir())
	runner.Language = "en"
	runner.EWSRootCAs = ewsPool
	runner.DAVRootCAs = davPool

	task := model.Task{
		ID:                  202,
		SourceAccount:       "ali@example.com",
		SourcePassword:      "src-pass",
		SourceServer:        ewsHost,
		SourcePort:          ewsPort,
		SourceTLSMode:       model.TLSModeEWS,
		DestinationAccount:  "ali@example.com",
		DestinationPassword: "dst-pass",
		DestDAVURL:          h.davSrv.URL + "/dav/",
		SyncMail:            false,
		SyncCalendar:        true,
		SyncContacts:        true,
	}

	res := runner.Run(context.Background(), task, "task_202.log", nil)
	if res.Status != model.TaskStatusError {
		t.Fatalf("expected TaskStatusError, got %s", res.Status)
	}
	if res.CalendarEventsCopied != 1 {
		t.Fatalf("expected 1 successful calendar event alongside 1 failed PUT, got %d", res.CalendarEventsCopied)
	}
	if res.ContactsCopied != 2 {
		t.Fatalf("expected contacts stage to still copy 2 contacts, got %d", res.ContactsCopied)
	}
	if !strings.Contains(res.ErrorDetail, "calendar: 1") || !strings.Contains(res.ErrorDetail, "contacts: 0") {
		t.Fatalf("expected per-stage summary in ErrorDetail, got %q", res.ErrorDetail)
	}

	stepMap := make(map[string]model.TaskStep, len(res.Steps))
	for _, s := range res.Steps {
		stepMap[s.Key] = s
	}
	if stepMap["sync_calendar"].Status != "failed" {
		t.Fatalf("expected sync_calendar step failed, got %s", stepMap["sync_calendar"].Status)
	}
	if stepMap["sync_contacts"].Status != "completed" {
		t.Fatalf("expected sync_contacts step completed, got %s", stepMap["sync_contacts"].Status)
	}
	if stepMap["result"].Status != "failed" {
		t.Fatalf("expected result step failed, got %s", stepMap["result"].Status)
	}

	// Auth failure on DAV aborts immediately with ErrorCategoryAuth.
	h.mu.Lock()
	h.davAuthFail = true
	h.mu.Unlock()
	authRes := runner.Run(context.Background(), task, "task_202_auth.log", nil)
	if authRes.Status != model.TaskStatusError || authRes.ErrorCategory != model.ErrorCategoryAuth {
		t.Fatalf("expected ErrorCategoryAuth on DAV 401, got status=%s cat=%s", authRes.Status, authRes.ErrorCategory)
	}
}

func TestRunEWSMigrationNonAuthFollowedByAuthAbortsWithAuth(t *testing.T) {
	// Verify stageErrTracker category priority promotion: unknown < system < network < tls < quota < auth.
	tr := &stageErrTracker{lang: "en"}
	tr.record(fmt.Errorf("unexpected glitch"), "unexpected glitch", 1)
	tr.record(fmt.Errorf("connection timed out"), "connection timed out", 1)
	tr.record(fmt.Errorf("Host2 OVERQUOTA: Mailbox is full"), "Host2 OVERQUOTA: Mailbox is full", 1)
	if out := tr.toOutcome(stageOutcome{key: "sync_mail", name: "mail"}, 0); out.errCat != model.ErrorCategoryQuota {
		t.Fatalf("expected promoted category quota, got %s", out.errCat)
	}
	tr.record(fmt.Errorf("dav authentication failed: http 401"), "dav authentication failed: http 401", 1)
	if out := tr.toOutcome(stageOutcome{key: "sync_mail", name: "mail"}, 0); out.errCat != model.ErrorCategoryAuth || !out.aborted {
		t.Fatalf("expected auth abort after earlier non-auth errors, got cat=%s aborted=%v", out.errCat, out.aborted)
	}

	h := newMockEWSDAVHarness(t)
	h.failFirstCal = true
	h.authAfterErr = true
	ewsHost, ewsPort := h.ewsHostPort()
	ewsPool, davPool := h.rootPools()

	runner := NewImapsyncRunner(t.TempDir())
	runner.Language = "en"
	runner.EWSRootCAs = ewsPool
	runner.DAVRootCAs = davPool

	task := model.Task{
		ID:                  303,
		SourceAccount:       "ali@example.com",
		SourcePassword:      "src-pass",
		SourceServer:        ewsHost,
		SourcePort:          ewsPort,
		SourceTLSMode:       model.TLSModeEWS,
		DestinationAccount:  "ali@example.com",
		DestinationPassword: "dst-pass",
		DestDAVURL:          h.davSrv.URL + "/dav/",
		SyncMail:            false,
		SyncCalendar:        true,
		SyncContacts:        true,
	}

	res := runner.Run(context.Background(), task, "task_303.log", nil)
	if res.Status != model.TaskStatusError {
		t.Fatalf("expected TaskStatusError, got %s", res.Status)
	}
	if res.ErrorCategory != model.ErrorCategoryAuth {
		t.Fatalf("expected ErrorCategoryAuth when 500 is followed by 401, got %s (detail=%q)", res.ErrorCategory, res.ErrorDetail)
	}
	if !strings.Contains(res.ErrorDetail, "401") && !strings.Contains(strings.ToLower(res.ErrorDetail), "auth") {
		t.Fatalf("expected fatal auth error detail, got %q", res.ErrorDetail)
	}
	if res.ContactsCopied != 0 {
		t.Fatalf("expected contacts stage not to run after calendar auth abort, got ContactsCopied=%d", res.ContactsCopied)
	}
	stepMap := make(map[string]model.TaskStep, len(res.Steps))
	for _, s := range res.Steps {
		stepMap[s.Key] = s
	}
	if stepMap["sync_calendar"].Status != "failed" {
		t.Fatalf("expected sync_calendar failed, got %s", stepMap["sync_calendar"].Status)
	}
	if stepMap["sync_contacts"].Status != "skipped" {
		t.Fatalf("expected sync_contacts skipped after calendar auth abort, got %s", stepMap["sync_contacts"].Status)
	}
}
