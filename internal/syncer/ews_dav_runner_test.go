package syncer

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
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
	ewsSrv           *httptest.Server
	davSrv           *httptest.Server
	mu               sync.Mutex
	isZimbra         bool
	calPutCount      int
	calRestPostCount int
	calRestPostURIs  []string
	abPutCount       int
	calItems         map[string]string
	abItems          map[string]string
	failFirstCal     bool
	failedOnce       bool
	authAfterErr     bool
	davAuthFail      bool
	propfindFallback bool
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
		isZimbra := h.isZimbra
		h.mu.Unlock()
		if isZimbra {
			w.Header().Set("WWW-Authenticate", `BASIC realm="Zimbra"`)
		}
		if authFail {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		base := "/caldav/"
		if isZimbra {
			base = "/dav/"
		}
		userHome := base + "ali@example.com/"
		calPath := userHome + "Calendar/"
		contactsPath := userHome + "Contacts/"

		reqPath := r.URL.Path
		depth := r.Header.Get("Depth")
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)

		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			if reqPath == base {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>`+base+`</D:href><D:propstat><D:prop>
  <D:current-user-principal><D:href>`+userHome+`</D:href></D:current-user-principal>
</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
				return
			}
			if reqPath == userHome && depth == "0" {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
<D:response><D:href>`+userHome+`</D:href><D:propstat><D:prop>
  <C:calendar-home-set><D:href>`+userHome+`</D:href></C:calendar-home-set>
  <CA:addressbook-home-set><D:href>`+userHome+`</D:href></CA:addressbook-home-set>
</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
				return
			}
			if reqPath == userHome && depth == "1" {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav">
<D:response><D:href>`+userHome+`</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
<D:response><D:href>`+calPath+`</D:href><D:propstat><D:prop><D:displayname>Calendar</D:displayname><D:resourcetype><D:collection/><C:calendar/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
<D:response><D:href>`+contactsPath+`</D:href><D:propstat><D:prop><D:displayname>Contacts</D:displayname><D:resourcetype><D:collection/><CA:addressbook/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`)
				return
			}
			if (reqPath == calPath || reqPath == contactsPath) && depth == "1" {
				h.mu.Lock()
				var items map[string]string
				if strings.Contains(reqPath, "/Calendar/") {
					items = h.calItems
				} else {
					items = h.abItems
				}
				var sb strings.Builder
				sb.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
				sb.WriteString(`<D:response><D:href>` + reqPath + `</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
				for href := range items {
					sb.WriteString(`<D:response><D:href>` + href + `</D:href><D:propstat><D:prop><D:getetag>"etag-1"</D:getetag><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
				}
				sb.WriteString(`</D:multistatus>`)
				h.mu.Unlock()
				_, _ = io.WriteString(w, sb.String())
				return
			}
		case "REPORT":
			h.mu.Lock()
			useFallback := h.propfindFallback
			h.mu.Unlock()
			if useFallback {
				w.WriteHeader(http.StatusNotImplemented)
				return
			}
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
		case http.MethodPost:
			if isZimbra && strings.HasPrefix(reqPath, "/home/ali@example.com/") && r.URL.RawQuery == "fmt=ics&resolve=skip" {
				uid := ""
				for _, line := range strings.Split(body, "\n") {
					line = strings.TrimSuffix(line, "\r")
					if strings.HasPrefix(line, "UID:") {
						uid = strings.TrimSpace(strings.TrimPrefix(line, "UID:"))
						break
					}
				}
				h.mu.Lock()
				if uid == "" {
					uid = fmt.Sprintf("post-%d", len(h.calItems)+1)
				}
				h.calRestPostCount++
				h.calRestPostURIs = append(h.calRestPostURIs, r.URL.RequestURI())
				h.calItems[calPath+uid+".ics"] = body
				h.mu.Unlock()
				w.WriteHeader(http.StatusOK)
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

func (h *mockEWSDAVHarness) davBasePath() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.isZimbra {
		return "/dav/"
	}
	return "/caldav/"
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
		DestDAVURL:          h.davSrv.URL + h.davBasePath(),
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
		DestDAVURL:          h.davSrv.URL + h.davBasePath(),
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
		DestDAVURL:          h.davSrv.URL + h.davBasePath(),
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
		DestDAVURL:          h.davSrv.URL + h.davBasePath(),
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

	// Finding #3: non-default collection names prefer folder.Path to avoid collisions.
	if got := davCollectionName("Projeler", "Ekip/Projeler", false); got != "Ekip/Projeler" {
		t.Fatalf("expected non-default collection to prefer Path, got %q", got)
	}
	if got := davCollectionName("Takvim", "Calendar", true); got != "Takvim" {
		t.Fatalf("expected default collection to prefer DisplayName, got %q", got)
	}

	// Finding #4: folder names containing auth keywords must not trigger auth abort when err != nil.
	if isAuthFatalError(errors.New("connection failed"), "invalid credentials", "en") {
		t.Fatal("expected non-auth err with auth-like msg/folder name NOT to trigger isAuthFatalError")
	}
}

func TestRunEWSMigrationConcurrentWorkersMonotonicProgress(t *testing.T) {
	const numEvents = 35
	const numContacts = 60
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			_, _ = io.WriteString(w, fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindFolderResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="2" IncludesLastItemInRange="true"><t:Folders>
    <t:CalendarFolder><t:FolderId Id="cal-root"/><t:ParentFolderId Id="msg-root"/><t:DisplayName>Calendar</t:DisplayName><t:TotalCount>%d</t:TotalCount><t:FolderClass>IPF.Appointment</t:FolderClass></t:CalendarFolder>
    <t:ContactsFolder><t:FolderId Id="contacts-root"/><t:ParentFolderId Id="msg-root"/><t:DisplayName>Contacts</t:DisplayName><t:TotalCount>%d</t:TotalCount><t:FolderClass>IPF.Contact</t:FolderClass></t:ContactsFolder>
  </t:Folders></m:RootFolder>
</m:FindFolderResponseMessage></m:ResponseMessages></m:FindFolderResponse></s:Body></s:Envelope>`, numEvents, numContacts))
		case strings.Contains(body, "<m:FindItem") && strings.Contains(body, `Id="cal-root"`):
			var items strings.Builder
			for i := 1; i <= numEvents; i++ {
				items.WriteString(fmt.Sprintf(`<t:CalendarItem><t:ItemId Id="ev-%d"/><t:UID>uid-ev-%d</t:UID><t:Subject>Event %d</t:Subject><t:Size>128</t:Size><t:CalendarItemType>Single</t:CalendarItemType></t:CalendarItem>`, i, i, i))
			}
			_, _ = io.WriteString(w, fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="%d" IncludesLastItemInRange="true"><t:Items>%s</t:Items></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`, numEvents, items.String()))
		case strings.Contains(body, "<m:FindItem") && strings.Contains(body, `Id="contacts-root"`):
			var items strings.Builder
			for i := 1; i <= numContacts; i++ {
				items.WriteString(fmt.Sprintf(`<t:Contact><t:ItemId Id="ct-%d"/><t:ItemClass>IPM.Contact</t:ItemClass><t:DisplayName>User %d</t:DisplayName></t:Contact>`, i, i))
			}
			_, _ = io.WriteString(w, fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="%d" IncludesLastItemInRange="true"><t:Items>%s</t:Items></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`, numContacts, items.String()))
		case strings.Contains(body, "<m:GetItem>") && strings.Contains(body, `Id="ev-`):
			var msgs strings.Builder
			for i := 1; i <= numEvents; i++ {
				idAttr := fmt.Sprintf(`Id="ev-%d"`, i)
				if strings.Contains(body, idAttr) {
					ics := fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:uid-ev-%d\r\nSUMMARY:Event %d\r\nDTSTART:20261220T090000Z\r\nDTEND:20261220T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", i, i)
					msgs.WriteString(fmt.Sprintf(`<m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:CalendarItem><t:ItemId Id="ev-%d"/><t:MimeContent>%s</t:MimeContent><t:Subject>Event %d</t:Subject><t:UID>uid-ev-%d</t:UID></t:CalendarItem></m:Items></m:GetItemResponseMessage>`, i, b64(ics), i, i))
				}
			}
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>`+msgs.String()+`</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:GetItem>") && strings.Contains(body, `Id="ct-`):
			var msgs strings.Builder
			for i := 1; i <= numContacts; i++ {
				idAttr := fmt.Sprintf(`Id="ct-%d"`, i)
				if strings.Contains(body, idAttr) {
					msgs.WriteString(fmt.Sprintf(`<m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Contact><t:ItemId Id="ct-%d"/><t:DisplayName>User %d</t:DisplayName><t:GivenName>User</t:GivenName><t:Surname>%d</t:Surname><t:EmailAddresses><t:Entry Key="EmailAddress1">u%d@example.com</t:Entry></t:EmailAddresses></t:Contact></m:Items></m:GetItemResponseMessage>`, i, i, i, i))
				}
			}
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>`+msgs.String()+`</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer ewsSrv.Close()

	h := newMockEWSDAVHarness(t)
	ewsPool := x509.NewCertPool()
	ewsPool.AddCert(ewsSrv.Certificate())
	_, davPool := h.rootPools()

	addr := strings.TrimPrefix(ewsSrv.URL, "https://")
	ewsHost, portStr, _ := net.SplitHostPort(addr)
	ewsPort, _ := strconv.Atoi(portStr)

	runner := NewImapsyncRunner(t.TempDir())
	runner.Language = "en"
	runner.EWSRootCAs = ewsPool
	runner.DAVRootCAs = davPool

	task := model.Task{
		ID:                  404,
		SourceAccount:       "ali@example.com",
		SourcePassword:      "src-pass",
		SourceServer:        ewsHost,
		SourcePort:          ewsPort,
		SourceTLSMode:       model.TLSModeEWS,
		DestinationAccount:  "ali@example.com",
		DestinationPassword: "dst-pass",
		DestDAVURL:          h.davSrv.URL + h.davBasePath(),
		SyncMail:            false,
		SyncCalendar:        true,
		SyncContacts:        true,
	}

	var (
		updMu   sync.Mutex
		updates []model.TaskProgress
	)
	res := runner.Run(context.Background(), task, "task_404.log", func(p model.TaskProgress) {
		updMu.Lock()
		updates = append(updates, p)
		updMu.Unlock()
	})
	if res.Status != model.TaskStatusDone {
		t.Fatalf("expected Done, got %s (%s)", res.Status, res.ErrorDetail)
	}
	if res.CalendarEventsCopied != numEvents || res.ContactsCopied != numContacts {
		t.Fatalf("expected cal=%d contacts=%d, got cal=%d contacts=%d", numEvents, numContacts, res.CalendarEventsCopied, res.ContactsCopied)
	}

	prevPct, prevDone := -1, -1
	for _, u := range updates {
		if u.Percent < prevPct {
			t.Fatalf("out-of-order Percent: %d -> %d", prevPct, u.Percent)
		}
		if u.MsgsDone < prevDone {
			t.Fatalf("out-of-order MsgsDone: %d -> %d", prevDone, u.MsgsDone)
		}
		prevPct = u.Percent
		prevDone = u.MsgsDone
	}
	if prevPct != 100 {
		t.Fatalf("expected final Percent 100, got %d", prevPct)
	}
}

func TestRunEWSMigrationPropfindFallbackHashDedup(t *testing.T) {
	h := newMockEWSDAVHarness(t)
	ewsHost, ewsPort := h.ewsHostPort()
	ewsPool, davPool := h.rootPools()

	runner := NewImapsyncRunner(t.TempDir())
	runner.Language = "en"
	runner.EWSRootCAs = ewsPool
	runner.DAVRootCAs = davPool

	task := model.Task{
		ID:                  505,
		SourceAccount:       "ali@example.com",
		SourcePassword:      "src-pass",
		SourceServer:        ewsHost,
		SourcePort:          ewsPort,
		SourceTLSMode:       model.TLSModeEWS,
		DestinationAccount:  "ali@example.com",
		DestinationPassword: "dst-pass",
		DestDAVURL:          h.davSrv.URL + h.davBasePath(),
		SyncMail:            false,
		SyncCalendar:        true,
		SyncContacts:        true,
	}

	res1 := runner.Run(context.Background(), task, "task_505_1.log", nil)
	if res1.Status != model.TaskStatusDone || res1.CalendarEventsCopied != 2 || res1.ContactsCopied != 2 {
		t.Fatalf("unexpected run1 result: %+v", res1)
	}

	// Switch DAV mock to REPORT 501 so ListCalendarUIDs / ListContactUIDs fall back to PROPFIND href hashes.
	h.mu.Lock()
	h.propfindFallback = true
	h.calPutCount = 0
	h.abPutCount = 0
	h.mu.Unlock()

	res2 := runner.Run(context.Background(), task, "task_505_2.log", nil)
	if res2.Status != model.TaskStatusDone {
		t.Fatalf("expected run2 Done on PROPFIND fallback, got %s (%s)", res2.Status, res2.ErrorDetail)
	}
	if res2.CalendarEventsCopied != 0 || res2.ContactsCopied != 0 {
		t.Fatalf("expected 0 copied on PROPFIND hash dedup, got cal=%d contacts=%d", res2.CalendarEventsCopied, res2.ContactsCopied)
	}
	h.mu.Lock()
	puts := h.calPutCount + h.abPutCount
	h.mu.Unlock()
	if puts != 0 {
		t.Fatalf("expected 0 PUTs on PROPFIND hash dedup, got %d", puts)
	}
}

func TestRunEWSMigrationMailOverquotaIsolatesAndContinuesDAV(t *testing.T) {
	raw1 := "Message-ID: <m1@example.com>\r\nSubject: First\r\n\r\nBody 1"
	raw2 := "Message-ID: <m2@example.com>\r\nSubject: Second\r\n\r\nBody 2"
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	h := newMockEWSDAVHarness(t)
	h.ewsSrv.Close()
	h.ewsSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")

		ics1 := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:cal-uid-1\r\nSUMMARY:E1\r\nDTSTART:20261218T090000Z\r\nDTEND:20261218T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		ics2 := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:cal-uid-2\r\nSUMMARY:E2\r\nDTSTART:20261219T110000Z\r\nDTEND:20261219T120000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

		switch {
		case strings.Contains(body, "<m:GetFolder>") && strings.Contains(body, `Id="msgfolderroot"`):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="root-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="inbox-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="sent-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
</m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:GetFolder>") && strings.Contains(body, `Id="calendar"`):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:CalendarFolder><t:FolderId Id="cal-root"/></t:CalendarFolder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="deleted-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="root-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
</m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:GetFolder>") && strings.Contains(body, `Id="contacts"`):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:ContactsFolder><t:FolderId Id="contacts-root"/></t:ContactsFolder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="deleted-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="root-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
</m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:GetFolder>"):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="root-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage></m:ResponseMessages>
</m:GetFolderResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:FindFolder"):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindFolderResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="4" IncludesLastItemInRange="true"><t:Folders>
    <t:Folder><t:FolderId Id="inbox-id"/><t:ParentFolderId Id="root-id"/><t:DisplayName>Inbox</t:DisplayName><t:TotalCount>1</t:TotalCount><t:FolderClass>IPF.Note</t:FolderClass></t:Folder>
    <t:Folder><t:FolderId Id="sent-id"/><t:ParentFolderId Id="root-id"/><t:DisplayName>Sent</t:DisplayName><t:TotalCount>1</t:TotalCount><t:FolderClass>IPF.Note</t:FolderClass></t:Folder>
    <t:CalendarFolder><t:FolderId Id="cal-root"/><t:ParentFolderId Id="root-id"/><t:DisplayName>Calendar</t:DisplayName><t:TotalCount>2</t:TotalCount><t:FolderClass>IPF.Appointment</t:FolderClass></t:CalendarFolder>
    <t:ContactsFolder><t:FolderId Id="contacts-root"/><t:ParentFolderId Id="root-id"/><t:DisplayName>Contacts</t:DisplayName><t:TotalCount>2</t:TotalCount><t:FolderClass>IPF.Contact</t:FolderClass></t:ContactsFolder>
  </t:Folders></m:RootFolder>
</m:FindFolderResponseMessage></m:ResponseMessages></m:FindFolderResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:FindItem") && strings.Contains(body, `Id="inbox-id"`):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="1" IncludesLastItemInRange="true"><t:Items>
    <t:Message><t:ItemId Id="m-1"/><t:DateTimeReceived>2026-12-01T10:00:00Z</t:DateTimeReceived><t:Size>64</t:Size><t:InternetMessageId>&lt;m1@example.com&gt;</t:InternetMessageId><t:IsRead>true</t:IsRead></t:Message>
  </t:Items></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:FindItem") && strings.Contains(body, `Id="sent-id"`):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="1" IncludesLastItemInRange="true"><t:Items>
    <t:Message><t:ItemId Id="m-2"/><t:DateTimeReceived>2026-12-02T10:00:00Z</t:DateTimeReceived><t:Size>64</t:Size><t:InternetMessageId>&lt;m2@example.com&gt;</t:InternetMessageId><t:IsRead>true</t:IsRead></t:Message>
  </t:Items></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:FindItem") && strings.Contains(body, `Id="cal-root"`):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="2" IncludesLastItemInRange="true"><t:Items>
    <t:CalendarItem><t:ItemId Id="ev-1"/><t:UID>cal-uid-1</t:UID><t:Subject>E1</t:Subject><t:Size>100</t:Size><t:CalendarItemType>Single</t:CalendarItemType></t:CalendarItem>
    <t:CalendarItem><t:ItemId Id="ev-2"/><t:UID>cal-uid-2</t:UID><t:Subject>E2</t:Subject><t:Size>100</t:Size><t:CalendarItemType>Single</t:CalendarItemType></t:CalendarItem>
  </t:Items></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:FindItem") && strings.Contains(body, `Id="contacts-root"`):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="2" IncludesLastItemInRange="true"><t:Items>
    <t:Contact><t:ItemId Id="c-1"/><t:ItemClass>IPM.Contact</t:ItemClass><t:DisplayName>Ayşe Yılmaz</t:DisplayName></t:Contact>
    <t:Contact><t:ItemId Id="c-2"/><t:ItemClass>IPM.Contact</t:ItemClass><t:DisplayName>Mehmet Kaya</t:DisplayName></t:Contact>
  </t:Items></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:GetItem>") && strings.Contains(body, `Id="m-`):
			var msgs strings.Builder
			if strings.Contains(body, `Id="m-1"`) {
				msgs.WriteString(`<m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Message><t:ItemId Id="m-1"/><t:MimeContent>` + b64(raw1) + `</t:MimeContent><t:DateTimeReceived>2026-12-01T10:00:00Z</t:DateTimeReceived><t:InternetMessageId>&lt;m1@example.com&gt;</t:InternetMessageId><t:IsRead>true</t:IsRead></t:Message></m:Items></m:GetItemResponseMessage>`)
			}
			if strings.Contains(body, `Id="m-2"`) {
				msgs.WriteString(`<m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Message><t:ItemId Id="m-2"/><t:MimeContent>` + b64(raw2) + `</t:MimeContent><t:DateTimeReceived>2026-12-02T10:00:00Z</t:DateTimeReceived><t:InternetMessageId>&lt;m2@example.com&gt;</t:InternetMessageId><t:IsRead>true</t:IsRead></t:Message></m:Items></m:GetItemResponseMessage>`)
			}
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>`+msgs.String()+`</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:GetItem>") && strings.Contains(body, `Id="ev-`):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:CalendarItem><t:ItemId Id="ev-1"/><t:MimeContent>`+b64(ics1)+`</t:MimeContent><t:Subject>E1</t:Subject><t:UID>cal-uid-1</t:UID></t:CalendarItem></m:Items></m:GetItemResponseMessage>
  <m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:CalendarItem><t:ItemId Id="ev-2"/><t:MimeContent>`+b64(ics2)+`</t:MimeContent><t:Subject>E2</t:Subject><t:UID>cal-uid-2</t:UID></t:CalendarItem></m:Items></m:GetItemResponseMessage>
</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:GetItem>") && strings.Contains(body, `Id="c-`):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Contact><t:ItemId Id="c-1"/><t:DisplayName>Ayşe Yılmaz</t:DisplayName><t:EmailAddresses><t:Entry Key="EmailAddress1">ayse@example.com</t:Entry></t:EmailAddresses></t:Contact></m:Items></m:GetItemResponseMessage>
  <m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Contact><t:ItemId Id="c-2"/><t:DisplayName>Mehmet Kaya</t:DisplayName><t:EmailAddresses><t:Entry Key="EmailAddress1">mehmet@example.com</t:Entry></t:EmailAddresses></t:Contact></m:Items></m:GetItemResponseMessage>
</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))

	// Fake IMAP server that returns OVERQUOTA on APPEND and records selected folders.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen imap: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var (
		imapMu          sync.Mutex
		selectedFolders []string
	)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				_, _ = io.WriteString(c, "* OK Ready\r\n")
				for {
					line, rErr := r.ReadString('\n')
					if rErr != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					parts := strings.SplitN(line, " ", 3)
					if len(parts) < 2 {
						continue
					}
					tag, cmd := parts[0], strings.ToUpper(parts[1])
					rest := ""
					if len(parts) > 2 {
						rest = parts[2]
					}
					switch cmd {
					case "CAPABILITY":
						_, _ = io.WriteString(c, "* CAPABILITY IMAP4rev1 LITERAL+\r\n"+tag+" OK CAPABILITY\r\n")
					case "LOGIN":
						_, _ = io.WriteString(c, tag+" OK LOGIN\r\n")
					case "LIST":
						_, _ = io.WriteString(c, "* LIST () \"/\" \"INBOX\"\r\n* LIST () \"/\" \"Sent\"\r\n"+tag+" OK LIST\r\n")
					case "SELECT", "EXAMINE":
						folder := strings.Trim(strings.TrimSpace(rest), "\"")
						imapMu.Lock()
						selectedFolders = append(selectedFolders, folder)
						imapMu.Unlock()
						_, _ = io.WriteString(c, "* 0 EXISTS\r\n"+tag+" OK SELECT\r\n")
					case "APPEND":
						openIdx := strings.LastIndex(line, "{")
						closeIdx := strings.LastIndex(line, "}")
						if openIdx >= 0 && closeIdx > openIdx {
							sizeStr := strings.TrimSuffix(line[openIdx+1:closeIdx], "+")
							n, _ := strconv.Atoi(sizeStr)
							if !strings.HasSuffix(line[openIdx+1:closeIdx], "+") {
								_, _ = io.WriteString(c, "+ Ready\r\n")
							}
							buf := make([]byte, n)
							_, _ = io.ReadFull(r, buf)
							_, _ = r.ReadString('\n')
						}
						_, _ = io.WriteString(c, tag+" NO [OVERQUOTA] Mailbox is full\r\n")
					case "LOGOUT":
						_, _ = io.WriteString(c, "* BYE\r\n"+tag+" OK LOGOUT\r\n")
						return
					default:
						_, _ = io.WriteString(c, tag+" OK\r\n")
					}
				}
			}(conn)
		}
	}()

	_, imapPortStr, _ := net.SplitHostPort(ln.Addr().String())
	imapPort, _ := strconv.Atoi(imapPortStr)
	ewsHost, ewsPort := h.ewsHostPort()
	ewsPool, davPool := h.rootPools()

	runner := NewImapsyncRunner(t.TempDir())
	runner.Language = "en"
	runner.EWSRootCAs = ewsPool
	runner.DAVRootCAs = davPool

	task := model.Task{
		ID:                  606,
		SourceAccount:       "ali@example.com",
		SourcePassword:      "src-pass",
		SourceServer:        ewsHost,
		SourcePort:          ewsPort,
		SourceTLSMode:       model.TLSModeEWS,
		DestinationAccount:  "ali@example.com",
		DestinationPassword: "dst-pass",
		DestinationServer:   "127.0.0.1",
		DestinationPort:     imapPort,
		DestTLSMode:         model.TLSModeNone,
		DestDAVURL:          h.davSrv.URL + h.davBasePath(),
		SyncMail:            true,
		SyncCalendar:        true,
		SyncContacts:        true,
	}

	res := runner.Run(context.Background(), task, "task_606.log", nil)
	if res.Status != model.TaskStatusError || res.ErrorCategory != model.ErrorCategoryQuota {
		t.Fatalf("expected TaskStatusError with ErrorCategoryQuota, got status=%s cat=%s detail=%q", res.Status, res.ErrorCategory, res.ErrorDetail)
	}
	if res.CalendarEventsCopied != 2 || res.ContactsCopied != 2 {
		t.Fatalf("expected calendar=2 and contacts=2 to succeed after mail OVERQUOTA, got cal=%d contacts=%d", res.CalendarEventsCopied, res.ContactsCopied)
	}

	imapMu.Lock()
	selectedCopy := append([]string(nil), selectedFolders...)
	imapMu.Unlock()
	for _, f := range selectedCopy {
		if strings.EqualFold(f, "Sent") {
			t.Fatalf("expected folder 2 (Sent) NOT to be processed after OVERQUOTA in INBOX, selected=%v", selectedCopy)
		}
	}

	stepMap := make(map[string]model.TaskStep, len(res.Steps))
	for _, s := range res.Steps {
		stepMap[s.Key] = s
	}
	if stepMap["sync_mail"].Status != "failed" {
		t.Fatalf("expected sync_mail failed, got %s", stepMap["sync_mail"].Status)
	}
	if stepMap["sync_calendar"].Status != "completed" || stepMap["sync_contacts"].Status != "completed" {
		t.Fatalf("expected calendar and contacts completed, got cal=%s contacts=%s", stepMap["sync_calendar"].Status, stepMap["sync_contacts"].Status)
	}

	if !isMailboxStorageQuotaErr(errors.New("NO [OVERQUOTA] quota exceeded")) {
		t.Fatal("expected OVERQUOTA to match isMailboxStorageQuotaErr")
	}
	if !isMailboxStorageQuotaErr(errors.New("Mailbox is full")) {
		t.Fatal("expected Mailbox is full to match isMailboxStorageQuotaErr")
	}
	if isMailboxStorageQuotaErr(errors.New("maximum message size exceeded")) {
		t.Fatal("expected maximum message size exceeded NOT to match isMailboxStorageQuotaErr")
	}
	if isMailboxStorageQuotaErr(errors.New("too many simultaneous connections")) {
		t.Fatal("expected too many simultaneous connections NOT to match isMailboxStorageQuotaErr")
	}
}

func TestRunEWSMigrationZimbraUsesRESTCalendarImport(t *testing.T) {
	h := newMockEWSDAVHarness(t)
	h.mu.Lock()
	h.isZimbra = true
	h.mu.Unlock()

	ewsHost, ewsPort := h.ewsHostPort()
	ewsPool, davPool := h.rootPools()
	logDir := t.TempDir()

	runner := NewImapsyncRunner(logDir)
	runner.Language = "en"
	runner.EWSRootCAs = ewsPool
	runner.DAVRootCAs = davPool

	task := model.Task{
		ID:                  707,
		SourceAccount:       "ali@example.com",
		SourcePassword:      "src-pass",
		SourceServer:        ewsHost,
		SourcePort:          ewsPort,
		SourceTLSMode:       model.TLSModeEWS,
		DestinationAccount:  "ali@example.com",
		DestinationPassword: "dst-pass",
		DestDAVURL:          h.davSrv.URL + h.davBasePath(),
		SyncMail:            false,
		SyncCalendar:        true,
		SyncContacts:        true,
	}

	res := runner.Run(context.Background(), task, "task_707_1.log", nil)
	if res.Status != model.TaskStatusDone {
		t.Fatalf("expected Done, got status=%s err=%q", res.Status, res.ErrorDetail)
	}
	if res.CalendarEventsCopied != 2 || res.ContactsCopied != 2 {
		t.Fatalf("expected cal=2 contacts=2, got cal=%d contacts=%d", res.CalendarEventsCopied, res.ContactsCopied)
	}

	h.mu.Lock()
	calPuts := h.calPutCount
	calPosts := h.calRestPostCount
	postURIs := append([]string(nil), h.calRestPostURIs...)
	abPuts := h.abPutCount
	h.mu.Unlock()

	if calPuts != 0 {
		t.Fatalf("expected 0 CalDAV PUTs on Zimbra target, got %d", calPuts)
	}
	if calPosts != 2 {
		t.Fatalf("expected 2 Zimbra REST POSTs, got %d", calPosts)
	}
	for _, uri := range postURIs {
		if uri != "/home/ali@example.com/Calendar?fmt=ics&resolve=skip" {
			t.Fatalf("unexpected Zimbra REST URI: %q", uri)
		}
	}
	if abPuts != 2 {
		t.Fatalf("expected 2 CardDAV PUTs for contacts, got %d", abPuts)
	}

	logBytes, err := os.ReadFile(filepath.Join(logDir, "task_707_1.log"))
	if err != nil {
		t.Fatalf("read task log: %v", err)
	}
	if !strings.Contains(string(logBytes), "Zimbra target detected: using REST calendar import to suppress meeting invite emails") {
		t.Fatalf("expected Zimbra REST mode log line, got:\n%s", string(logBytes))
	}

	// Second run must skip existing calendar events and contacts with 0 REST POSTs and 0 PUTs.
	h.mu.Lock()
	h.calPutCount = 0
	h.calRestPostCount = 0
	h.abPutCount = 0
	h.mu.Unlock()

	res2 := runner.Run(context.Background(), task, "task_707_2.log", nil)
	if res2.Status != model.TaskStatusDone {
		t.Fatalf("expected second run Done, got status=%s err=%q", res2.Status, res2.ErrorDetail)
	}
	if res2.CalendarEventsCopied != 0 || res2.ContactsCopied != 0 {
		t.Fatalf("expected 0 copied on second run, got cal=%d contacts=%d", res2.CalendarEventsCopied, res2.ContactsCopied)
	}

	h.mu.Lock()
	calPuts2 := h.calPutCount
	calPosts2 := h.calRestPostCount
	abPuts2 := h.abPutCount
	h.mu.Unlock()

	if calPosts2 != 0 || calPuts2 != 0 || abPuts2 != 0 {
		t.Fatalf("expected 0 uploads on second run, got restPosts=%d calPuts=%d abPuts=%d", calPosts2, calPuts2, abPuts2)
	}
}

func TestRunEWSContactsPreFilterAndPhotoWarn(t *testing.T) {
	var (
		mu             sync.Mutex
		getItemCalls   int
		getAttachCalls int
		abItems        = map[string]string{}
	)

	ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")

		switch {
		case strings.Contains(body, "<m:GetFolder>"):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:ContactsFolder><t:FolderId Id="contacts-root"/></t:ContactsFolder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="deleted-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="msg-root"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
</m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:FindFolder"):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindFolderResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="1" IncludesLastItemInRange="true"><t:Folders>
    <t:ContactsFolder><t:FolderId Id="contacts-root"/><t:ParentFolderId Id="msg-root"/><t:DisplayName>Contacts</t:DisplayName><t:TotalCount>1</t:TotalCount><t:FolderClass>IPF.Contact</t:FolderClass></t:ContactsFolder>
  </t:Folders></m:RootFolder>
</m:FindFolderResponseMessage></m:ResponseMessages></m:FindFolderResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:FindItem"):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="1" IncludesLastItemInRange="true"><t:Items>
    <t:Contact><t:ItemId Id="c-photo-1"/><t:ItemClass>IPM.Contact</t:ItemClass><t:DisplayName>Zeynep Demir</t:DisplayName></t:Contact>
  </t:Items></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:GetItem>"):
			mu.Lock()
			getItemCalls++
			mu.Unlock()
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetItemResponseMessage ResponseClass="Success"><m:Items>
    <t:Contact>
      <t:ItemId Id="c-photo-1"/><t:DisplayName>Zeynep Demir</t:DisplayName>
      <t:HasPicture>true</t:HasPicture>
      <t:Attachments><t:FileAttachment><t:AttachmentId Id="att-1"/><t:Size>64</t:Size><t:IsContactPhoto>true</t:IsContactPhoto></t:FileAttachment></t:Attachments>
    </t:Contact>
  </m:Items></m:GetItemResponseMessage>
</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:GetAttachment>"):
			mu.Lock()
			getAttachCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer ewsSrv.Close()

	davSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			switch r.URL.Path {
			case "/caldav/":
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/caldav/</D:href><D:propstat><D:prop><D:current-user-principal><D:href>/caldav/u/</D:href></D:current-user-principal></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
			case "/caldav/u/":
				if r.Header.Get("Depth") == "0" {
					_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:" xmlns:CA="urn:ietf:params:xml:ns:carddav"><D:response><D:href>/caldav/u/</D:href><D:propstat><D:prop><CA:addressbook-home-set><D:href>/caldav/u/</D:href></CA:addressbook-home-set></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
				} else {
					_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:" xmlns:CA="urn:ietf:params:xml:ns:carddav"><D:response><D:href>/caldav/u/Contacts/</D:href><D:propstat><D:prop><D:displayname>Contacts</D:displayname><D:resourcetype><D:collection/><CA:addressbook/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
				}
			default:
				mu.Lock()
				var sb strings.Builder
				sb.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/caldav/u/Contacts/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
				for href := range abItems {
					sb.WriteString(`<D:response><D:href>` + href + `</D:href><D:propstat><D:prop><D:getetag>"e1"</D:getetag><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
				}
				sb.WriteString(`</D:multistatus>`)
				mu.Unlock()
				_, _ = io.WriteString(w, sb.String())
			}
		case "REPORT":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			mu.Lock()
			var sb strings.Builder
			sb.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:" xmlns:CA="urn:ietf:params:xml:ns:carddav">`)
			for href, data := range abItems {
				sb.WriteString(`<D:response><D:href>` + href + `</D:href><D:propstat><D:prop><D:getetag>"e1"</D:getetag><CA:address-data><![CDATA[` + data + `]]></CA:address-data></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
			}
			sb.WriteString(`</D:multistatus>`)
			mu.Unlock()
			_, _ = io.WriteString(w, sb.String())
		case http.MethodPut:
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			abItems[r.URL.Path] = string(raw)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer davSrv.Close()

	ewsHost, ewsPortStr, _ := net.SplitHostPort(strings.TrimPrefix(ewsSrv.URL, "https://"))
	ewsPort, _ := strconv.Atoi(ewsPortStr)
	ewsPool := x509.NewCertPool()
	ewsPool.AddCert(ewsSrv.Certificate())
	davPool := x509.NewCertPool()
	davPool.AddCert(davSrv.Certificate())

	logDir := t.TempDir()
	runner := NewImapsyncRunner(logDir)
	runner.Language = "en"
	runner.EWSRootCAs = ewsPool
	runner.DAVRootCAs = davPool

	task := model.Task{
		ID:                  808,
		SourceAccount:       "ali@example.com",
		SourcePassword:      "src-pass",
		SourceServer:        ewsHost,
		SourcePort:          ewsPort,
		SourceTLSMode:       model.TLSModeEWS,
		DestinationAccount:  "ali@example.com",
		DestinationPassword: "dst-pass",
		DestDAVURL:          davSrv.URL + "/caldav/",
		SyncMail:            false,
		SyncCalendar:        false,
		SyncContacts:        true,
	}

	res1 := runner.Run(context.Background(), task, "task_808_1.log", nil)
	if res1.Status != model.TaskStatusDone || res1.ContactsCopied != 1 {
		t.Fatalf("run 1: status=%s copied=%d err=%q", res1.Status, res1.ContactsCopied, res1.ErrorDetail)
	}
	logBytes, err := os.ReadFile(filepath.Join(logDir, "task_808_1.log"))
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if !strings.Contains(string(logBytes), "WARN: contact photo skipped for") {
		t.Fatalf("expected PhotoWarn WARN log line, got:\n%s", string(logBytes))
	}

	// Second run: pre-filtering by DeterministicContactUID must avoid GetItem and GetAttachment completely.
	mu.Lock()
	getItemCalls = 0
	getAttachCalls = 0
	mu.Unlock()

	res2 := runner.Run(context.Background(), task, "task_808_2.log", nil)
	if res2.Status != model.TaskStatusDone || res2.ContactsCopied != 0 {
		t.Fatalf("run 2: status=%s copied=%d err=%q", res2.Status, res2.ContactsCopied, res2.ErrorDetail)
	}
	mu.Lock()
	gotItems, gotAttach := getItemCalls, getAttachCalls
	mu.Unlock()
	if gotItems != 0 || gotAttach != 0 {
		t.Fatalf("expected 0 GetItem and 0 GetAttachment calls on retry, got items=%d attach=%d", gotItems, gotAttach)
	}
}

func TestRunEWSMigrationSkipsEmptyNonDefaultFoldersWithoutMKCOL(t *testing.T) {
	var (
		mu           sync.Mutex
		mkcolMethods []string
		mkcolPaths   []string
	)

	ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
  <m:RootFolder IndexedPagingOffset="4" IncludesLastItemInRange="true"><t:Folders>
    <t:CalendarFolder><t:FolderId Id="cal-root"/><t:ParentFolderId Id="msg-root"/><t:DisplayName>Takvim</t:DisplayName><t:TotalCount>0</t:TotalCount><t:FolderClass>IPF.Appointment</t:FolderClass></t:CalendarFolder>
    <t:CalendarFolder><t:FolderId Id="cal-empty-sub"/><t:ParentFolderId Id="cal-root"/><t:DisplayName>Boş Takvim</t:DisplayName><t:TotalCount>0</t:TotalCount><t:FolderClass>IPF.Appointment</t:FolderClass></t:CalendarFolder>
    <t:ContactsFolder><t:FolderId Id="contacts-root"/><t:ParentFolderId Id="msg-root"/><t:DisplayName>Kişiler</t:DisplayName><t:TotalCount>0</t:TotalCount><t:FolderClass>IPF.Contact</t:FolderClass></t:ContactsFolder>
    <t:ContactsFolder><t:FolderId Id="contacts-empty-sub"/><t:ParentFolderId Id="contacts-root"/><t:DisplayName>Boş Kişiler</t:DisplayName><t:TotalCount>0</t:TotalCount><t:FolderClass>IPF.Contact</t:FolderClass></t:ContactsFolder>
  </t:Folders></m:RootFolder>
</m:FindFolderResponseMessage></m:ResponseMessages></m:FindFolderResponse></s:Body></s:Envelope>`)
		case strings.Contains(body, "<m:FindItem"):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="0" IncludesLastItemInRange="true"><t:Items/></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer ewsSrv.Close()

	davSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			switch r.URL.Path {
			case "/dav/":
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/dav/</D:href><D:propstat><D:prop><D:current-user-principal><D:href>/principals/users/ali%40example.com/</D:href></D:current-user-principal></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
			case "/principals/users/ali@example.com/":
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav"><D:response><D:href>/principals/users/ali%40example.com/</D:href><D:propstat><D:prop><C:calendar-home-set><D:href>/dav/ali%40example.com/</D:href></C:calendar-home-set><CA:addressbook-home-set><D:href>/dav/ali%40example.com/</D:href></CA:addressbook-home-set></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
			case "/dav/ali@example.com/":
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CA="urn:ietf:params:xml:ns:carddav"><D:response><D:href>/dav/ali%40example.com/Calendar/</D:href><D:propstat><D:prop><D:displayname>Calendar</D:displayname><D:resourcetype><D:collection/><C:calendar/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response><D:response><D:href>/dav/ali%40example.com/Contacts/</D:href><D:propstat><D:prop><D:displayname>Contacts</D:displayname><D:resourcetype><D:collection/><CA:addressbook/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case "MKCALENDAR", "MKCOL":
			mu.Lock()
			mkcolMethods = append(mkcolMethods, r.Method)
			mkcolPaths = append(mkcolPaths, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer davSrv.Close()

	ewsAddr := strings.TrimPrefix(ewsSrv.URL, "https://")
	ewsHost, ewsPortStr, _ := net.SplitHostPort(ewsAddr)
	ewsPort, _ := strconv.Atoi(ewsPortStr)
	ewsPool := x509.NewCertPool()
	ewsPool.AddCert(ewsSrv.Certificate())
	davPool := x509.NewCertPool()
	davPool.AddCert(davSrv.Certificate())

	logDir := t.TempDir()
	runner := NewImapsyncRunner(logDir)
	runner.Language = "tr"
	runner.EWSRootCAs = ewsPool
	runner.DAVRootCAs = davPool

	task := model.Task{
		ID:                  909,
		SourceAccount:       "ali@example.com",
		SourcePassword:      "src-pass",
		SourceServer:        ewsHost,
		SourcePort:          ewsPort,
		SourceTLSMode:       model.TLSModeEWS,
		DestinationAccount:  "ali@example.com",
		DestinationPassword: "dst-pass",
		DestDAVURL:          davSrv.URL + "/dav/",
		SyncMail:            false,
		SyncCalendar:        true,
		SyncContacts:        true,
	}

	res := runner.Run(context.Background(), task, "task_909.log", nil)
	if res.Status != model.TaskStatusDone {
		t.Fatalf("expected Done, got status=%s err=%q", res.Status, res.ErrorDetail)
	}

	mu.Lock()
	gotMethods := append([]string(nil), mkcolMethods...)
	gotPaths := append([]string(nil), mkcolPaths...)
	mu.Unlock()
	if len(gotMethods) != 0 {
		t.Fatalf("expected no MKCALENDAR/MKCOL for empty folders, got methods=%v paths=%v", gotMethods, gotPaths)
	}

	logBytes, err := os.ReadFile(filepath.Join(logDir, "task_909.log"))
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	logStr := string(logBytes)
	if !strings.Contains(logStr, "Calendar [Boş Takvim]: 0 events, skipping") {
		t.Fatalf("expected empty calendar skip log, got:\n%s", logStr)
	}
	if !strings.Contains(logStr, "Contacts [Boş Kişiler]: 0 contacts, skipping") {
		t.Fatalf("expected empty contacts skip log, got:\n%s", logStr)
	}
}
