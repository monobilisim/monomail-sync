package ews

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildEndpointURL(t *testing.T) {
	tests := []struct {
		server  string
		port    int
		want    string
		wantErr bool
	}{
		{"mail.example.com", 443, "https://mail.example.com/ews/exchange.asmx", false},
		{"mail.example.com", 8443, "https://mail.example.com:8443/ews/exchange.asmx", false},
		{"mail.example.com:9443", 443, "https://mail.example.com:9443/ews/exchange.asmx", false},
		{"https://mail.example.com/EWS/Exchange.asmx", 443, "https://mail.example.com/EWS/Exchange.asmx", false},
		{"https://mail.example.com", 443, "https://mail.example.com/ews/exchange.asmx", false},
		{"http://mail.example.com/ews/exchange.asmx", 443, "", true},
		{"https://user:pass@mail.example.com/ews/exchange.asmx", 443, "", true},
		{"", 443, "", true},
		{"mail.example.com\r\n", 443, "", true},
	}
	for _, tc := range tests {
		got, err := BuildEndpointURL(tc.server, tc.port)
		if tc.wantErr {
			if err == nil {
				t.Errorf("BuildEndpointURL(%q,%d) expected error, got %q", tc.server, tc.port, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("BuildEndpointURL(%q,%d) unexpected err: %v", tc.server, tc.port, err)
		}
		if got != tc.want {
			t.Errorf("BuildEndpointURL(%q,%d) = %q, want %q", tc.server, tc.port, got, tc.want)
		}
	}
}

func TestEWSClientWorkflow(t *testing.T) {
	mime1 := base64.StdEncoding.EncodeToString([]byte("Message-ID: <m1@example.com>\r\nSubject: Hello 1\r\n\r\nBody 1"))
	mime2 := base64.StdEncoding.EncodeToString([]byte("Message-ID: <m2@example.com>\r\nSubject: Hello 2\r\n\r\nBody 2"))

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		u, p, ok := r.BasicAuth()
		if !ok || u != "ali@example.com" || p != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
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
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="drafts-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="trash-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
  <m:GetFolderResponseMessage ResponseClass="Success"><m:Folders><t:Folder><t:FolderId Id="junk-id"/></t:Folder></m:Folders></m:GetFolderResponseMessage>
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
  <m:RootFolder IndexedPagingOffset="4" IncludesLastItemInRange="true"><t:Folders>
    <t:Folder><t:FolderId Id="inbox-id"/><t:ParentFolderId Id="root-id"/><t:DisplayName>Gelen Kutusu</t:DisplayName><t:TotalCount>2</t:TotalCount><t:FolderClass>IPF.Note</t:FolderClass></t:Folder>
    <t:Folder><t:FolderId Id="sub-id"/><t:ParentFolderId Id="inbox-id"/><t:DisplayName>Projeler</t:DisplayName><t:TotalCount>0</t:TotalCount><t:FolderClass>IPF.Note</t:FolderClass></t:Folder>
    <t:Folder><t:FolderId Id="sync-id"/><t:ParentFolderId Id="root-id"/><t:DisplayName>Eşitleme Sorunları</t:DisplayName><t:TotalCount>5</t:TotalCount><t:FolderClass>IPF.Note</t:FolderClass></t:Folder>
    <t:Folder><t:FolderId Id="sent-id"/><t:ParentFolderId Id="root-id"/><t:DisplayName>Gönderilmiş Öğeler</t:DisplayName><t:TotalCount>0</t:TotalCount><t:FolderClass>IPF.Note</t:FolderClass></t:Folder>
  </t:Folders></m:RootFolder>
</m:FindFolderResponseMessage></m:ResponseMessages></m:FindFolderResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "<m:FindItem"):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">
  <m:RootFolder IndexedPagingOffset="2" IncludesLastItemInRange="true"><t:Items>
    <t:Message><t:ItemId Id="item-1"/><t:DateTimeReceived>2026-12-01T10:00:00Z</t:DateTimeReceived><t:Size>1024</t:Size><t:InternetMessageId>&lt;m1@example.com&gt;</t:InternetMessageId><t:IsRead>true</t:IsRead></t:Message>
    <t:Message><t:ItemId Id="item-2"/><t:DateTimeReceived>2026-12-02T11:30:00Z</t:DateTimeReceived><t:Size>2048</t:Size><t:InternetMessageId>&lt;m2@example.com&gt;</t:InternetMessageId><t:IsRead>false</t:IsRead></t:Message>
  </t:Items></m:RootFolder>
</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`))
		case strings.Contains(body, "<m:GetItem>"):
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>
<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">
<m:ResponseMessages>
  <m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Message><t:ItemId Id="item-1"/><t:MimeContent>` + mime1 + `</t:MimeContent><t:DateTimeReceived>2026-12-01T10:00:00Z</t:DateTimeReceived><t:InternetMessageId>&lt;m1@example.com&gt;</t:InternetMessageId><t:IsRead>true</t:IsRead></t:Message></m:Items></m:GetItemResponseMessage>
  <m:GetItemResponseMessage ResponseClass="Success"><m:Items><t:Message><t:ItemId Id="item-2"/><t:MimeContent>` + mime2 + `</t:MimeContent><t:DateTimeReceived>2026-12-02T11:30:00Z</t:DateTimeReceived><t:InternetMessageId>&lt;m2@example.com&gt;</t:InternetMessageId><t:IsRead>false</t:IsRead></t:Message></m:Items></m:GetItemResponseMessage>
</m:ResponseMessages></m:GetItemResponse></s:Body></s:Envelope>`))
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

	ctx := context.Background()
	if _, err := cli.CheckReachability(ctx); err != nil {
		t.Fatalf("CheckReachability failed: %v", err)
	}
	if err := cli.ValidateCredentials(ctx); err != nil {
		t.Fatalf("ValidateCredentials failed: %v", err)
	}

	folders, err := cli.ListMailFolders(ctx)
	if err != nil {
		t.Fatalf("ListMailFolders failed: %v", err)
	}
	if len(folders) != 3 {
		t.Fatalf("expected 3 mail folders (excluding Eşitleme Sorunları), got %d: %+v", len(folders), folders)
	}
	if folders[0].IMAPPath != "INBOX" || folders[1].IMAPPath != "INBOX/Projeler" || folders[2].IMAPPath != "Sent" {
		t.Fatalf("unexpected folder paths: %+v", folders)
	}

	items, err := cli.ListFolderItems(ctx, "inbox-id")
	if err != nil {
		t.Fatalf("ListFolderItems failed: %v", err)
	}
	if len(items) != 2 || items[0].MessageID != "m1@example.com" || !items[0].IsRead || items[1].IsRead {
		t.Fatalf("unexpected items: %+v", items)
	}

	batch, err := cli.FetchMIMEBatch(ctx, []string{"item-1", "item-2"})
	if err != nil {
		t.Fatalf("FetchMIMEBatch failed: %v", err)
	}
	if len(batch) != 2 || !strings.Contains(string(batch[0].RawMIME), "Body 1") || !strings.Contains(string(batch[1].RawMIME), "Body 2") {
		t.Fatalf("unexpected MIME batch: %+v", batch)
	}

	badCli, _ := NewClient(Config{Server: srv.URL, SkipTLSVerify: true, Username: "ali@example.com", Password: "wrong"})
	defer badCli.Close()
	if err := badCli.ValidateCredentials(ctx); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("expected ErrAuthFailed, got %v", err)
	}
}
