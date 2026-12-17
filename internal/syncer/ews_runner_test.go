package syncer

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"imap-sync/internal/model"
)

type fakeIMAPDest struct {
	ln       net.Listener
	mu       sync.Mutex
	folders  map[string][]string
	appended []string
}

func startFakeIMAPDest(t *testing.T, existing map[string][]string) *fakeIMAPDest {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake imap: %v", err)
	}
	f := &fakeIMAPDest{
		ln:      ln,
		folders: make(map[string][]string),
	}
	for k, v := range existing {
		cp := make([]string, len(v))
		copy(cp, v)
		f.folders[k] = cp
	}
	go f.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeIMAPDest) serve() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handleConn(conn)
	}
}

func (f *fakeIMAPDest) handleConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	_, _ = io.WriteString(conn, "* OK Fake IMAP ready\r\n")
	selected := "INBOX"

	for {
		line, err := r.ReadString('\n')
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
		rest := ""
		if len(parts) > 2 {
			rest = parts[2]
		}

		switch cmd {
		case "CAPABILITY":
			_, _ = io.WriteString(conn, "* CAPABILITY IMAP4rev1 LITERAL+\r\n"+tag+" OK CAPABILITY completed\r\n")
		case "LOGIN":
			_, _ = io.WriteString(conn, tag+" OK LOGIN completed\r\n")
		case "LIST":
			f.mu.Lock()
			for name := range f.folders {
				_, _ = fmt.Fprintf(conn, "* LIST () \"/\" \"%s\"\r\n", name)
			}
			f.mu.Unlock()
			_, _ = io.WriteString(conn, tag+" OK LIST completed\r\n")
		case "CREATE":
			name := strings.Trim(strings.TrimSpace(rest), "\"")
			f.mu.Lock()
			if _, ok := f.folders[name]; !ok {
				f.folders[name] = nil
			}
			f.mu.Unlock()
			_, _ = io.WriteString(conn, tag+" OK CREATE completed\r\n")
		case "SELECT", "EXAMINE":
			selected = strings.Trim(strings.TrimSpace(rest), "\"")
			f.mu.Lock()
			cnt := len(f.folders[selected])
			f.mu.Unlock()
			_, _ = fmt.Fprintf(conn, "* %d EXISTS\r\n%s OK [READ-ONLY] SELECT completed\r\n", cnt, tag)
		case "FETCH":
			f.mu.Lock()
			msgs := append([]string(nil), f.folders[selected]...)
			f.mu.Unlock()
			for i, raw := range msgs {
				hdr := raw
				if idx := strings.Index(raw, "\r\n\r\n"); idx >= 0 {
					hdr = raw[:idx+2]
				}
				_, _ = fmt.Fprintf(conn, "* %d FETCH (BODY[HEADER.FIELDS (MESSAGE-ID)] {%d}\r\n%s)\r\n", i+1, len(hdr), hdr)
			}
			_, _ = io.WriteString(conn, tag+" OK FETCH completed\r\n")
		case "APPEND":
			// Parse literal size `{N}` or `{N+}` at end of line.
			openIdx := strings.LastIndex(line, "{")
			closeIdx := strings.LastIndex(line, "}")
			if openIdx < 0 || closeIdx <= openIdx {
				_, _ = io.WriteString(conn, tag+" BAD missing literal\r\n")
				continue
			}
			sizeStr := strings.TrimSuffix(line[openIdx+1:closeIdx], "+")
			n, _ := strconv.Atoi(sizeStr)
			if !strings.HasSuffix(line[openIdx+1:closeIdx], "+") {
				_, _ = io.WriteString(conn, "+ Ready for literal data\r\n")
			}
			buf := make([]byte, n)
			if _, err := io.ReadFull(r, buf); err != nil {
				return
			}
			_, _ = r.ReadString('\n')

			destFolder := "INBOX"
			if sp := strings.SplitN(rest, " ", 2); len(sp) > 0 {
				destFolder = strings.Trim(sp[0], "\"")
			}
			f.mu.Lock()
			f.folders[destFolder] = append(f.folders[destFolder], string(buf))
			f.appended = append(f.appended, destFolder+":"+string(buf))
			f.mu.Unlock()
			_, _ = io.WriteString(conn, tag+" OK APPEND completed\r\n")
		case "LOGOUT":
			_, _ = io.WriteString(conn, "* BYE\r\n"+tag+" OK LOGOUT completed\r\n")
			return
		default:
			_, _ = io.WriteString(conn, tag+" OK\r\n")
		}
	}
}

func TestRunEWSToIMAPSyncAndDedup(t *testing.T) {
	raw1 := "Message-ID: <m1@example.com>\r\nSubject: Existing\r\n\r\nAlready on dest"
	raw2 := "Message-ID: <m2@example.com>\r\nSubject: New One\r\n\r\nFresh body 2"
	raw3 := "Message-ID: <m3@example.com>\r\nSubject: New Two\r\n\r\nFresh body 3"
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	ewsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")

		switch {
		case strings.Contains(body, "<m:GetFolder>") && strings.Contains(body, `Id="msgfolderroot"`):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="root-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="inbox-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="sent-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
</m:ResponseMessages></m:GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "<m:GetFolder>"):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="inbox-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage></m:ResponseMessages>
</m:GetFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "<m:FindFolder"):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindFolderResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindFolderResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="2" IncludesLastItemInRange="true"><t:Folders>
    <t:Folder><t:FolderId Id="inbox-id"/><t:ParentFolderId Id="root-id"/><t:DisplayName>Gelen Kutusu</t:DisplayName><t:TotalCount>2</t:TotalCount><t:FolderClass>IPF.Note</t:FolderClass></t:Folder>
    <t:Folder><t:FolderId Id="sent-id"/><t:ParentFolderId Id="root-id"/><t:DisplayName>Gönderilmiş Öğeler</t:DisplayName><t:TotalCount>1</t:TotalCount><t:FolderClass>IPF.Note</t:FolderClass></t:Folder>
  </t:Folders></m:RootFolder>
</m:FindFolderResponseMessage></m:ResponseMessages></m:FindFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "<m:FindItem") && strings.Contains(body, `Id="inbox-id"`):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="2" IncludesLastItemInRange="true"><t:Items>
    <t:Message><t:ItemId Id="item-1"/><t:DateTimeReceived>2026-12-01T10:00:00Z</t:DateTimeReceived><t:Size>64</t:Size><t:InternetMessageId>&lt;m1@example.com&gt;</t:InternetMessageId><t:IsRead>true</t:IsRead></t:Message>
    <t:Message><t:ItemId Id="item-2"/><t:DateTimeReceived>2026-12-02T10:00:00Z</t:DateTimeReceived><t:Size>64</t:Size><t:InternetMessageId>&lt;m2@example.com&gt;</t:InternetMessageId><t:IsRead>false</t:IsRead></t:Message>
  </t:Items></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "<m:FindItem") && strings.Contains(body, `Id="sent-id"`):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="1" IncludesLastItemInRange="true"><t:Items>
    <t:Message><t:ItemId Id="item-3"/><t:DateTimeReceived>2026-12-03T10:00:00Z</t:DateTimeReceived><t:Size>64</t:Size><t:InternetMessageId>&lt;m3@example.com&gt;</t:InternetMessageId><t:IsRead>true</t:IsRead></t:Message>
  </t:Items></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "<m:GetItem>"):
			var itemsXML strings.Builder
			if strings.Contains(body, `Id="item-2"`) {
				itemsXML.WriteString(`<m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Message><t:ItemId Id="item-2"/><t:MimeContent>` + b64(raw2) + `</t:MimeContent><t:DateTimeReceived>2026-12-02T10:00:00Z</t:DateTimeReceived><t:InternetMessageId>&lt;m2@example.com&gt;</t:InternetMessageId><t:IsRead>false</t:IsRead></t:Message></m:Items></m:GetItemResponseMessage>`)
			}
			if strings.Contains(body, `Id="item-3"`) {
				itemsXML.WriteString(`<m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Message><t:ItemId Id="item-3"/><t:MimeContent>` + b64(raw3) + `</t:MimeContent><t:DateTimeReceived>2026-12-03T10:00:00Z</t:DateTimeReceived><t:InternetMessageId>&lt;m3@example.com&gt;</t:InternetMessageId><t:IsRead>true</t:IsRead></t:Message></m:Items></m:GetItemResponseMessage>`)
			}
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>` + itemsXML.String() + `</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer ewsSrv.Close()

	destIMAP := startFakeIMAPDest(t, map[string][]string{
		"INBOX": {raw1},
	})
	_, dstPortStr, _ := net.SplitHostPort(destIMAP.ln.Addr().String())
	dstPort, _ := strconv.Atoi(dstPortStr)

	ewsAddr := strings.TrimPrefix(ewsSrv.URL, "https://")
	ewsHost, ewsPortStr, _ := net.SplitHostPort(ewsAddr)
	ewsPort, _ := strconv.Atoi(ewsPortStr)

	logDir := t.TempDir()
	runner := NewImapsyncRunner(logDir)
	runner.Language = "tr"

	var progressUpdates int
	task := model.Task{
		ID:                  42,
		SourceAccount:       "ali@example.com",
		SourcePassword:      "src-pass",
		SourceServer:        ewsHost,
		SourcePort:          ewsPort,
		SourceTLSMode:       model.TLSModeEWS,
		SourceSkipTLSVerify: true,
		DestinationAccount:  "ali@example.com",
		DestinationPassword: "dst-pass",
		DestinationServer:   "127.0.0.1",
		DestinationPort:     dstPort,
		DestTLSMode:         model.TLSModeNone,
		SyncMail:            true,
	}

	res := runner.Run(context.Background(), task, "task_42.log", func(p model.TaskProgress) {
		progressUpdates++
	})

	if res.Status != model.TaskStatusDone {
		t.Fatalf("expected Done, got status=%s err=%s (%s)", res.Status, res.ErrorDetail, res.ErrorCategory)
	}
	if res.MessagesCopied != 2 {
		t.Fatalf("expected 2 messages copied (1 skipped by dedup), got %d", res.MessagesCopied)
	}
	if progressUpdates < 3 {
		t.Fatalf("expected live progress callbacks, got %d", progressUpdates)
	}

	destIMAP.mu.Lock()
	appendedCount := len(destIMAP.appended)
	destIMAP.mu.Unlock()
	if appendedCount != 2 {
		t.Fatalf("expected 2 APPEND calls on destination, got %d", appendedCount)
	}

	logContent, err := os.ReadFile(filepath.Join(logDir, "task_42.log"))
	if err != nil || !strings.Contains(string(logContent), "copied=2 skipped=1") {
		t.Fatalf("unexpected log content: err=%v body=%s", err, string(logContent))
	}
}
