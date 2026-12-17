package ews

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNormalizeICSForCalDAV(t *testing.T) {
	raw := "BEGIN:VCALENDAR\n" +
		"VERSION:2.0\n" +
		"METHOD:REQUEST\n" +
		"PRODID:-//Microsoft Corporation//Exchange//EN\n" +
		"BEGIN:VEVENT\n" +
		"UID:orig-uid-123\n" +
		"SUMMARY:Haftalık Toplantı\n" +
		"ORGANIZER;CN=\"Ali\n" +
		"  Yılmaz\";SCHEDULE-AGENT=SERVER:mailto:ali@example.com\n" +
		"ATTENDEE;PARTSTAT=ACCEPTED;\n" +
		"\tCN=\"Ayşe: Demir\":mailto:ayse@example.com\n" +
		"ATTENDEE;SCHEDULE-AGENT=CLIENT;PARTSTAT=TENTATIVE:mailto:veli@example.com\n" +
		"DTSTART:20261217T090000Z\n" +
		"DTEND:20261217T100000Z\n" +
		"END:VEVENT\n" +
		"END:VCALENDAR\n"

	got, uid, err := NormalizeICSForCalDAV([]byte(raw), "fallback-uid")
	if err != nil {
		t.Fatalf("NormalizeICSForCalDAV failed: %v", err)
	}
	if uid != "orig-uid-123" {
		t.Fatalf("uid = %q, want %q", uid, "orig-uid-123")
	}

	out := string(got)
	if !strings.Contains(out, "\r\n") {
		t.Fatalf("expected CRLF line endings in output:\n%s", out)
	}
	for _, line := range strings.Split(strings.TrimSuffix(out, "\r\n"), "\r\n") {
		if strings.HasPrefix(strings.ToUpper(line), "METHOD:") {
			t.Fatalf("expected top-level METHOD to be stripped, found %q", line)
		}
	}
	if strings.Contains(out, "SCHEDULE-AGENT=SERVER") {
		t.Fatalf("expected SCHEDULE-AGENT=SERVER to be replaced, got:\n%s", out)
	}
	if !strings.Contains(out, "ORGANIZER;CN=\"Ali Yılmaz\";SCHEDULE-AGENT=CLIENT:mailto:ali@example.com\r\n") {
		t.Fatalf("unexpected ORGANIZER line in:\n%s", out)
	}
	if !strings.Contains(out, "ATTENDEE;PARTSTAT=ACCEPTED;CN=\"Ayşe: Demir\";SCHEDULE-AGENT=CLIENT:mailto:ayse@example.com\r\n") {
		t.Fatalf("unexpected first ATTENDEE line in:\n%s", out)
	}
	if gotCount := strings.Count(out, "ATTENDEE;SCHEDULE-AGENT=CLIENT;PARTSTAT=TENTATIVE:mailto:veli@example.com"); gotCount != 1 {
		t.Fatalf("expected single non-duplicated SCHEDULE-AGENT=CLIENT on second ATTENDEE, count=%d in:\n%s", gotCount, out)
	}

	noUID := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nSUMMARY:No UID\r\nDTSTART:20261217T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	gotNoUID, injectedUID, err := NormalizeICSForCalDAV([]byte(noUID), "fallback-uid-999")
	if err != nil {
		t.Fatalf("NormalizeICSForCalDAV missing UID failed: %v", err)
	}
	if injectedUID != "fallback-uid-999" {
		t.Fatalf("injectedUID = %q, want %q", injectedUID, "fallback-uid-999")
	}
	if !strings.Contains(string(gotNoUID), "UID:fallback-uid-999\r\n") {
		t.Fatalf("expected injected fallback UID in:\n%s", string(gotNoUID))
	}

	gotDet, detUID, err := NormalizeICSForCalDAV([]byte(noUID), "")
	if err != nil {
		t.Fatalf("NormalizeICSForCalDAV empty fallback failed: %v", err)
	}
	if !strings.HasPrefix(detUID, "ews-cal-") || !strings.HasSuffix(detUID, "@monomail-sync") {
		t.Fatalf("unexpected deterministic UID %q", detUID)
	}
	if !strings.Contains(string(gotDet), "UID:"+detUID+"\r\n") {
		t.Fatalf("expected deterministic UID in:\n%s", string(gotDet))
	}

	// UTF-8 BOM prefix + VALARM ATTENDEE must remain untouched.
	bomICS := "\xEF\xBB\xBFBEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:bom-uid-1\r\n" +
		"ATTENDEE:mailto:guest@example.com\r\n" +
		"DTSTART:20261217T100000Z\r\n" +
		"BEGIN:VALARM\r\n" +
		"ACTION:EMAIL\r\n" +
		"ATTENDEE:mailto:alarm@example.com\r\n" +
		"TRIGGER:-PT15M\r\n" +
		"END:VALARM\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	gotBOM, bomUID, err := NormalizeICSForCalDAV([]byte(bomICS), "")
	if err != nil {
		t.Fatalf("NormalizeICSForCalDAV with BOM failed: %v", err)
	}
	if bomUID != "bom-uid-1" {
		t.Fatalf("bomUID = %q, want bom-uid-1", bomUID)
	}
	bomOut := string(gotBOM)
	if strings.HasPrefix(bomOut, "\xEF\xBB\xBF") {
		t.Fatalf("expected UTF-8 BOM to be stripped")
	}
	if !strings.HasPrefix(bomOut, "BEGIN:VCALENDAR\r\n") {
		t.Fatalf("expected output to start with BEGIN:VCALENDAR, got %q", bomOut[:30])
	}
	if !strings.Contains(bomOut, "ATTENDEE;SCHEDULE-AGENT=CLIENT:mailto:guest@example.com\r\n") {
		t.Fatalf("expected VEVENT ATTENDEE to get SCHEDULE-AGENT=CLIENT:\n%s", bomOut)
	}
	if strings.Contains(bomOut, "ATTENDEE;SCHEDULE-AGENT=CLIENT:mailto:alarm@example.com") {
		t.Fatalf("VALARM ATTENDEE must not receive SCHEDULE-AGENT=CLIENT:\n%s", bomOut)
	}
}

func TestMergeModifiedOccurrencesICS(t *testing.T) {
	master := "BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"PRODID:-//Exchange//EN\r\n" +
		"BEGIN:VTIMEZONE\r\n" +
		"TZID:Turkey Standard Time\r\n" +
		"BEGIN:STANDARD\r\n" +
		"DTSTART:16010101T000000\r\n" +
		"TZOFFSETFROM:+0300\r\n" +
		"TZOFFSETTO:+0300\r\n" +
		"END:STANDARD\r\n" +
		"END:VTIMEZONE\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:series-1\r\n" +
		"SUMMARY:Haftalık Senkron\r\n" +
		"RRULE:FREQ=WEEKLY;COUNT=5\r\n" +
		"DTSTART;TZID=Turkey Standard Time:20261201T100000\r\n" +
		"DTEND;TZID=Turkey Standard Time:20261201T110000\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"

	exc1 := "BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"BEGIN:VTIMEZONE\r\n" +
		"TZID:Turkey Standard Time\r\n" +
		"BEGIN:STANDARD\r\n" +
		"DTSTART:16010101T000000\r\n" +
		"TZOFFSETFROM:+0300\r\n" +
		"TZOFFSETTO:+0300\r\n" +
		"END:STANDARD\r\n" +
		"END:VTIMEZONE\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:series-1\r\n" +
		"RECURRENCE-ID;TZID=Turkey Standard Time:20261208T100000\r\n" +
		"SUMMARY:Haftalık Senkron (Taşındı)\r\n" +
		"DTSTART;TZID=Turkey Standard Time:20261208T140000\r\n" +
		"DTEND;TZID=Turkey Standard Time:20261208T150000\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"

	exc2 := "BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"BEGIN:VTIMEZONE\r\n" +
		"TZID:Turkey Standard Time\r\n" +
		"BEGIN:STANDARD\r\n" +
		"DTSTART:16010101T000000\r\n" +
		"TZOFFSETFROM:+0300\r\n" +
		"TZOFFSETTO:+0300\r\n" +
		"END:STANDARD\r\n" +
		"END:VTIMEZONE\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:series-1\r\n" +
		"RECURRENCE-ID;TZID=Turkey Standard Time:20261215T100000\r\n" +
		"SUMMARY:Haftalık Senkron (Özel)\r\n" +
		"DTSTART;TZID=Turkey Standard Time:20261215T120000\r\n" +
		"DTEND;TZID=Turkey Standard Time:20261215T130000\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"

	merged, err := MergeModifiedOccurrencesICS([]byte(master), [][]byte{[]byte(exc1), []byte(exc2)})
	if err != nil {
		t.Fatalf("MergeModifiedOccurrencesICS failed: %v", err)
	}
	out := string(merged)

	if got := strings.Count(out, "BEGIN:VCALENDAR"); got != 1 {
		t.Fatalf("expected 1 VCALENDAR, got %d", got)
	}
	if got := strings.Count(out, "END:VCALENDAR"); got != 1 {
		t.Fatalf("expected 1 END:VCALENDAR, got %d", got)
	}
	if got := strings.Count(out, "BEGIN:VTIMEZONE"); got != 1 {
		t.Fatalf("expected 1 deduplicated VTIMEZONE, got %d:\n%s", got, out)
	}
	if got := strings.Count(out, "BEGIN:VEVENT"); got != 3 {
		t.Fatalf("expected 3 VEVENT blocks, got %d:\n%s", got, out)
	}
	if !strings.Contains(out, "20261208T100000") || !strings.Contains(out, "20261215T100000") {
		t.Fatalf("expected both RECURRENCE-IDs in merged ICS:\n%s", out)
	}

	noRecID := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:series-1\r\nSUMMARY:Eksik\r\nDTSTART:20261215T120000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := MergeModifiedOccurrencesICS([]byte(master), [][]byte{[]byte(noRecID)}); err == nil {
		t.Fatalf("expected error when exception VCALENDAR lacks RECURRENCE-ID")
	}
}

func TestListCalendarFoldersExcludesDeletedAndBirthdays(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")

		switch {
		case strings.Contains(body, "<m:GetFolder>"):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:CalendarFolder><t:FolderId Id="cal-primary"/></t:CalendarFolder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="deleted-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="root-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
</m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "<m:FindFolder"):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindFolderResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="6" IncludesLastItemInRange="true"><t:Folders>
    <t:CalendarFolder><t:FolderId Id="cal-primary"/><t:ParentFolderId Id="root-id"/><t:DisplayName>Takvim</t:DisplayName><t:TotalCount>12</t:TotalCount><t:FolderClass>IPF.Appointment</t:FolderClass></t:CalendarFolder>
    <t:CalendarFolder><t:FolderId Id="cal-team"/><t:ParentFolderId Id="cal-primary"/><t:DisplayName>Ekip</t:DisplayName><t:TotalCount>4</t:TotalCount><t:FolderClass>IPF.Appointment</t:FolderClass></t:CalendarFolder>
    <t:Folder><t:FolderId Id="deleted-sub"/><t:ParentFolderId Id="deleted-id"/><t:DisplayName>Eski Klasör</t:DisplayName><t:TotalCount>0</t:TotalCount><t:FolderClass>IPF.Note</t:FolderClass></t:Folder>
    <t:CalendarFolder><t:FolderId Id="cal-deleted"/><t:ParentFolderId Id="deleted-sub"/><t:DisplayName>Silinmiş Takvim</t:DisplayName><t:TotalCount>1</t:TotalCount><t:FolderClass>IPF.Appointment</t:FolderClass></t:CalendarFolder>
    <t:CalendarFolder><t:FolderId Id="cal-bday"/><t:ParentFolderId Id="root-id"/><t:DisplayName>Birthdays</t:DisplayName><t:TotalCount>3</t:TotalCount><t:FolderClass>IPF.Appointment.Birthday</t:FolderClass></t:CalendarFolder>
    <t:CalendarFolder><t:FolderId Id="cal-holidays"/><t:ParentFolderId Id="root-id"/><t:DisplayName>United States holidays</t:DisplayName><t:TotalCount>10</t:TotalCount><t:FolderClass>IPF.Appointment</t:FolderClass></t:CalendarFolder>
  </t:Folders></m:RootFolder>
</m:FindFolderResponseMessage></m:ResponseMessages></m:FindFolderResponse></s:Body></s:Envelope>`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	cli, err := NewClient(Config{
		Server:        srv.URL,
		SkipTLSVerify: true,
		Username:      "ali@example.com",
		Password:      "secret",
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer cli.Close()

	folders, err := cli.ListCalendarFolders(context.Background())
	if err != nil {
		t.Fatalf("ListCalendarFolders failed: %v", err)
	}
	if len(folders) != 2 {
		t.Fatalf("expected 2 calendar folders, got %d: %+v", len(folders), folders)
	}
	if !folders[0].IsDefault || folders[0].ID != "cal-primary" || folders[0].Path != "Calendar" {
		t.Fatalf("unexpected primary calendar folder: %+v", folders[0])
	}
	if folders[1].IsDefault || folders[1].ID != "cal-team" || folders[1].Path != "Ekip" {
		t.Fatalf("unexpected secondary calendar folder: %+v", folders[1])
	}
}

func TestListCalendarItems(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")

		if !strings.Contains(body, "<m:FindItem") || strings.Contains(body, "ModifiedOccurrences") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="2" IncludesLastItemInRange="true"><t:Items>
    <t:CalendarItem>
      <t:ItemId Id="ev-1"/>
      <t:Subject>Haftalık Planlama</t:Subject>
      <t:Size>4096</t:Size>
      <t:UID>uid-ev-1</t:UID>
      <t:CalendarItemType>RecurringMaster</t:CalendarItemType>
    </t:CalendarItem>
    <t:CalendarItem>
      <t:ItemId Id="ev-2"/>
      <t:Subject>Tekil Toplantı</t:Subject>
      <t:Size>1024</t:Size>
      <t:UID>uid-ev-2</t:UID>
      <t:CalendarItemType>Single</t:CalendarItemType>
    </t:CalendarItem>
  </t:Items></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`))
	}))
	defer srv.Close()

	cli, err := NewClient(Config{
		Server:        srv.URL,
		SkipTLSVerify: true,
		Username:      "ali@example.com",
		Password:      "secret",
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer cli.Close()

	items, err := cli.ListCalendarItems(context.Background(), "cal-primary")
	if err != nil {
		t.Fatalf("ListCalendarItems failed: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	if items[0].UID != "uid-ev-1" || items[0].CalendarItemType != "RecurringMaster" || items[0].Subject != "Haftalık Planlama" {
		t.Fatalf("unexpected first item: %+v", items[0])
	}
	if items[1].UID != "uid-ev-2" || items[1].CalendarItemType != "Single" || len(items[1].ModifiedOccurrenceIDs) != 0 {
		t.Fatalf("unexpected second item: %+v", items[1])
	}
}

func TestFetchCalendarICSBatchWithModifiedOccurrencesAndFallback(t *testing.T) {
	masterICS := base64.StdEncoding.EncodeToString([]byte("BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"METHOD:REQUEST\r\n" +
		"BEGIN:VTIMEZONE\r\n" +
		"TZID:Turkey Standard Time\r\n" +
		"BEGIN:STANDARD\r\n" +
		"DTSTART:16010101T000000\r\n" +
		"TZOFFSETFROM:+0300\r\n" +
		"TZOFFSETTO:+0300\r\n" +
		"END:STANDARD\r\n" +
		"END:VTIMEZONE\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:uid-master-1\r\n" +
		"SUMMARY:Tekrarlayan Toplantı\r\n" +
		"RRULE:FREQ=WEEKLY;COUNT=4\r\n" +
		"ORGANIZER;CN=\"Ali\":mailto:ali@example.com\r\n" +
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:ayse@example.com\r\n" +
		"DTSTART;TZID=Turkey Standard Time:20261201T090000\r\n" +
		"DTEND;TZID=Turkey Standard Time:20261201T100000\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"))

	excICS := base64.StdEncoding.EncodeToString([]byte("BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"BEGIN:VTIMEZONE\r\n" +
		"TZID:Turkey Standard Time\r\n" +
		"BEGIN:STANDARD\r\n" +
		"DTSTART:16010101T000000\r\n" +
		"TZOFFSETFROM:+0300\r\n" +
		"TZOFFSETTO:+0300\r\n" +
		"END:STANDARD\r\n" +
		"END:VTIMEZONE\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:uid-master-1\r\n" +
		"RECURRENCE-ID;TZID=Turkey Standard Time:20261208T090000\r\n" +
		"ATTENDEE;SCHEDULE-AGENT=SERVER:mailto:ayse@example.com\r\n" +
		"SUMMARY:Tekrarlayan Toplantı (İstisna)\r\n" +
		"DTSTART;TZID=Turkey Standard Time:20261208T110000\r\n" +
		"DTEND;TZID=Turkey Standard Time:20261208T120000\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"))

	master3ICS := base64.StdEncoding.EncodeToString([]byte("BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:uid-master-3\r\n" +
		"SUMMARY:Kısmi Hata\r\n" +
		"RRULE:FREQ=DAILY;COUNT=2\r\n" +
		"DTSTART:20261210T090000Z\r\n" +
		"DTEND:20261210T100000Z\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"))

	getItemCalls := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")

		if !strings.Contains(body, "<m:GetItem>") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		getItemCalls++

		if strings.Contains(body, `Id="ev-master-1"`) {
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:CalendarItem>
    <t:ItemId Id="ev-master-1"/>
    <t:MimeContent>` + masterICS + `</t:MimeContent>
    <t:Subject>Tekrarlayan Toplantı</t:Subject>
    <t:UID>uid-master-1</t:UID>
    <t:ModifiedOccurrences><t:Occurrence><t:ItemId Id="occ-ok-1"/></t:Occurrence></t:ModifiedOccurrences>
  </t:CalendarItem></m:Items></m:GetItemResponseMessage>
  <m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:CalendarItem>
    <t:ItemId Id="ev-nomime-2"/>
    <t:MimeContent></t:MimeContent>
    <t:Subject>MIME Olmayan Etkinlik</t:Subject>
    <t:Start>2026-12-20T09:00:00Z</t:Start>
    <t:End>2026-12-20T10:30:00Z</t:End>
    <t:Location>Toplantı Odası A</t:Location>
    <t:Body BodyType="Text">Gündem maddeleri</t:Body>
    <t:LegacyFreeBusyStatus>Busy</t:LegacyFreeBusyStatus>
    <t:ReminderIsSet>true</t:ReminderIsSet>
    <t:ReminderMinutesBeforeStart>15</t:ReminderMinutesBeforeStart>
    <t:Sensitivity>Normal</t:Sensitivity>
  </t:CalendarItem></m:Items></m:GetItemResponseMessage>
  <m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:CalendarItem>
    <t:ItemId Id="ev-master-3"/>
    <t:MimeContent>` + master3ICS + `</t:MimeContent>
    <t:Subject>Kısmi Hata</t:Subject>
    <t:UID>uid-master-3</t:UID>
    <t:ModifiedOccurrences><t:Occurrence><t:ItemId Id="occ-fail-3"/></t:Occurrence></t:ModifiedOccurrences>
  </t:CalendarItem></m:Items></m:GetItemResponseMessage>
</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`))
			return
		}

		// Second GetItem pass for ModifiedOccurrences
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:CalendarItem>
    <t:ItemId Id="occ-ok-1"/>
    <t:MimeContent>` + excICS + `</t:MimeContent>
    <t:UID>uid-master-1</t:UID>
  </t:CalendarItem></m:Items></m:GetItemResponseMessage>
  <m:GetItemResponseMessage ResponseClass="Error"><m:MessageText>Item not found</m:MessageText><m:ResponseCode>ErrorItemNotFound</m:ResponseCode></m:GetItemResponseMessage>
</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`))
	}))
	defer srv.Close()

	cli, err := NewClient(Config{
		Server:        srv.URL,
		SkipTLSVerify: true,
		Username:      "ali@example.com",
		Password:      "secret",
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer cli.Close()

	events, err := cli.FetchCalendarICSBatch(context.Background(), []CalendarItemSummary{
		{ID: "ev-master-1", UID: "uid-master-1", Subject: "Tekrarlayan Toplantı", CalendarItemType: "RecurringMaster"},
		{ID: "ev-nomime-2", Subject: "MIME Olmayan Etkinlik", CalendarItemType: "Single"},
		{ID: "ev-master-3", UID: "uid-master-3", Subject: "Kısmi Hata", CalendarItemType: "RecurringMaster", ModifiedOccurrenceIDs: []string{"occ-fail-3"}},
	})
	if err != nil {
		t.Fatalf("FetchCalendarICSBatch failed: %v", err)
	}
	if getItemCalls != 2 {
		t.Fatalf("expected 2 batched GetItem calls (masters + modified occurrences), got %d", getItemCalls)
	}
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d", len(events))
	}

	// 1) RecurringMaster merged with exception and sanitized
	ev1 := events[0]
	if ev1.Err != nil {
		t.Fatalf("unexpected error for ev1: %v", ev1.Err)
	}
	if ev1.UID != "uid-master-1" {
		t.Fatalf("ev1.UID = %q, want uid-master-1", ev1.UID)
	}
	ics1 := string(ev1.RawICS)
	if !strings.Contains(ics1, "RRULE:FREQ=WEEKLY;COUNT=4") || !strings.Contains(ics1, "RECURRENCE-ID;TZID=Turkey Standard Time:20261208T090000") {
		t.Fatalf("expected both RRULE and RECURRENCE-ID in ev1:\n%s", ics1)
	}
	if strings.Contains(ics1, "METHOD:REQUEST") {
		t.Fatalf("expected METHOD stripped from ev1:\n%s", ics1)
	}
	if strings.Count(ics1, "SCHEDULE-AGENT=CLIENT") != 3 {
		t.Fatalf("expected 3 SCHEDULE-AGENT=CLIENT occurrences (ORGANIZER + 2 ATTENDEEs), got:\n%s", ics1)
	}

	// 2) Fallback VCALENDAR/VEVENT generated for empty MimeContent
	ev2 := events[1]
	if ev2.Err != nil {
		t.Fatalf("unexpected error for ev2: %v", ev2.Err)
	}
	if !strings.HasPrefix(ev2.UID, "ews-cal-") || !strings.HasSuffix(ev2.UID, "@monomail-sync") {
		t.Fatalf("unexpected fallback UID %q", ev2.UID)
	}
	ics2 := string(ev2.RawICS)
	if !strings.Contains(ics2, "BEGIN:VCALENDAR\r\n") || !strings.Contains(ics2, "BEGIN:VEVENT\r\n") {
		t.Fatalf("expected valid VCALENDAR/VEVENT in fallback:\n%s", ics2)
	}
	if !strings.Contains(ics2, "SUMMARY:MIME Olmayan Etkinlik\r\n") || !strings.Contains(ics2, "LOCATION:Toplantı Odası A\r\n") {
		t.Fatalf("expected structured fields in fallback:\n%s", ics2)
	}
	if !strings.Contains(ics2, "DTSTART:20261220T090000Z\r\n") || !strings.Contains(ics2, "DTEND:20261220T103000Z\r\n") {
		t.Fatalf("expected UTC DTSTART/DTEND in fallback:\n%s", ics2)
	}
	if !strings.Contains(ics2, "TRIGGER:-PT15M\r\n") {
		t.Fatalf("expected VALARM trigger in fallback:\n%s", ics2)
	}

	// 3) Partial exception GetItem error -> CalendarEvent.Err non-nil
	ev3 := events[2]
	if ev3.Err == nil {
		t.Fatalf("expected non-nil Err when exception GetItem fails, got nil")
	}
}

func TestFetchCalendarICSBatch25ModifiedOccurrences(t *testing.T) {
	masterICS := base64.StdEncoding.EncodeToString([]byte("BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:uid-25\r\n" +
		"SUMMARY:Büyük Seri\r\n" +
		"RRULE:FREQ=DAILY;COUNT=30\r\n" +
		"DTSTART:20261201T090000Z\r\n" +
		"DTEND:20261201T100000Z\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"))

	var occXML strings.Builder
	for i := 1; i <= 25; i++ {
		occXML.WriteString(fmt.Sprintf(`<t:Occurrence><t:ItemId Id="occ-%02d"/></t:Occurrence>`, i))
	}

	runCase := func(t *testing.T, failOcc23 bool) (CalendarEvent, []int) {
		t.Helper()
		var excBatchSizes []int
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bodyBytes, _ := io.ReadAll(r.Body)
			body := string(bodyBytes)
			w.Header().Set("Content-Type", "text/xml; charset=utf-8")

			if !strings.Contains(body, `item:ReminderMinutesBeforeStart`) || !strings.Contains(body, `item:ReminderIsSet`) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}

			if strings.Contains(body, `Id="master-25"`) {
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:CalendarItem>
    <t:ItemId Id="master-25"/>
    <t:MimeContent>` + masterICS + `</t:MimeContent>
    <t:UID>uid-25</t:UID>
    <t:ModifiedOccurrences>` + occXML.String() + `</t:ModifiedOccurrences>
  </t:CalendarItem></m:Items></m:GetItemResponseMessage>
</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`))
				return
			}

			var reqIDs []string
			for i := 1; i <= 25; i++ {
				id := fmt.Sprintf("occ-%02d", i)
				if strings.Contains(body, fmt.Sprintf(`Id="%s"`, id)) {
					reqIDs = append(reqIDs, id)
				}
			}
			excBatchSizes = append(excBatchSizes, len(reqIDs))

			var msgs strings.Builder
			for _, id := range reqIDs {
				if failOcc23 && id == "occ-23" {
					msgs.WriteString(`<m:GetItemResponseMessage ResponseClass="Error"><m:MessageText>Not found</m:MessageText><m:ResponseCode>ErrorItemNotFound</m:ResponseCode></m:GetItemResponseMessage>`)
					continue
				}
				var day int
				_, _ = fmt.Sscanf(id, "occ-%02d", &day)
				excB64 := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:uid-25\r\nRECURRENCE-ID:202612%02dT090000Z\r\nSUMMARY:İstisna %d\r\nDTSTART:202612%02dT110000Z\r\nDTEND:202612%02dT120000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", day, day, day, day)))
				msgs.WriteString(fmt.Sprintf(`<m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:CalendarItem><t:ItemId Id="%s"/><t:MimeContent>%s</t:MimeContent></t:CalendarItem></m:Items></m:GetItemResponseMessage>`, id, excB64))
			}

			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>` + msgs.String() + `</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`))
		}))
		defer srv.Close()

		cli, err := NewClient(Config{
			Server:        srv.URL,
			SkipTLSVerify: true,
			Username:      "ali@example.com",
			Password:      "secret",
		})
		if err != nil {
			t.Fatalf("NewClient failed: %v", err)
		}
		defer cli.Close()

		events, err := cli.FetchCalendarICSBatch(context.Background(), []CalendarItemSummary{
			{ID: "master-25", UID: "uid-25", CalendarItemType: "RecurringMaster"},
		})
		if err != nil {
			t.Fatalf("FetchCalendarICSBatch failed: %v", err)
		}
		if len(events) != 1 {
			t.Fatalf("expected 1 event, got %d", len(events))
		}
		return events[0], excBatchSizes
	}

	evOK, batches := runCase(t, false)
	if evOK.Err != nil {
		t.Fatalf("unexpected error: %v", evOK.Err)
	}
	if len(batches) != 3 || batches[0] != 10 || batches[1] != 10 || batches[2] != 5 {
		t.Fatalf("expected exception batch sizes [10 10 5], got %v", batches)
	}
	if got := strings.Count(string(evOK.RawICS), "BEGIN:VEVENT"); got != 26 {
		t.Fatalf("expected 26 merged VEVENTs, got %d", got)
	}

	evFail, _ := runCase(t, true)
	if evFail.Err == nil || !strings.Contains(evFail.Err.Error(), "occ-23") {
		t.Fatalf("expected error referencing occ-23, got %v", evFail.Err)
	}
}

func TestFetchCalendarICSBatchTrailingChunkError(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)

		if strings.Contains(body, `Id="item-11"`) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("corrupt trailing item"))
			return
		}

		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		var msgs strings.Builder
		for i := 1; i <= 10; i++ {
			ics := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:uid-%d\r\nSUMMARY:Item %d\r\nDTSTART:20261201T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", i, i)))
			msgs.WriteString(fmt.Sprintf(`<m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:CalendarItem><t:ItemId Id="item-%02d"/><t:MimeContent>%s</t:MimeContent></t:CalendarItem></m:Items></m:GetItemResponseMessage>`, i, ics))
		}
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>` + msgs.String() + `</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`))
	}))
	defer srv.Close()

	cli, err := NewClient(Config{
		Server:        srv.URL,
		SkipTLSVerify: true,
		Username:      "ali@example.com",
		Password:      "secret",
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	defer cli.Close()

	input := make([]CalendarItemSummary, 11)
	for i := 0; i < 11; i++ {
		input[i] = CalendarItemSummary{ID: fmt.Sprintf("item-%02d", i+1), Subject: fmt.Sprintf("Item %d", i+1)}
	}
	events, err := cli.FetchCalendarICSBatch(context.Background(), input)
	if err != nil {
		t.Fatalf("expected per-item error on trailing chunk instead of top-level error, got %v", err)
	}
	if len(events) != 11 {
		t.Fatalf("expected 11 events, got %d", len(events))
	}
	for i := 0; i < 10; i++ {
		if events[i].Err != nil || len(events[i].RawICS) == 0 {
			t.Fatalf("expected healthy item %d, got err=%v", i+1, events[i].Err)
		}
	}
	if events[10].Err == nil {
		t.Fatalf("expected item #11 to surface error, got nil")
	}
}

func TestBuildRRULEAndAllDayFallbackICS(t *testing.T) {
	tests := []struct {
		name     string
		rec      *xmlCalRecurrence
		isAllDay bool
		want     string
	}{
		{
			name: "daily numbered",
			rec: &xmlCalRecurrence{
				DailyRecurrence: &struct {
					Interval int `xml:"Interval"`
				}{Interval: 2},
				NumberedRecurrence: &struct {
					NumberOfOccurrences int `xml:"NumberOfOccurrences"`
				}{NumberOfOccurrences: 5},
			},
			want: "FREQ=DAILY;INTERVAL=2;COUNT=5",
		},
		{
			name: "weekly with end date timed",
			rec: &xmlCalRecurrence{
				WeeklyRecurrence: &struct {
					Interval   int    `xml:"Interval"`
					DaysOfWeek string `xml:"DaysOfWeek"`
				}{Interval: 1, DaysOfWeek: "Monday Wednesday"},
				EndDateRecurrence: &struct {
					EndDate string `xml:"EndDate"`
				}{EndDate: "2026-12-31Z"},
			},
			isAllDay: false,
			want:     "FREQ=WEEKLY;BYDAY=MO,WE;UNTIL=20261231T235959Z",
		},
		{
			name: "weekly with end date all-day",
			rec: &xmlCalRecurrence{
				WeeklyRecurrence: &struct {
					Interval   int    `xml:"Interval"`
					DaysOfWeek string `xml:"DaysOfWeek"`
				}{Interval: 1, DaysOfWeek: "Friday"},
				EndDateRecurrence: &struct {
					EndDate string `xml:"EndDate"`
				}{EndDate: "2026-12-31+03:00"},
			},
			isAllDay: true,
			want:     "FREQ=WEEKLY;BYDAY=FR;UNTIL=20261231",
		},
		{
			name: "relative monthly",
			rec: &xmlCalRecurrence{
				RelativeMonthlyRecurrence: &struct {
					Interval       int    `xml:"Interval"`
					DaysOfWeek     string `xml:"DaysOfWeek"`
					DayOfWeekIndex string `xml:"DayOfWeekIndex"`
				}{Interval: 1, DaysOfWeek: "Thursday", DayOfWeekIndex: "Last"},
			},
			want: "FREQ=MONTHLY;BYDAY=-1TH",
		},
		{
			name: "absolute yearly",
			rec: &xmlCalRecurrence{
				AbsoluteYearlyRecurrence: &struct {
					DayOfMonth int    `xml:"DayOfMonth"`
					Month      string `xml:"Month"`
				}{DayOfMonth: 29, Month: "October"},
			},
			want: "FREQ=YEARLY;BYMONTH=10;BYMONTHDAY=29",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildRRULE(tc.rec, tc.isAllDay); got != tc.want {
				t.Fatalf("buildRRULE() = %q, want %q", got, tc.want)
			}
		})
	}

	zero := 0
	allDayItem := xmlCalendarItem{
		ItemID:                     xmlID{ID: "allday-1"},
		UID:                        "uid-allday-1",
		Subject:                    "Resmi Tatil",
		Start:                      "2026-12-20T00:00:00+03:00",
		End:                        "2026-12-21T00:00:00+03:00",
		IsAllDayEvent:              true,
		ReminderIsSet:              true,
		ReminderMinutesBeforeStart: &zero,
		Recurrence: &xmlCalRecurrence{
			DailyRecurrence: &struct {
				Interval int `xml:"Interval"`
			}{Interval: 1},
			EndDateRecurrence: &struct {
				EndDate string `xml:"EndDate"`
			}{EndDate: "2026-12-25T00:00:00+03:00"},
		},
	}
	allDayICS := string(buildFallbackICS(allDayItem, ""))
	if !strings.Contains(allDayICS, "DTSTART;VALUE=DATE:20261220\r\n") {
		t.Fatalf("expected zoned all-day DTSTART to stay 20261220:\n%s", allDayICS)
	}
	if !strings.Contains(allDayICS, "DTEND;VALUE=DATE:20261221\r\n") {
		t.Fatalf("expected zoned all-day DTEND to stay 20261221:\n%s", allDayICS)
	}
	if !strings.Contains(allDayICS, "RRULE:FREQ=DAILY;UNTIL=20261225\r\n") {
		t.Fatalf("expected all-day RRULE UNTIL=20261225:\n%s", allDayICS)
	}
	if !strings.Contains(allDayICS, "TRIGGER:-PT0M\r\n") {
		t.Fatalf("expected 0-minute VALARM when ReminderIsSet=true:\n%s", allDayICS)
	}

	fifteen := 15
	noReminderItem := xmlCalendarItem{
		ItemID:                     xmlID{ID: "no-alarm-1"},
		UID:                        "uid-no-alarm-1",
		Subject:                    "Hatırlatıcısız",
		Start:                      "2026-12-20T09:00:00Z",
		ReminderIsSet:              false,
		ReminderMinutesBeforeStart: &fifteen,
	}
	noAlarmICS := string(buildFallbackICS(noReminderItem, ""))
	if strings.Contains(noAlarmICS, "BEGIN:VALARM") {
		t.Fatalf("expected no VALARM when ReminderIsSet=false:\n%s", noAlarmICS)
	}
}
