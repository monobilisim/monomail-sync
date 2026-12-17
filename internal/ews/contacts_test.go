package ews

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

func newTestEWSClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c, err := NewClient(Config{
		Server:        srv.URL + "/ews/exchange.asmx",
		Username:      "u@example.com",
		Password:      "secret",
		SkipTLSVerify: true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(c.Close)
	return c
}

func unfoldVCardLines(raw []byte) []string {
	s := strings.ReplaceAll(string(raw), "\r\n ", "")
	s = strings.ReplaceAll(s, "\r\n\t", "")
	s = strings.TrimSuffix(s, "\r\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\r\n")
}

func TestListContactFoldersFilteringAndSuggested(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")

		switch {
		case strings.Contains(body, "<m:GetFolder>"):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">
  <soap:Body>
    <m:GetFolderResponse>
      <m:ResponseMessages>
        <m:GetFolderResponseMessage ResponseClass="Success">
          <m:Folders>
            <t:ContactsFolder><t:FolderId Id="contacts-root"/></t:ContactsFolder>
          </m:Folders>
        </m:GetFolderResponseMessage>
        <m:GetFolderResponseMessage ResponseClass="Success">
          <m:Folders>
            <t:Folder><t:FolderId Id="deleted-id"/></t:Folder>
          </m:Folders>
        </m:GetFolderResponseMessage>
        <m:GetFolderResponseMessage ResponseClass="Success">
          <m:Folders>
            <t:Folder><t:FolderId Id="msg-root"/></t:Folder>
          </m:Folders>
        </m:GetFolderResponseMessage>
      </m:ResponseMessages>
    </m:GetFolderResponse>
  </soap:Body>
</soap:Envelope>`)
		case strings.Contains(body, "<m:FindFolder"):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">
  <soap:Body>
    <m:FindFolderResponse>
      <m:ResponseMessages>
        <m:FindFolderResponseMessage ResponseClass="Success">
          <m:RootFolder IndexedPagingOffset="12" IncludesLastItemInRange="true">
            <t:Folders>
              <t:Folder>
                <t:FolderId Id="inbox-id"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>Inbox</t:DisplayName>
                <t:TotalCount>10</t:TotalCount>
                <t:FolderClass>IPF.Note</t:FolderClass>
              </t:Folder>
              <t:Folder>
                <t:FolderId Id="deleted-regular-sub"/>
                <t:ParentFolderId Id="deleted-id"/>
                <t:DisplayName>Deleted Sub</t:DisplayName>
                <t:TotalCount>0</t:TotalCount>
                <t:FolderClass>IPF.Note</t:FolderClass>
              </t:Folder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-root"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>Kişiler</t:DisplayName>
                <t:TotalCount>42</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-sub-1"/>
                <t:ParentFolderId Id="contacts-root"/>
                <t:DisplayName>Tedarikçiler</t:DisplayName>
                <t:TotalCount>5</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-suggested"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>Suggested Contacts</t:DisplayName>
                <t:TotalCount>12</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-suggested-tr"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>Önerilen Kişiler</t:DisplayName>
                <t:TotalCount>8</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-rc"/>
                <t:ParentFolderId Id="contacts-root"/>
                <t:DisplayName>Recipient Cache</t:DisplayName>
                <t:TotalCount>100</t:TotalCount>
                <t:FolderClass>IPF.Contact.RecipientCache</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-gal"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>GAL Contacts</t:DisplayName>
                <t:TotalCount>50</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-org"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>Organizational Contacts</t:DisplayName>
                <t:TotalCount>30</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-ext"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>ExternalContacts</t:DisplayName>
                <t:TotalCount>7</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-pcc"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>PeopleCentricConversation Buddies</t:DisplayName>
                <t:TotalCount>3</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-quick"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>Quick Contacts</t:DisplayName>
                <t:TotalCount>4</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-companies"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>Companies</t:DisplayName>
                <t:TotalCount>2</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-guid-1"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>{06967759-274D-40B2-A3EB-D7F9E73727D7}</t:DisplayName>
                <t:TotalCount>1</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-guid-2"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>{A9E2BC46-B3A0-4243-B315-60D991004455}</t:DisplayName>
                <t:TotalCount>1</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-sirketler"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>Şirketler</t:DisplayName>
                <t:TotalCount>3</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-alici-onbellegi"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>Alıcı Önbelleği</t:DisplayName>
                <t:TotalCount>15</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-hizli"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>Hızlı Kişiler</t:DisplayName>
                <t:TotalCount>2</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-kurulus"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>Kuruluş Kişileri</t:DisplayName>
                <t:TotalCount>4</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-dis"/>
                <t:ParentFolderId Id="msg-root"/>
                <t:DisplayName>Dış Kişiler</t:DisplayName>
                <t:TotalCount>1</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
              <t:ContactsFolder>
                <t:FolderId Id="contacts-deleted"/>
                <t:ParentFolderId Id="deleted-regular-sub"/>
                <t:DisplayName>Silinen Kişiler</t:DisplayName>
                <t:TotalCount>9</t:TotalCount>
                <t:FolderClass>IPF.Contact</t:FolderClass>
              </t:ContactsFolder>
            </t:Folders>
          </m:RootFolder>
        </m:FindFolderResponseMessage>
      </m:ResponseMessages>
    </m:FindFolderResponse>
  </soap:Body>
</soap:Envelope>`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	c := newTestEWSClient(t, srv)
	folders, err := c.ListContactFolders(context.Background())
	if err != nil {
		t.Fatalf("ListContactFolders: %v", err)
	}

	if len(folders) != 4 {
		t.Fatalf("got %d folders, want 4: %+v", len(folders), folders)
	}

	byID := make(map[string]ContactFolder, len(folders))
	for _, f := range folders {
		byID[f.ID] = f
	}

	def, ok := byID["contacts-root"]
	if !ok || !def.IsDefault || def.IsSuggested || def.Path != "Contacts" || def.TotalCount != 42 {
		t.Fatalf("unexpected default folder: %+v", def)
	}
	sub, ok := byID["contacts-sub-1"]
	if !ok || sub.IsDefault || sub.IsSuggested || sub.Path != "Tedarikçiler" || sub.TotalCount != 5 {
		t.Fatalf("unexpected sub folder: %+v", sub)
	}
	sug, ok := byID["contacts-suggested"]
	if !ok || sug.IsDefault || !sug.IsSuggested || sug.Path != "Suggested Contacts" || sug.TotalCount != 12 {
		t.Fatalf("unexpected suggested folder: %+v", sug)
	}
	sugTR, ok := byID["contacts-suggested-tr"]
	if !ok || sugTR.IsDefault || !sugTR.IsSuggested || sugTR.Path != "Önerilen Kişiler" || sugTR.TotalCount != 8 {
		t.Fatalf("unexpected Turkish suggested folder: %+v", sugTR)
	}
}

func TestListContactItemsPaginationAndSchema(t *testing.T) {
	pageCalls := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		if strings.Contains(body, `FieldURI="item:DisplayName"`) {
			t.Fatalf("invalid EWS FieldURI item:DisplayName requested:\n%s", body)
		}
		for _, wantURI := range []string{`FieldURI="item:ItemClass"`, `FieldURI="item:Subject"`, `FieldURI="contacts:DisplayName"`} {
			if !strings.Contains(body, wantURI) {
				t.Fatalf("missing required FieldURI %s in FindItem:\n%s", wantURI, body)
			}
		}
		if !strings.Contains(body, `Traversal="Shallow"`) {
			t.Fatalf("expected Shallow traversal:\n%s", body)
		}
		pageCalls++
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		if strings.Contains(body, `Offset="0"`) {
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">
  <soap:Body>
    <m:FindItemResponse>
      <m:ResponseMessages>
        <m:FindItemResponseMessage ResponseClass="Success">
          <m:RootFolder IndexedPagingOffset="2" IncludesLastItemInRange="false">
            <t:Items>
              <t:Contact>
                <t:ItemId Id="c-1"/>
                <t:ItemClass>IPM.Contact</t:ItemClass>
                <t:Subject>Subject Fallback</t:Subject>
                <t:DisplayName>Ayşe Yılmaz</t:DisplayName>
              </t:Contact>
              <t:DistributionList>
                <t:ItemId Id="dl-1"/>
                <t:ItemClass>IPM.DistList</t:ItemClass>
                <t:Subject>Ekip</t:Subject>
              </t:DistributionList>
            </t:Items>
          </m:RootFolder>
        </m:FindItemResponseMessage>
      </m:ResponseMessages>
    </m:FindItemResponse>
  </soap:Body>
</soap:Envelope>`)
			return
		}
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">
  <soap:Body>
    <m:FindItemResponse>
      <m:ResponseMessages>
        <m:FindItemResponseMessage ResponseClass="Success">
          <m:RootFolder IndexedPagingOffset="3" IncludesLastItemInRange="true">
            <t:Items>
              <t:Contact>
                <t:ItemId Id="c-2"/>
                <t:ItemClass>IPM.Contact</t:ItemClass>
                <t:Subject>Mehmet Kaya</t:Subject>
              </t:Contact>
            </t:Items>
          </m:RootFolder>
        </m:FindItemResponseMessage>
      </m:ResponseMessages>
    </m:FindItemResponse>
  </soap:Body>
</soap:Envelope>`)
	}))
	defer srv.Close()

	c := newTestEWSClient(t, srv)
	items, err := c.ListContactItems(context.Background(), "contacts-root")
	if err != nil {
		t.Fatalf("ListContactItems: %v", err)
	}
	if pageCalls != 2 {
		t.Fatalf("pageCalls = %d, want 2", pageCalls)
	}
	if len(items) != 3 {
		t.Fatalf("got %d items, want 3: %+v", len(items), items)
	}
	if items[0].ID != "c-1" || items[0].ItemClass != "IPM.Contact" || items[0].DisplayName != "Ayşe Yılmaz" {
		t.Fatalf("unexpected item[0]: %+v", items[0])
	}
	if items[1].ID != "dl-1" || items[1].ItemClass != "IPM.DistList" || items[1].DisplayName != "Ekip" {
		t.Fatalf("unexpected item[1]: %+v", items[1])
	}
	if items[2].ID != "c-2" || items[2].DisplayName != "Mehmet Kaya" {
		t.Fatalf("unexpected item[2]: %+v", items[2])
	}
}

func TestContactToVCard3FullAndEdgeCases(t *testing.T) {
	photo := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
	in := RawContact{
		ID:          "item-id-turkish-1",
		DisplayName: "Ayşe Yılmaz, Dr.",
		GivenName:   "Ayşe",
		MiddleName:  "Nur",
		Surname:     "Yılmaz",
		NamePrefix:  "Dr.",
		Nickname:    "ayse",
		CompanyName: "Mono Bilişim; Teknoloji A.Ş.",
		Department:  "Altyapı, Sistem",
		JobTitle:    "Kıdemli Sistem Mühendisi",
		Role:        "DevOps",
		Emails: []string{
			"SMTP:ayse@mono.tr",
			"/O=EXCHANGELABS/OU=EXCHANGE ADMINISTRATIVE GROUP/CN=RECIPIENTS/CN=AYSE",
			"ayse.yedek@example.com",
			"not-an-email",
			"bad space@example.com",
		},
		Phones: []ContactPhone{
			{Type: "BusinessPhone", Number: "+90 212 555 0101"},
			{Type: "MobilePhone", Number: "+90 532 555 0202"},
			{Type: "HomePhone", Number: "+90 216 555 0303"},
			{Type: "BusinessFax", Number: "+90 212 555 0109"},
			{Type: "HomeFax", Number: "+90 216 555 0309"},
			{Type: "OtherTelephone", Number: "+90 850 555 0404"},
			{Type: "Pager", Number: "12345"},
		},
		Addresses: []ContactAddress{
			{
				Type:       "Business",
				Street:     "Büyükdere Cad. No: 10, Kat: 3",
				City:       "İstanbul",
				State:      "Şişli",
				PostalCode: "34394",
				Country:    "Türkiye",
			},
			{
				Type:   "Home",
				Street: "Bağdat Cad. No: 5",
				City:   "İstanbul",
			},
			{
				Type: "Other",
				City: "Ankara",
			},
		},
		Birthday:   "1990-05-15T00:00:00+03:00",
		URLs:       []string{"https://mono.tr/ayse"},
		Categories: []string{"VIP", "İş, Ortağı"},
		Notes:      "<html><head><style>p{margin:0}</style></head><body><p>Birinci satır, test; notu.</p><p>İkinci satır &amp; detay.</p></body></html>",
		Photo:      photo,
	}

	rawVCard, uid := ContactToVCard3(in)
	sum := sha256.Sum256([]byte(in.ID))
	wantUID := fmt.Sprintf("ews-contact-%x", sum[:12])
	if uid != wantUID {
		t.Fatalf("uid = %q, want %q", uid, wantUID)
	}

	vcardStr := string(rawVCard)
	if !strings.HasPrefix(vcardStr, "BEGIN:VCARD\r\nVERSION:3.0\r\n") {
		t.Fatalf("missing vCard header:\n%s", vcardStr)
	}
	if !strings.HasSuffix(vcardStr, "\r\nEND:VCARD\r\n") {
		t.Fatalf("missing vCard footer:\n%s", vcardStr)
	}
	withoutCRLF := strings.ReplaceAll(vcardStr, "\r\n", "")
	if strings.ContainsAny(withoutCRLF, "\r\n") {
		t.Fatalf("found bare CR or LF in vCard output:\n%s", vcardStr)
	}

	physLines := strings.Split(strings.TrimSuffix(vcardStr, "\r\n"), "\r\n")
	for i, pl := range physLines {
		if len(pl) > 75 {
			t.Fatalf("line %d exceeds 75 octets (%d): %q", i, len(pl), pl)
		}
		if !utf8.ValidString(pl) {
			t.Fatalf("line %d is invalid UTF-8: %x", i, pl)
		}
	}

	unfolded := strings.Join(unfoldVCardLines(rawVCard), "\n")
	wantFragments := []string{
		"UID:" + wantUID,
		`FN:Ayşe Yılmaz\, Dr.`,
		`N:Yılmaz;Ayşe;Nur;Dr.;`,
		`NICKNAME:ayse`,
		`ORG:Mono Bilişim\; Teknoloji A.Ş.;Altyapı\, Sistem`,
		`TITLE:Kıdemli Sistem Mühendisi`,
		`ROLE:DevOps`,
		`EMAIL;TYPE=INTERNET:ayse@mono.tr`,
		`EMAIL;TYPE=INTERNET:ayse.yedek@example.com`,
		`TEL;TYPE=WORK,VOICE:+90 212 555 0101`,
		`TEL;TYPE=CELL,VOICE:+90 532 555 0202`,
		`TEL;TYPE=HOME,VOICE:+90 216 555 0303`,
		`TEL;TYPE=WORK,FAX:+90 212 555 0109`,
		`TEL;TYPE=HOME,FAX:+90 216 555 0309`,
		`TEL;TYPE=VOICE:+90 850 555 0404`,
		`TEL;TYPE=PAGER:12345`,
		`ADR;TYPE=WORK:;;Büyükdere Cad. No: 10\, Kat: 3;İstanbul;Şişli;34394;Türkiye`,
		`ADR;TYPE=HOME:;;Bağdat Cad. No: 5;İstanbul;;;`,
		`ADR;TYPE=OTHER:;;;Ankara;;;`,
		`BDAY:1990-05-15`,
		`URL:https://mono.tr/ayse`,
		`CATEGORIES:VIP,İş\, Ortağı`,
		`NOTE:Birinci satır\, test\; notu.\nİkinci satır & detay.`,
		`PHOTO;ENCODING=b;TYPE=JPEG:` + base64.StdEncoding.EncodeToString(photo),
	}
	for _, want := range wantFragments {
		if !strings.Contains(unfolded, want) {
			t.Fatalf("missing %q in unfolded vCard:\n%s", want, unfolded)
		}
	}
	if strings.Contains(unfolded, "EXCHANGELABS") || strings.Contains(unfolded, "SMTP:") || strings.Contains(unfolded, "not-an-email") || strings.Contains(unfolded, "bad space") {
		t.Fatalf("invalid email leaked into vCard:\n%s", unfolded)
	}

	// FN fallback chain
	cases := []struct {
		name string
		in   RawContact
		want string
	}{
		{
			name: "given_surname",
			in:   RawContact{ID: "1", GivenName: "Ahmet", Surname: "Demir", Emails: []string{"a@b.tr"}, CompanyName: "Co"},
			want: "FN:Ahmet Demir",
		},
		{
			name: "email_after_dropping_x500",
			in:   RawContact{ID: "2", Emails: []string{"/O=EX/CN=X", "SMTP:kisi@mono.tr"}, CompanyName: "Co"},
			want: "FN:kisi@mono.tr",
		},
		{
			name: "company",
			in:   RawContact{ID: "3", CompanyName: "Mono Ltd"},
			want: "FN:Mono Ltd",
		},
		{
			name: "unnamed",
			in:   RawContact{ID: "4"},
			want: "FN:Unnamed Contact",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vc, _ := ContactToVCard3(tc.in)
			lines := strings.Join(unfoldVCardLines(vc), "\n")
			if !strings.Contains(lines, tc.want) {
				t.Fatalf("got:\n%s\nwant line: %s", lines, tc.want)
			}
		})
	}

	// UTF-8 boundary folding + oversized photo omission
	longTurkish := strings.Repeat("ğüşiöçıĞÜŞİÖÇ", 15) + "🚀" + strings.Repeat("ş", 15)
	vcLong, _ := ContactToVCard3(RawContact{
		ID:          "long-utf8",
		DisplayName: longTurkish,
		Photo:       bytes.Repeat([]byte{0xff}, MaxContactPhotoBytes+1),
	})
	for i, pl := range strings.Split(strings.TrimSuffix(string(vcLong), "\r\n"), "\r\n") {
		if len(pl) > 75 {
			t.Fatalf("UTF-8 line %d exceeds 75 octets (%d): %q", i, len(pl), pl)
		}
		if !utf8.ValidString(pl) {
			t.Fatalf("UTF-8 line %d split rune: %x", i, pl)
		}
	}
	unfoldedLong := strings.Join(unfoldVCardLines(vcLong), "\n")
	if !strings.Contains(unfoldedLong, "FN:"+longTurkish) {
		t.Fatalf("unfolded UTF-8 string corrupted:\n%s", unfoldedLong)
	}
	if strings.Contains(unfoldedLong, "PHOTO;") {
		t.Fatalf("oversized photo must be omitted")
	}
}

func TestFetchContactsBatchSkipsDistListAndHandlesPhotoOverflow(t *testing.T) {
	smallJPEG := []byte{0xff, 0xd8, 0xff, 0xe0, 0x01, 0x02, 0x03}
	smallJPEGB64 := base64.StdEncoding.EncodeToString(smallJPEG)

	var getItemBodies []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")

		switch {
		case strings.Contains(body, "<m:GetItem>"):
			getItemBodies = append(getItemBodies, body)
			if strings.Contains(body, `Id="dl-1"`) {
				t.Fatalf("GetItem must not be called for IPM.DistList:\n%s", body)
			}
			if !strings.Contains(body, "<t:BaseShape>AllProperties</t:BaseShape>") {
				t.Fatalf("expected BaseShape AllProperties in GetItem:\n%s", body)
			}
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">
  <soap:Body>
    <m:GetItemResponse>
      <m:ResponseMessages>
        <m:GetItemResponseMessage ResponseClass="Success">
          <m:Items>
            <t:Contact>
              <t:ItemId Id="c-big-photo"/>
              <t:ItemClass>IPM.Contact</t:ItemClass>
              <t:DisplayName>Büyük Foto</t:DisplayName>
              <t:EmailAddresses>
                <t:Entry Key="EmailAddress1">SMTP:big@example.com</t:Entry>
              </t:EmailAddresses>
              <t:HasPicture>true</t:HasPicture>
              <t:Attachments>
                <t:FileAttachment>
                  <t:AttachmentId Id="att-big"/>
                  <t:Name>ContactPicture.jpg</t:Name>
                  <t:ContentType>image/jpeg</t:ContentType>
                  <t:Size>600000</t:Size>
                  <t:IsContactPhoto>true</t:IsContactPhoto>
                </t:FileAttachment>
              </t:Attachments>
            </t:Contact>
          </m:Items>
        </m:GetItemResponseMessage>
        <m:GetItemResponseMessage ResponseClass="Success">
          <m:Items>
            <t:Contact>
              <t:ItemId Id="c-good-photo"/>
              <t:ItemClass>IPM.Contact</t:ItemClass>
              <t:DisplayName>Küçük Foto</t:DisplayName>
              <t:EmailAddresses>
                <t:Entry Key="EmailAddress1">good@example.com</t:Entry>
              </t:EmailAddresses>
              <t:HasPicture>true</t:HasPicture>
              <t:Attachments>
                <t:FileAttachment>
                  <t:AttachmentId Id="att-small"/>
                  <t:Name>ContactPicture.jpg</t:Name>
                  <t:ContentType>image/jpeg</t:ContentType>
                  <t:Size>7</t:Size>
                  <t:IsContactPhoto>true</t:IsContactPhoto>
                </t:FileAttachment>
              </t:Attachments>
            </t:Contact>
          </m:Items>
        </m:GetItemResponseMessage>
        <m:GetItemResponseMessage ResponseClass="Success">
          <m:Items>
            <t:Contact>
              <t:ItemId Id="c-err-photo"/>
              <t:ItemClass>IPM.Contact</t:ItemClass>
              <t:DisplayName>Hatalı Foto</t:DisplayName>
              <t:HasPicture>true</t:HasPicture>
              <t:Attachments>
                <t:FileAttachment>
                  <t:AttachmentId Id="att-err"/>
                  <t:Name>ContactPicture.jpg</t:Name>
                  <t:ContentType>image/jpeg</t:ContentType>
                  <t:Size>1024</t:Size>
                  <t:IsContactPhoto>true</t:IsContactPhoto>
                </t:FileAttachment>
              </t:Attachments>
            </t:Contact>
          </m:Items>
        </m:GetItemResponseMessage>
      </m:ResponseMessages>
    </m:GetItemResponse>
  </soap:Body>
</soap:Envelope>`)
		case strings.Contains(body, "<m:GetAttachment>"):
			if strings.Contains(body, `Id="att-big"`) {
				t.Fatalf("GetAttachment should not be called for oversized photo att-big")
			}
			if strings.Contains(body, `Id="att-err"`) {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">
  <soap:Body>
    <m:GetAttachmentResponse>
      <m:ResponseMessages>
        <m:GetAttachmentResponseMessage ResponseClass="Error">
          <m:MessageText>attachment missing</m:MessageText>
          <m:ResponseCode>ErrorItemNotFound</m:ResponseCode>
        </m:GetAttachmentResponseMessage>
      </m:ResponseMessages>
    </m:GetAttachmentResponse>
  </soap:Body>
</soap:Envelope>`)
				return
			}
			_, _ = io.WriteString(w, fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">
  <soap:Body>
    <m:GetAttachmentResponse>
      <m:ResponseMessages>
        <m:GetAttachmentResponseMessage ResponseClass="Success">
          <m:Attachments>
            <t:FileAttachment>
              <t:AttachmentId Id="att-small"/>
              <t:ContentType>image/jpeg</t:ContentType>
              <t:Content>%s</t:Content>
            </t:FileAttachment>
          </m:Attachments>
        </m:GetAttachmentResponseMessage>
      </m:ResponseMessages>
    </m:GetAttachmentResponse>
  </soap:Body>
</soap:Envelope>`, smallJPEGB64))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	c := newTestEWSClient(t, srv)
	cards, err := c.FetchContactsBatch(context.Background(), []ContactItemSummary{
		{ID: "dl-1", ItemClass: "IPM.DistList", DisplayName: "Ekip"},
		{ID: "c-big-photo", ItemClass: "IPM.Contact", DisplayName: "Büyük Foto"},
		{ID: "c-good-photo", ItemClass: "IPM.Contact", DisplayName: "Küçük Foto"},
		{ID: "c-err-photo", ItemClass: "IPM.Contact", DisplayName: "Hatalı Foto"},
	})
	if err != nil {
		t.Fatalf("FetchContactsBatch: %v", err)
	}
	if len(cards) != 4 {
		t.Fatalf("got %d cards, want 4", len(cards))
	}
	if len(getItemBodies) != 1 {
		t.Fatalf("expected 1 GetItem call, got %d", len(getItemBodies))
	}

	if !cards[0].Skipped || cards[0].SkipReason != "distribution list" || cards[0].Err != nil || cards[0].DisplayName != "Ekip" {
		t.Fatalf("unexpected distlist card: %+v", cards[0])
	}

	if cards[1].Err != nil || cards[1].Skipped {
		t.Fatalf("big photo contact should succeed: %+v", cards[1])
	}
	if strings.Contains(string(cards[1].RawVCard), "PHOTO;") {
		t.Fatalf("oversized photo must be omitted from vCard:\n%s", string(cards[1].RawVCard))
	}

	if cards[2].Err != nil || cards[2].Skipped {
		t.Fatalf("good photo contact should succeed: %+v", cards[2])
	}
	unfoldedGood := strings.Join(unfoldVCardLines(cards[2].RawVCard), "\n")
	if !strings.Contains(unfoldedGood, "PHOTO;ENCODING=b;TYPE=JPEG:"+smallJPEGB64) {
		t.Fatalf("expected JPEG photo in vCard:\n%s", unfoldedGood)
	}

	if cards[3].Err != nil || cards[3].Skipped {
		t.Fatalf("photo error must not fail contact: %+v", cards[3])
	}
	if strings.Contains(string(cards[3].RawVCard), "PHOTO;") {
		t.Fatalf("failed photo must be omitted:\n%s", string(cards[3].RawVCard))
	}
}

func TestFetchContactsBatchChunkingAndErrorIsolation(t *testing.T) {
	items := make([]ContactItemSummary, 27)
	for i := range items {
		items[i] = ContactItemSummary{
			ID:          fmt.Sprintf("c-%02d", i),
			ItemClass:   "IPM.Contact",
			DisplayName: fmt.Sprintf("Kişi %02d", i),
		}
	}

	batchSizes := []int{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		cnt := strings.Count(body, "<t:ItemId ")
		batchSizes = append(batchSizes, cnt)

		// Fail trailing chunk (2 items) with HTTP 500 to test error isolation preserving first 25 healthy items.
		if cnt == 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if cnt == 1 && strings.Contains(body, `Id="c-26"`) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		var msgs strings.Builder
		for i := 0; i < 27; i++ {
			id := fmt.Sprintf("c-%02d", i)
			if strings.Contains(body, fmt.Sprintf(`Id="%s"`, id)) {
				msgs.WriteString(fmt.Sprintf(`
        <m:GetItemResponseMessage ResponseClass="Success">
          <m:Items>
            <t:Contact>
              <t:ItemId Id="%s"/>
              <t:ItemClass>IPM.Contact</t:ItemClass>
              <t:DisplayName>Kişi %02d</t:DisplayName>
            </t:Contact>
          </m:Items>
        </m:GetItemResponseMessage>`, id, i))
			}
		}
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">
  <soap:Body>
    <m:GetItemResponse>
      <m:ResponseMessages>%s
      </m:ResponseMessages>
    </m:GetItemResponse>
  </soap:Body>
</soap:Envelope>`, msgs.String())
	}))
	defer srv.Close()

	c := newTestEWSClient(t, srv)
	cards, err := c.FetchContactsBatch(context.Background(), items)
	if err != nil {
		t.Fatalf("FetchContactsBatch should isolate trailing errors, got err: %v", err)
	}
	if len(cards) != 27 {
		t.Fatalf("got %d cards, want 27", len(cards))
	}
	if batchSizes[0] != 25 {
		t.Fatalf("first batch size = %d, want 25", batchSizes[0])
	}
	for i := 0; i < 26; i++ {
		if cards[i].Err != nil || len(cards[i].RawVCard) == 0 {
			t.Fatalf("card[%d] should succeed, got err=%v", i, cards[i].Err)
		}
	}
	if cards[26].Err == nil {
		t.Fatalf("card[26] should report error after per-item fallback failed")
	}
}

func TestContactHTMLTurkishAndPlainTextNotesAndEmailFiltering(t *testing.T) {
	// (a) Turkish İ before <head>/<style> must not corrupt UTF-8 byte offsets or drop text.
	htmlNoteVC, _ := ContactToVCard3(RawContact{
		ID:          "html-tr-1",
		DisplayName: "İrem Kaya",
		Notes:       "İstanbul İletişim <header>Başlık</header><head><style>p{color:red}</style></head><p>İçerik &amp; <ayse@mono.tr></p>",
		NotesIsHTML: true,
		Emails: []string{
			"SMTP:irem@mono.tr",
			"EX:/o=org/cn=a@b.tr",
			"X400:c=US;a= ;p=Org;o=Ex;dda:SMTP=a@b.tr",
		},
		Phones:    []ContactPhone{{Type: "WORK,VOICE;VALUE=TEXT\r\nX-BAD:1", Number: "555"}},
		Photo:     []byte{0xff, 0xd8, 0xff},
		PhotoType: "JPEG\r\nX-INJECT:bad",
	})
	unfoldedHTML := strings.Join(unfoldVCardLines(htmlNoteVC), "\n")
	if !strings.Contains(unfoldedHTML, `NOTE:İstanbul İletişim Başlık\nİçerik & <ayse@mono.tr>`) {
		t.Fatalf("Turkish HTML note mangled:\n%s", unfoldedHTML)
	}
	if strings.Contains(unfoldedHTML, "o=org") || strings.Contains(unfoldedHTML, "X400") {
		t.Fatalf("malformed EX/X400 email leaked:\n%s", unfoldedHTML)
	}
	if !strings.Contains(unfoldedHTML, "EMAIL;TYPE=INTERNET:irem@mono.tr") {
		t.Fatalf("valid SMTP email missing:\n%s", unfoldedHTML)
	}
	if strings.Contains(unfoldedHTML, "X-INJECT") || strings.Contains(unfoldedHTML, "X-BAD") || strings.Contains(unfoldedHTML, "VALUE=TEXT") {
		t.Fatalf("unsanitized parameter token leaked:\n%s", unfoldedHTML)
	}
	if !strings.Contains(unfoldedHTML, "TEL;TYPE=VOICE:555") {
		t.Fatalf("expected sanitized phone fallback to VOICE:\n%s", unfoldedHTML)
	}
	if !strings.Contains(unfoldedHTML, "PHOTO;ENCODING=b;TYPE=JPEG:") {
		t.Fatalf("expected sanitized photo fallback to JPEG:\n%s", unfoldedHTML)
	}

	// (b) Direct plain-text notes with <ayse@mono.tr> and x<y and z>w must remain intact.
	plainVC, _ := ContactToVCard3(RawContact{
		ID:          "plain-1",
		DisplayName: "Düz Not",
		Notes:       "İletişim <ayse@mono.tr> ve x<y and z>w",
	})
	unfoldedPlain := strings.Join(unfoldVCardLines(plainVC), "\n")
	if !strings.Contains(unfoldedPlain, "NOTE:İletişim <ayse@mono.tr> ve x<y and z>w") {
		t.Fatalf("plain-text note modified:\n%s", unfoldedPlain)
	}
}

func TestFetchContactsBatchRoutingTypeBodyTypeAndContactPictureFallback(t *testing.T) {
	smallJPEG := []byte{0xff, 0xd8, 0xff, 0xe0, 0x01, 0x02}
	smallJPEGB64 := base64.StdEncoding.EncodeToString(smallJPEG)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		body := string(bodyBytes)
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")

		switch {
		case strings.Contains(body, "<m:GetItem>"):
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">
  <soap:Body>
    <m:GetItemResponse>
      <m:ResponseMessages>
        <m:GetItemResponseMessage ResponseClass="Success">
          <m:Items>
            <t:Contact>
              <t:ItemId Id="c-rt"/>
              <t:ItemClass>IPM.Contact</t:ItemClass>
              <t:DisplayName>Can Test</t:DisplayName>
              <t:Body BodyType="Text">Mail &lt;ayse@mono.tr&gt; ve &lt;p&gt;x&lt;y and z&gt;w&lt;/p&gt;</t:Body>
              <t:EmailAddresses>
                <t:Entry Key="EmailAddress1" RoutingType="EX">/O=ORG/CN=CAN@EXAMPLE.COM</t:Entry>
                <t:Entry Key="EmailAddress2" RoutingType="SMTP">can@mono.tr</t:Entry>
                <t:Entry Key="EmailAddress3" RoutingType="X400">c=US;a= ;p=Org;o=Ex;dda:SMTP=can@mono.tr</t:Entry>
              </t:EmailAddresses>
              <t:HasPicture>true</t:HasPicture>
              <t:Attachments>
                <t:FileAttachment>
                  <t:AttachmentId Id="att-pic-fallback"/>
                  <t:Name>ContactPicture.jpg</t:Name>
                  <t:ContentType>image/jpeg</t:ContentType>
                  <t:Size>6</t:Size>
                  <t:IsContactPhoto>false</t:IsContactPhoto>
                </t:FileAttachment>
              </t:Attachments>
            </t:Contact>
          </m:Items>
        </m:GetItemResponseMessage>
      </m:ResponseMessages>
    </m:GetItemResponse>
  </soap:Body>
</soap:Envelope>`)
		case strings.Contains(body, "<m:GetAttachment>"):
			_, _ = io.WriteString(w, fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">
  <soap:Body>
    <m:GetAttachmentResponse>
      <m:ResponseMessages>
        <m:GetAttachmentResponseMessage ResponseClass="Success">
          <m:Attachments>
            <t:FileAttachment>
              <t:AttachmentId Id="att-pic-fallback"/>
              <t:ContentType>image/jpeg</t:ContentType>
              <t:Content>%s</t:Content>
            </t:FileAttachment>
          </m:Attachments>
        </m:GetAttachmentResponseMessage>
      </m:ResponseMessages>
    </m:GetAttachmentResponse>
  </soap:Body>
</soap:Envelope>`, smallJPEGB64))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	c := newTestEWSClient(t, srv)
	cards, err := c.FetchContactsBatch(context.Background(), []ContactItemSummary{
		{ID: "c-rt", ItemClass: "IPM.Contact", DisplayName: "Can Test"},
	})
	if err != nil {
		t.Fatalf("FetchContactsBatch: %v", err)
	}
	if len(cards) != 1 || cards[0].Err != nil {
		t.Fatalf("unexpected cards: %+v", cards)
	}
	unfolded := strings.Join(unfoldVCardLines(cards[0].RawVCard), "\n")
	if !strings.Contains(unfolded, "EMAIL;TYPE=INTERNET:can@mono.tr") {
		t.Fatalf("missing SMTP email:\n%s", unfolded)
	}
	if strings.Contains(unfolded, "CAN@EXAMPLE.COM") || strings.Contains(unfolded, "X400") {
		t.Fatalf("non-SMTP RoutingType leaked:\n%s", unfolded)
	}
	if !strings.Contains(unfolded, "NOTE:Mail <ayse@mono.tr> ve <p>x<y and z>w</p>") {
		t.Fatalf("BodyType=Text note should not strip tags:\n%s", unfolded)
	}
	if !strings.Contains(unfolded, "PHOTO;ENCODING=b;TYPE=JPEG:"+smallJPEGB64) {
		t.Fatalf("expected ContactPicture.jpg fallback photo:\n%s", unfolded)
	}
}

func TestFetchContactsBatchPropagatesAuthAndCancelDuringGetAttachment(t *testing.T) {
	t.Run("auth_failed", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bodyBytes, _ := io.ReadAll(r.Body)
			body := string(bodyBytes)
			if strings.Contains(body, "<m:GetAttachment>") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/xml; charset=utf-8")
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">
  <soap:Body>
    <m:GetItemResponse>
      <m:ResponseMessages>
        <m:GetItemResponseMessage ResponseClass="Success">
          <m:Items>
            <t:Contact>
              <t:ItemId Id="c-1"/>
              <t:ItemClass>IPM.Contact</t:ItemClass>
              <t:DisplayName>Auth Test</t:DisplayName>
              <t:HasPicture>true</t:HasPicture>
              <t:Attachments>
                <t:FileAttachment>
                  <t:AttachmentId Id="att-1"/>
                  <t:Size>100</t:Size>
                  <t:IsContactPhoto>true</t:IsContactPhoto>
                </t:FileAttachment>
              </t:Attachments>
            </t:Contact>
          </m:Items>
        </m:GetItemResponseMessage>
      </m:ResponseMessages>
    </m:GetItemResponse>
  </soap:Body>
</soap:Envelope>`)
		}))
		defer srv.Close()

		c := newTestEWSClient(t, srv)
		_, err := c.FetchContactsBatch(context.Background(), []ContactItemSummary{
			{ID: "c-1", ItemClass: "IPM.Contact", DisplayName: "Auth Test"},
		})
		if !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("err = %v, want ErrAuthFailed", err)
		}
	})

	t.Run("context_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bodyBytes, _ := io.ReadAll(r.Body)
			body := string(bodyBytes)
			if strings.Contains(body, "<m:GetAttachment>") {
				cancel()
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/xml; charset=utf-8")
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">
  <soap:Body>
    <m:GetItemResponse>
      <m:ResponseMessages>
        <m:GetItemResponseMessage ResponseClass="Success">
          <m:Items>
            <t:Contact>
              <t:ItemId Id="c-1"/>
              <t:ItemClass>IPM.Contact</t:ItemClass>
              <t:DisplayName>Cancel Test</t:DisplayName>
              <t:HasPicture>true</t:HasPicture>
              <t:Attachments>
                <t:FileAttachment>
                  <t:AttachmentId Id="att-1"/>
                  <t:Size>100</t:Size>
                  <t:IsContactPhoto>true</t:IsContactPhoto>
                </t:FileAttachment>
              </t:Attachments>
            </t:Contact>
          </m:Items>
        </m:GetItemResponseMessage>
      </m:ResponseMessages>
    </m:GetItemResponse>
  </soap:Body>
</soap:Envelope>`)
		}))
		defer srv.Close()

		c := newTestEWSClient(t, srv)
		_, err := c.FetchContactsBatch(ctx, []ContactItemSummary{
			{ID: "c-1", ItemClass: "IPM.Contact", DisplayName: "Cancel Test"},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestDeterministicContactUIDPhotoWarnAndDistListErrorIsolation(t *testing.T) {
	itemID := "AAMkAGI2THVSAAA="
	wantUID := DeterministicContactUID(itemID)
	_, vcardUID := ContactToVCard3(RawContact{ID: itemID, DisplayName: "Ali Veli"})
	if wantUID != vcardUID {
		t.Fatalf("DeterministicContactUID = %q, ContactToVCard3 UID = %q", wantUID, vcardUID)
	}
	if !strings.HasPrefix(wantUID, "ews-contact-") || len(wantUID) != len("ews-contact-")+24 {
		t.Fatalf("unexpected DeterministicContactUID format: %q", wantUID)
	}

	// Non-auth/non-context photo error populates PhotoWarn without failing the contact.
	t.Run("photo_warn_preserved", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bodyBytes, _ := io.ReadAll(r.Body)
			body := string(bodyBytes)
			if strings.Contains(body, "<m:GetAttachment>") {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/xml; charset=utf-8")
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages">
  <soap:Body>
    <m:GetItemResponse>
      <m:ResponseMessages>
        <m:GetItemResponseMessage ResponseClass="Success">
          <m:Items>
            <t:Contact>
              <t:ItemId Id="c-photo-err"/>
              <t:ItemClass>IPM.Contact</t:ItemClass>
              <t:DisplayName>Photo Warn</t:DisplayName>
              <t:HasPicture>true</t:HasPicture>
              <t:Attachments>
                <t:FileAttachment>
                  <t:AttachmentId Id="att-broken"/>
                  <t:Size>100</t:Size>
                  <t:IsContactPhoto>true</t:IsContactPhoto>
                </t:FileAttachment>
              </t:Attachments>
            </t:Contact>
          </m:Items>
        </m:GetItemResponseMessage>
      </m:ResponseMessages>
    </m:GetItemResponse>
  </soap:Body>
</soap:Envelope>`)
		}))
		defer srv.Close()

		c := newTestEWSClient(t, srv)
		cards, err := c.FetchContactsBatch(context.Background(), []ContactItemSummary{
			{ID: "c-photo-err", ItemClass: "IPM.Contact", DisplayName: "Photo Warn"},
		})
		if err != nil {
			t.Fatalf("FetchContactsBatch failed: %v", err)
		}
		if len(cards) != 1 || cards[0].Err != nil || len(cards[0].RawVCard) == 0 {
			t.Fatalf("expected valid contact card despite photo error, got %+v", cards)
		}
		if cards[0].PhotoWarn == "" {
			t.Fatalf("expected non-empty PhotoWarn when GetAttachment returns 500")
		}
	})

	// Single failing contact alongside skipped distlist records per-item Err and preserves Skipped distlist.
	t.Run("distlist_plus_single_failing_contact", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		c := newTestEWSClient(t, srv)
		cards, err := c.FetchContactsBatch(context.Background(), []ContactItemSummary{
			{ID: "dl-1", ItemClass: "IPM.DistList", DisplayName: "Team"},
			{ID: "c-fail", ItemClass: "IPM.Contact", DisplayName: "Broken Contact"},
		})
		if err != nil {
			t.Fatalf("expected nil batch err when non-auth failure occurs with distlist, got %v", err)
		}
		if len(cards) != 2 {
			t.Fatalf("got %d cards, want 2", len(cards))
		}
		if !cards[0].Skipped || cards[0].SkipReason != "distribution list" {
			t.Fatalf("expected card[0] skipped distlist, got %+v", cards[0])
		}
		if cards[1].Err == nil {
			t.Fatalf("expected card[1].Err to be recorded, got nil")
		}
	})
}
