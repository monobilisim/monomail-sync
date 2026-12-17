# Exchange (EWS) → Zimbra / CalDAV-CardDAV Takvim ve Kişi Taşıma Uygulama Planı

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Exchange (EWS) kaynaklı taşımalarda mevcut tekli ve toplu CSV görevleri içinde seçilebilir kapsamla (`E-posta`, `Takvim`, `Kişiler`) takvim etkinliklerini (tekil yinelenen istisnalar dahil) ve kişileri standart CalDAV/CardDAV üzerinden Zimbra veya uyumlu hedeflere güvenli, tekilleştirilmiş ve canlı takipli biçimde aktarmak.

**Architecture:** Mevcut `internal/ews` paketi takvim (`IPF.Appointment`) ve kişi (`IPF.Contact`) okuyucularıyla genişletilir; sıfır harici bağımlılıklı yeni `internal/dav` paketi HTTPS-only CalDAV/CardDAV keşfi, koleksiyon yönetimi ve `UID` tekilleştirmeli paralel yazım sağlar. `internal/syncer` içindeki EWS motoru seçili veri türlerini tek birleşik ilerleme çubuğu ve aşama bazlı hata izolasyonuyla peş peşe yürütür; SQLite şeması, Web API, i18n ve arayüz geriye uyumlu biçimde güncellenir.

**Architecture Diagram:**

```mermaid
graph TD
    UI["Web UI (index.html, domains.html, workspace.js)"] --> WebAPI["internal/web (tasks, bulk, domains)"]
    WebAPI --> Store["internal/store (SQLite: Domains, Tasks)"]
    WebAPI --> Manager["internal/syncer Manager (SSE + Workers)"]
    Manager --> Runner["runEWSMigration"]
    Runner -->|sync_mail| EWSMail["internal/ews (Mail)"]
    EWSMail --> IMAP["Destination IMAP"]
    Runner -->|sync_calendar| EWSCal["internal/ews/calendar.go (ICS + ModifiedOccurrences)"]
    EWSCal --> CalDAV["internal/dav/caldav.go (PROPFIND, MKCALENDAR, REPORT, PUT)"]
    Runner -->|sync_contacts| EWSCon["internal/ews/contacts.go (vCard 3.0)"]
    EWSCon --> CardDAV["internal/dav/carddav.go (PROPFIND, MKCOL, REPORT, PUT)"]
    CalDAV --> Target["Zimbra / CalDAV-CardDAV Server (/dav/)"]
    CardDAV --> Target
```

**Tech Stack:** Go 1.24+ (stdlib `net/http`, `encoding/xml`, `crypto/sha256`), SQLite (`go-sqlite3`), Gin, Go HTML templates, Vanilla JS, Server-Sent Events (SSE).

**Spec:** [2026-12-17-ews-calendar-contacts-migration-design.md](file:///home/omertahaoztop/Desktop/mono/monomail-sync/docs/superpowers/specs/2026-12-17-ews-calendar-contacts-migration-design.md)

## Global Constraints

- Yeni harici Go kütüphanesi veya harici çalışma zamanı servisi eklenmez (`go.mod` değişmez).
- CalDAV/CardDAV bağlantıları yalnız `https://` kabul eder; plaintext `http://` ve URL içinde gömülü kimlik bilgisi reddedilir.
- Otomatik HTTP yönlendirmesi kapalıdır (`CheckRedirect` `http.ErrUseLastResponse` döner); yalnız `.well-known` keşfinde aynı host ve `https://` şemasına izin verilir.
- Parolalar loga, hata mesajına, SSE olaylarına ve DB `error_detail` alanına asla yazılmaz.
- Eski SQLite veritabanları ve IMAP→IMAP görevleri bozulmadan çalışmaya devam eder (`sync_mail=1, sync_calendar=0, sync_contacts=0`).
- Tüm arayüz metinleri ve adım etiketleri `tr` ve `en` olarak doğru Türkçe karakterlerle (`ç, ğ, ı, İ, ö, ş, ü`) eklenir.
- Commit mesajları İngilizce, tek satır, ≤72 karakter, gövdesizdir; yorumlar yalnız kodun gösteremediği nedeni tek satırda açıklar.

## Review Focus

- **Katlı (folded) ICS `ATTENDEE`/`ORGANIZER` satırları:** RFC 5545'te uzun `ATTENDEE` satırları `\r\n ` ile birden fazla satıra bölünür; `NormalizeICSForCalDAV` önce satırları açıp (unfold) `SCHEDULE-AGENT=CLIENT` eklemeli, aksi halde `SCHEDULE-AGENT` yanlış satıra düşer veya var olan parametre kaçırılır (Task 2 testinde sabitlenir).
- **Yinelenen seride kısmi `ModifiedOccurrences` çekimi:** Exchange bir seride 20+ istisna döndüğünde veya bir istisna `GetItem` hatası verdiğinde ana etkinlik bozuk ICS üretmemeli, hata sayılıp raporlanmalıdır (Task 2 testinde sabitlenir).
- **Exchange X.500 DN ve boş ad içeren kişiler:** Kişinin `EmailAddress1` alanı `/O=EXCHANGELABS/...` biçiminde gelip `RoutingType` boşsa veya `DisplayName` boşsa `ContactToVCard3` geçersiz `EMAIL` yazmamalı ve geçerli bir `FN` fallback üretmelidir (Task 3 testinde sabitlenir).
- **Zimbra `405/409` koleksiyon çakışmasında ikinci çalıştırma (Retry):** İlk çalıştırmada `Projeler` takvimi aynı isimli e-posta klasörüyle çakışıp `Projeler (Calendar)` olarak açıldığında, ikinci çalıştırmada `EnsureCalendar("Projeler")` yeniden `MKCALENDAR` denemeden mevcut `Projeler (Calendar)` koleksiyonunu eşleştirmelidir (Task 4 testinde sabitlenir).
- **Eski API istemcilerinin `sync_mail` göndermemesi ve IMAP kaynaklı görevde `sync_calendar=true` gönderilmesi:** JSON'da `sync_mail` alanı yoksa varsayılan `true` olmalı; IMAP kaynaklı görevde takvim/kişi istenirse `400 Bad Request` dönmelidir (Task 1 ve Task 6 testlerinde sabitlenir).

---

### Task 1: Model ve SQLite Store Genişletmeleri

**Files:**
- Modify: `internal/model/models.go`
- Modify: `internal/store/sqlite.go`
- Modify: `internal/store/domains.go`
- Modify: `internal/store/tasks.go`
- Test: `internal/store/store_test.go`

**Interfaces:**
- Consumes: mevcut `Store`, `ensureColumns`, `model.Domain`, `model.Task`, `model.TLSMode`.
- Produces:
  - `model.Domain.DestDAVURL string` (`json:"dest_dav_url"`)
  - `model.Task`: `SyncMail bool` (`json:"sync_mail"`), `SyncCalendar bool` (`json:"sync_calendar"`), `SyncContacts bool` (`json:"sync_contacts"`), `DestDAVURL string` (`json:"dest_dav_url"`), `CalendarEventsCopied int` (`json:"calendar_events_copied"`), `ContactsCopied int` (`json:"contacts_copied"`)
  - `model.Task.HasAnySyncScope() bool`
  - `store.Store.CompleteTaskWithCounts(ctx context.Context, id int64, status model.TaskStatus, phase model.TaskPhase, msgsCopied, calCopied, contactsCopied int, bytesTransferred int64, errCat model.SyncErrorCategory, errDetail, errHint string, steps []model.TaskStep) error` (mevcut `CompleteTask` buna `0, 0` geçirerek geriye uyumlu kalır)
  - `store.ValidateDAVURL(raw string) (string, error)` (boş geçerli; doluysa yalnız `https://`, gömülü kullanıcı bilgisi ve denetim karakteri yasak)

- [ ] **Step 1: Write the failing tests in `internal/store/store_test.go`**

```go
func TestDomainDestDAVURLPersistenceAndValidation(t *testing.T) {
	// 1) CreateDomain with DestDAVURL "https://mail.example.com/dav/" succeeds and GetDomain returns it.
	// 2) CreateDomain with "http://mail.example.com/dav/" returns ErrInvalidInput.
	// 3) CreateDomain with "https://user:pass@mail.example.com/dav/" returns ErrInvalidInput.
	// 4) UpdateDomain updates DestDAVURL to "" and persists empty string.
}

func TestTaskSyncScopePersistenceRetryAndComplete(t *testing.T) {
	// 1) CreateTask with SyncMail=false, SyncCalendar=true, SyncContacts=true on TLSModeEWS persists flags and inherits domain DestDAVURL.
	// 2) CreateTask with all scopes false returns ErrInvalidInput.
	// 3) CreateTask with SourceTLSMode=TLSModeTLS and SyncCalendar=true returns ErrInvalidInput.
	// 4) CompleteTaskWithCounts stores messages_copied=10, calendar_events_copied=7, contacts_copied=4.
	// 5) RetryTask resets calendar_events_copied=0 and contacts_copied=0 while keeping SyncMail=false, SyncCalendar=true, SyncContacts=true, DestDAVURL.
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test -v ./internal/store -run 'TestDomainDestDAVURL|TestTaskSyncScope'`
Expected: FAIL (compile error: undefined fields `DestDAVURL`, `SyncMail`, `CompleteTaskWithCounts`)

- [ ] **Step 3: Implement model fields, SQLite migrations, and store methods**

1. `internal/model/models.go`: `Domain` ve `Task` struct'larına `Interfaces` bloğundaki alanları ve `func (t Task) HasAnySyncScope() bool` metodunu ekle.
2. `internal/store/sqlite.go`: `Domains` için `ensureColumns("Domains", ...)` ile `dest_dav_url TEXT NOT NULL DEFAULT ''`, `Tasks` için `sync_mail INTEGER NOT NULL DEFAULT 1`, `sync_calendar INTEGER NOT NULL DEFAULT 0`, `sync_contacts INTEGER NOT NULL DEFAULT 0`, `dest_dav_url TEXT NOT NULL DEFAULT ''`, `calendar_events_copied INTEGER NOT NULL DEFAULT 0`, `contacts_copied INTEGER NOT NULL DEFAULT 0` kolonlarını ekle (hem `CREATE TABLE` hem `ensureColumns`).
3. `internal/store/domains.go`: `ValidateDAVURL(raw string) (string, error)` ekle; `domainSelectCols`, `scanDomain`, `normalizeDomainInput`, `CreateDomain`, `UpdateDomain` içine `dest_dav_url` ekle.
4. `internal/store/tasks.go`: `taskSelectCols`, `scanTask`, `insertTaskTx` (kapsam doğrulaması: en az biri true; `srcMode != model.TLSModeEWS && (t.SyncCalendar || t.SyncContacts)` ise `ErrInvalidInput`; `DestDAVURL` boşsa `dom.DestDAVURL` miras alınır ve `ValidateDAVURL` ile doğrulanır), `CompleteTaskWithCounts` ve `RetryTask` (yeni sayaçları sıfırlar, kapsam ve `dest_dav_url` alanlarını korur) güncelle.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race -v ./internal/store/...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/model/models.go internal/store/sqlite.go internal/store/domains.go internal/store/tasks.go internal/store/store_test.go
git commit -m "feat(store): add calendar and contacts sync scope schema"
```

---

### Task 2: EWS Takvim Okuyucu, ICS Normalizasyonu ve `ModifiedOccurrences` Birleştirme

**Files:**
- Create: `internal/ews/calendar.go`
- Test: `internal/ews/calendar_test.go`

**Interfaces:**
- Consumes: `ews.Client`, `doSOAP`, `soapEnvelope`, `xmlEscape`, `FindItemPageSize`, `FindFolderPageSize`, `DefaultMIMEBatchSize`, `parseSOAPErr`.
- Produces:
  - `type CalendarFolder struct { ID, ParentID, DisplayName, Path string; TotalCount int; IsDefault bool }`
  - `type CalendarItemSummary struct { ID, UID, Subject, CalendarItemType string; Size int64; ModifiedOccurrenceIDs []string }`
  - `type CalendarEvent struct { ID, UID, Subject string; RawICS []byte; Err error }`
  - `func (c *Client) ListCalendarFolders(ctx context.Context) ([]CalendarFolder, error)`
  - `func (c *Client) ListCalendarItems(ctx context.Context, folderID string) ([]CalendarItemSummary, error)`
  - `func (c *Client) FetchCalendarICSBatch(ctx context.Context, items []CalendarItemSummary) ([]CalendarEvent, error)`
  - `func NormalizeICSForCalDAV(raw []byte, fallbackUID string) ([]byte, string, error)`
  - `func MergeModifiedOccurrencesICS(masterICS []byte, exceptions [][]byte) ([]byte, error)`

- [ ] **Step 1: Write the failing tests in `internal/ews/calendar_test.go`**

```go
func TestNormalizeICSForCalDAV(t *testing.T) {
	// 1) Strips top-level METHOD:REQUEST and normalizes CRLF.
	// 2) Unfolds RFC 5545 folded ATTENDEE and ORGANIZER lines, adds SCHEDULE-AGENT=CLIENT without duplicating if already present (replaces SCHEDULE-AGENT=SERVER with CLIENT).
	// 3) Preserves existing UID and returns it; injects fallback UID when missing.
}

func TestMergeModifiedOccurrencesICS(t *testing.T) {
	// Master VCALENDAR (with VTIMEZONE TZID=Turkey Standard Time + RecurringMaster VEVENT)
	// + 2 exception VCALENDARs (each with same TZID + VEVENT having RECURRENCE-ID):
	// Result contains 1 deduplicated VTIMEZONE and 3 VEVENT blocks inside one VCALENDAR.
}

func TestListCalendarFoldersExcludesDeletedAndBirthdays(t *testing.T) {
	// Mock EWS server returns: primary calendar, sub-calendar "Ekip", deleted sub-calendar under deleteditems, and IPF.Appointment.Birthday "Birthdays".
	// Expects only primary "Calendar" (IsDefault=true) and "Ekip" (IsDefault=false).
}

func TestFetchCalendarICSBatchWithModifiedOccurrencesAndFallback(t *testing.T) {
	// Mock EWS server:
	// 1) RecurringMaster with 1 ModifiedOccurrence -> verifies second GetItem fetches exception and merged ICS contains both RRULE and RECURRENCE-ID with SCHEDULE-AGENT=CLIENT.
	// 2) Non-MIME item (empty MimeContent, structured Subject/Start/End/Location) -> verifies fallback VCALENDAR/VEVENT is generated with valid UID.
	// 3) Partial exception GetItem error -> returns CalendarEvent.Err non-nil instead of silently dropping the exception.
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test -v ./internal/ews -run 'TestNormalizeICS|TestMergeModified|TestListCalendarFolders|TestFetchCalendarICS'`
Expected: FAIL (undefined symbols)

- [ ] **Step 3: Implement `internal/ews/calendar.go`**

- `ListCalendarFolders`: `GetFolder` ile `calendar`, `deleteditems`, `msgfolderroot` kimliklerini çöz; `FindFolder Traversal="Deep"` altında `IPF.Appointment` / `IPF.Appointment.*` klasörlerini topla; `parentID` zinciri `deleteditems`'a çıkanları ve `IPF.Appointment.Birthday` / `birthdays` / `united states holidays` sistem takvimlerini ele; ana takvimi `IsDefault=true, Path="Calendar"` olarak başa koy.
- `ListCalendarItems`: `FindItem Traversal="Shallow"` (`IndexedPageItemView`, `500`/sayfa), `calendar:UID`, `item:Subject`, `item:Size`, `calendar:CalendarItemType`, `calendar:ModifiedOccurrences` ek alanlarını oku.
- `FetchCalendarICSBatch`: `GetItem` (`IncludeMimeContent=true` + yedek yapısal `CalendarItem` alanları) çağır; `ModifiedOccurrenceIDs` (hem `ListCalendarItems`'tan hem `GetItem` yanıtından toplanır) varsa ikinci toplu `GetItem(IncludeMimeContent=true)` geçişiyle istisnaları çek; herhangi bir istisna çekilemezse `event.Err` doldur (sessizce yutma). `MergeModifiedOccurrencesICS` ile birleştir, `NormalizeICSForCalDAV` ile temizle (önce RFC 5545 unfold, `METHOD:` sil, `ORGANIZER`/`ATTENDEE` parametrelerine `SCHEDULE-AGENT=CLIENT` ekle/güncelle, `UID` garantile, `\r\n` ile birleştir). `MimeContent` boşsa yapısal `CalendarItem` alanlarından RFC 5545 `VCALENDAR/VEVENT` üret (`buildFallbackICS`).

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race -v ./internal/ews/...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/ews/calendar.go internal/ews/calendar_test.go
git commit -m "feat(ews): add calendar reader, ICS sanitizer, and occurrence merge"
```

---

### Task 3: EWS Kişi Okuyucu ve vCard 3.0 Dönüştürücü

**Files:**
- Create: `internal/ews/contacts.go`
- Test: `internal/ews/contacts_test.go`

**Interfaces:**
- Consumes: `ews.Client`, `doSOAP`, `soapEnvelope`, `xmlEscape`, `FindItemPageSize`, `FindFolderPageSize`.
- Produces:
  - `type ContactFolder struct { ID, ParentID, DisplayName, Path string; TotalCount int; IsDefault, IsSuggested bool }`
  - `type ContactItemSummary struct { ID, ItemClass, DisplayName string }`
  - `type ContactCard struct { ID, UID, DisplayName string; RawVCard []byte; Skipped bool; SkipReason string; Err error }`
  - `func (c *Client) ListContactFolders(ctx context.Context) ([]ContactFolder, error)`
  - `func (c *Client) ListContactItems(ctx context.Context, folderID string) ([]ContactItemSummary, error)`
  - `func (c *Client) FetchContactsBatch(ctx context.Context, items []ContactItemSummary) ([]ContactCard, error)`
  - `func ContactToVCard3(in RawContact) ([]byte, string)`

- [ ] **Step 1: Write the failing tests in `internal/ews/contacts_test.go`**

```go
func TestListContactFoldersFilteringAndSuggested(t *testing.T) {
	// Mock EWS server returns: primary contacts, "Tedarikçiler", "Suggested Contacts",
	// excluded folders ("Recipient Cache" / IPF.Contact.RecipientCache, "GAL Contacts", "Organizational Contacts", "ExternalContacts", folder under deleteditems).
	// Expects: Contacts (IsDefault=true), Tedarikçiler, Suggested Contacts (IsSuggested=true); all others excluded.
}

func TestContactToVCard3FullAndEdgeCases(t *testing.T) {
	// 1) Full Turkish contact: DisplayName, GivenName/Surname, Company/Department, Title, 2 emails (one with "SMTP:" prefix, one X.500 DN "/O=EXCHANGELABS/..." that must be dropped), Mobile+Business phones, Business ADR, Birthday, URL, HTML Note stripped to plain text, Categories, JPEG photo <= 512 KiB.
	//    Asserts: valid BEGIN:VCARD / VERSION:3.0 / END:VCARD, deterministic UID, CRLF line endings, 75-octet folding, escaped commas/semicolons, X.500 DN excluded, valid SMTP email preserved, PHOTO;ENCODING=b;TYPE=JPEG present.
	// 2) Contact with empty DisplayName falls back to GivenName+Surname, then email, then company, then "Unnamed Contact".
}

func TestFetchContactsBatchSkipsDistListAndHandlesPhotoOverflow(t *testing.T) {
	// Mock EWS server returns 1 IPM.Contact and 1 IPM.DistList:
	// DistList yields ContactCard{Skipped: true, SkipReason: "distribution list"}, Err: nil.
	// Oversized photo (> 512 KiB) is omitted without failing the contact.
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test -v ./internal/ews -run 'TestListContactFolders|TestContactToVCard3|TestFetchContactsBatch'`
Expected: FAIL (undefined symbols)

- [ ] **Step 3: Implement `internal/ews/contacts.go`**

- `ListContactFolders`: `contacts`, `deleteditems`, `msgfolderroot` kimliklerini çöz; `IPF.Contact` / `IPF.Contact.*` klasörlerini topla; `deleteditems` alt ağacını ve `IPF.Contact.RecipientCache`, `recipient cache`, `gal contacts`, `organizational contacts`, `externalcontacts`, `peoplecentricconversation buddies`, `quick contacts`, `companies` klasörlerini ele; `suggested contacts` için `IsSuggested=true` işaretle.
- `ListContactItems`: `FindItem Traversal="Shallow"` (`500`/sayfa), `item:ItemClass`, `item:DisplayName`.
- `FetchContactsBatch`: `IPM.DistList` olanları `GetItem` çağırmadan `Skipped: true, SkipReason: "distribution list"` dön; `IPM.Contact` olanları `25`'li batch'lerle `GetItem(BaseShape=AllProperties)` çek; fotoğraf varsa (`HasPicture=true`) ve boyut `<= 512 KiB` ise ekle (fotoğraf okuma hatası kişiyi düşürmez). `ContactToVCard3` ile RFC 2426 vCard 3.0 üret (`\r\n`, 75 oktet folding, `UID:ews-contact-<sha256(ItemID)[:24]>`).

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race -v ./internal/ews/...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/ews/contacts.go internal/ews/contacts_test.go
git commit -m "feat(ews): add contacts reader and RFC 2426 vCard 3.0 converter"
```

---

### Task 4: Saf Go CalDAV ve CardDAV İstemcisi (`internal/dav`)

**Files:**
- Create: `internal/dav/client.go`
- Create: `internal/dav/caldav.go`
- Create: `internal/dav/carddav.go`
- Test: `internal/dav/client_test.go`

**Interfaces:**
- Consumes: Go stdlib (`net/http`, `encoding/xml`, `crypto/tls`, `crypto/x509`, `crypto/sha256`, `net/url`).
- Produces:
  - Sentinel errors: `ErrInvalidInput`, `ErrConnectionFailed`, `ErrTLSFailed`, `ErrAuthFailed`, `ErrNotFound`, `ErrConflict`
  - `type Config struct { BaseURL, DestServer, Username, Password string; SkipTLSVerify bool; Timeout time.Duration; RootCAs *x509.CertPool }`
  - `type Collection struct { Href, DisplayName string; IsCalendar, IsAddressBook bool }`
  - `type DiscoveryResult struct { PrincipalURL, CalendarHomeURL, AddressBookHomeURL string; IsZimbra bool }`
  - `func BuildBaseURL(explicitURL, destServer string) (string, error)`
  - `func NewClient(cfg Config) (*Client, error)`
  - `func (c *Client) CheckReachability(ctx context.Context) (time.Duration, error)`
  - `func (c *Client) Discover(ctx context.Context) (*DiscoveryResult, error)`
  - `func (c *Client) ListCalendars(ctx context.Context, homeURL string) ([]Collection, error)`
  - `func (c *Client) EnsureCalendar(ctx context.Context, homeURL, displayName string, isDefault bool) (Collection, error)`
  - `func (c *Client) ListCalendarUIDs(ctx context.Context, colHref string) (map[string]struct{}, error)`
  - `func (c *Client) PutCalendarEvent(ctx context.Context, colHref, uid string, ics []byte) (created bool, err error)`
  - `func (c *Client) PutCalendarEventZimbraREST(ctx context.Context, calendarPath string, ics []byte) error`
  - `func (c *Client) ListAddressBooks(ctx context.Context, homeURL string) ([]Collection, error)`
  - `func (c *Client) EnsureAddressBook(ctx context.Context, homeURL, displayName string, isDefault, isSuggested bool) (Collection, error)`
  - `func (c *Client) ListContactUIDs(ctx context.Context, colHref string) (map[string]struct{}, error)`
  - `func (c *Client) PutContact(ctx context.Context, colHref, uid string, vcard []byte) (created bool, err error)`

- [ ] **Step 1: Write the failing tests in `internal/dav/client_test.go`**

```go
func TestBuildBaseURLValidation(t *testing.T) {
	// 1) Empty explicitURL + "mail.eyupsultan.bel.tr:993" -> "https://mail.eyupsultan.bel.tr/dav/"
	// 2) Explicit "https://dav.example.com:8443/cal" -> "https://dav.example.com:8443/cal/"
	// 3) Plaintext "http://mail.example.com/dav/" -> ErrInvalidInput
	// 4) Embedded creds "https://u:p@mail.example.com/dav/" -> ErrInvalidInput
}

func TestDiscoverPrincipalAndWellKnownFallback(t *testing.T) {
	// 1) Zimbra-style /dav/ PROPFIND -> current-user-principal -> calendar-home-set + addressbook-home-set.
	// 2) /dav/ returns 404 -> .well-known/caldav returns 301 to same-host HTTPS -> succeeds; cross-host redirect is rejected.
	// 3) 401 -> ErrAuthFailed.
}

func TestEnsureCalendarUTF8CollisionAndIdempotentRetry(t *testing.T) {
	// 1) UTF-8 name "Özel Takvim" creates MKCALENDAR with percent-encoded path /dav/u/%C3%96zel%20Takvim/ (not ASCII slug).
	// 2) "Projeler" receives 405 on first MKCALENDAR -> retries "Projeler (Calendar)" and succeeds.
	// 3) Second EnsureCalendar("Projeler") lists existing "Projeler (Calendar)" and returns it without calling MKCALENDAR again.
}

func TestEnsureAddressBookSuggestedMapsToEmailedContacts(t *testing.T) {
	// When Emailed Contacts exists, EnsureAddressBook("Suggested Contacts", false, true) returns Emailed Contacts.
	// When missing, creates MKCOL with <C:addressbook/>.
}

func TestListUIDsAndPutIdempotency(t *testing.T) {
	// 1) REPORT extracts UIDs from calendar-data / address-data; falls back to PROPFIND href hashes if REPORT returns 501.
	// 2) PutCalendarEvent / PutContact sends If-None-Match: * and deterministic <sha256(uid)[:32]>.ics/.vcf; 201 -> created=true, 412 -> created=false, err=nil.
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test -v ./internal/dav/...`
Expected: FAIL (package/symbols do not exist)

- [ ] **Step 3: Implement `internal/dav/{client.go,caldav.go,carddav.go}`**

- `client.go`: `BuildBaseURL`, `NewClient` (`MinVersion: tls.VersionTLS12`, `CheckRedirect: ErrUseLastResponse`, `BasicAuth`), `CheckReachability` (`OPTIONS`/`PROPFIND` reachability), `Discover` (PROPFIND `current-user-principal`, aynı host HTTPS `.well-known/caldav` ve `.well-known/carddav` fallback, Zimbra tespiti `WWW-Authenticate` / `/dav/` yolu + principal boşsa `/dav/<url.PathEscape(user)>/` fallback), XML multistatus ayrıştırıcı.
- `caldav.go`: `ListCalendars`, `EnsureCalendar` (percent-encoded UTF-8 segment, `405`/`409` → `<name> (Calendar)` ve yeniden çalıştırmada aynı eşleme), `ListCalendarUIDs` (`REPORT calendar-query` + `PROPFIND` fallback), `PutCalendarEvent` (`If-None-Match: *`, `412`→skip), `PutCalendarEventZimbraREST` (`POST /home/<user>/<calendar>?fmt=ics&resolve=skip`, Zimbra 10'un RFC 6638'i yok sayması ihtimaline karşı fallback).
- `carddav.go`: `ListAddressBooks`, `EnsureAddressBook` (`isDefault`→`Contacts`, `isSuggested`→`Emailed Contacts` varsa o yoksa `MKCOL`, `405`/`409`→`<name> (Contacts)`), `ListContactUIDs` (`REPORT addressbook-query` + `PROPFIND` fallback), `PutContact` (`If-None-Match: *`, `412`→skip).

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race -v ./internal/dav/...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/dav/client.go internal/dav/caldav.go internal/dav/carddav.go internal/dav/client_test.go
git commit -m "feat(dav): add pure Go CalDAV and CardDAV client"
```

---

### Task 5: Çok Aşamalı EWS Senkronizasyon Motoru, Adım ve Hata İzolasyonu

**Files:**
- Modify: `internal/syncer/progress.go`
- Modify: `internal/syncer/runner.go`
- Modify: `internal/syncer/manager.go`
- Modify: `internal/syncer/ews_runner.go`
- Create: `internal/syncer/ews_dav_runner.go`
- Modify: `internal/syncer/ews_runner_test.go`
- Create: `internal/syncer/ews_dav_runner_test.go`

**Interfaces:**
- Consumes: `ews` (mail + calendar + contacts), `dav.Client`, `store.Store.CompleteTaskWithCounts`, `model.Task`.
- Produces:
  - `syncer.SyncResult`: `CalendarEventsCopied int`, `ContactsCopied int` alanları eklenir.
  - `syncer.NewInitialStepsForScope(lang string, syncMail, syncCalendar, syncContacts bool) []model.TaskStep`
  - `advanceStepsToPhase` & `FinalizeSteps` mevcut `"failed"` adımı korur (üzerine `"completed"` yazmaz).
  - `ImapsyncRunner.Run`: `task.SourceTLSMode == model.TLSModeEWS` iken `runEWSMigration` çağırır (seçili `SyncMail`, `SyncCalendar`, `SyncContacts` aşamalarını tek birleşik ilerlemeyle yürütür).

- [ ] **Step 1: Write the failing tests in `internal/syncer/ews_dav_runner_test.go`**

```go
func TestNewInitialStepsForScopeAndFailurePreservation(t *testing.T) {
	// 1) Scope (false, true, true) generates steps: queued, connecting, scanning, sync_calendar, sync_contacts, verifying, result (no sync_mail).
	// 2) Marking sync_mail as "failed" then advancing to sync_calendar keeps sync_mail status="failed" (does not overwrite to "completed").
	// 3) FinalizeSteps with TaskStatusError preserves completed sync_calendar and failed sync_mail.
}

func TestRunEWSMigrationCalendarAndContactsOnly(t *testing.T) {
	// Mock EWS TLS server (1 calendar with 2 events + 1 address book with 2 contacts + 1 distlist)
	// + Mock CalDAV/CardDAV TLS server (no IMAP server dialed!).
	// Task{SyncMail: false, SyncCalendar: true, SyncContacts: true}:
	// Asserts: Status=Done, CalendarEventsCopied=2, ContactsCopied=2, MessagesCopied=0,
	// SSE progress reaches 100%, second run skips all 4 items (0 PUTs, Status=Done).
}

func TestRunEWSMigrationStageErrorIsolation(t *testing.T) {
	// Mock calendar PUT returns 500 for 1 event while contacts succeed:
	// Asserts: sync_calendar step is "failed", sync_contacts still runs and is "completed",
	// final task Status=TaskStatusError with error_detail listing stage failure counts.
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test -v ./internal/syncer -run 'TestNewInitialStepsForScope|TestRunEWSMigration'`
Expected: FAIL (undefined symbols)

- [ ] **Step 3: Implement multi-stage EWS orchestration and step isolation**

1. `internal/syncer/progress.go`: `NewInitialStepsForScope` ekle; `advanceStepsToPhase` içinde `out[i].Status == "failed"` olan önceki adımlara dokunma; `FinalizeSteps` içinde `TaskStatusError` durumunda önceden `"completed"` olmuş aşamaları koru.
2. `internal/syncer/runner.go`: `SyncResult` içine `CalendarEventsCopied`, `ContactsCopied` ekle; `ValidateTaskInputs` içine `task.HasAnySyncScope()` ve `DestDAVURL` denetim karakteri kontrolü ekle.
3. `internal/syncer/manager.go`: Görev tamamlanırken `m.store.CompleteTaskWithCounts` çağır; SSE `task_updated` / DB kaydında yeni sayaçları aktar.
4. `internal/syncer/ews_runner.go` + `internal/syncer/ews_dav_runner.go`:
   - `runEWSMigration` ortak EWS doğrulamasını yapar; yalnız `task.SyncMail` seçiliyse IMAP bağlantısı açar; `task.SyncCalendar || task.SyncContacts` seçiliyse `dav.Client` açıp `Discover` yapar.
   - Tarama aşamasında seçili tüm veri türlerinin klasör ve toplam öğe sayılarını toplayıp tek `overallTotal` üzerinden yüzde/hız/ETA yayınlar.
   - `sync_mail`, `sync_calendar` (4 paralel worker, `davMaxItemErrors = 50`), `sync_contacts` (4 paralel worker, `davMaxItemErrors = 50`) sırayla çalışır. Tek aşama hatası (auth hariç) o adımı `"failed"` yapıp sonraki aşamaya devam eder; görev sonunda `totalStageErrs > 0` ise `TaskStatusError` döner (`auth > quota > tls > network > system > unknown` kategori önceliğiyle).

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race -v ./internal/syncer/...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/syncer/progress.go internal/syncer/runner.go internal/syncer/manager.go internal/syncer/ews_runner.go internal/syncer/ews_dav_runner.go internal/syncer/ews_runner_test.go internal/syncer/ews_dav_runner_test.go
git commit -m "feat(syncer): orchestrate EWS mail, calendar, and contacts stages"
```

---

### Task 6: Web API, Doğrulama, i18n ve Arayüz (`domains` + `index`)

**Files:**
- Modify: `internal/i18n/i18n.go`
- Modify: `internal/web/handlers_domains.go`
- Modify: `internal/web/handlers_tasks.go`
- Modify: `internal/web/handlers_bulk.go`
- Modify: `templates/domains.html`
- Modify: `templates/index.html`
- Modify: `static/js/domains.js`
- Modify: `static/js/workspace.js`
- Modify: `static/css/app.css`
- Test: `internal/web/web_test.go`

**Interfaces:**
- Consumes: `model.Domain.DestDAVURL`, `model.Task.{SyncMail, SyncCalendar, SyncContacts, DestDAVURL, CalendarEventsCopied, ContactsCopied}`, `dav.Client`, `ews.Client`.
- Produces:
  - `POST /api/tasks` ve `POST /api/bulk/start`: `sync_mail` (`*bool`, gönderilmezse `true`), `sync_calendar` (`bool`), `sync_contacts` (`bool`), `dest_dav_url` (`string`) kabul eder.
  - `POST /api/domains` / `PUT /api/domains/:id`: `dest_dav_url` kabul eder; `POST /api/domains/test`: EWS kaynak seçiliyken hedef DAV erişilebilirliğini (`dav`) döner.
  - `POST /api/validate-step`: EWS kaynakta takvim/kişi sayıları (`calendar_count`, `contacts_count`), hedefte `sync_calendar || sync_contacts` seçiliyse DAV giriş doğrulaması (`dav_valid`, `dav_error`).

- [ ] **Step 1: Write the failing tests in `internal/web/web_test.go`**

```go
func TestCreateTaskSyncScopeValidation(t *testing.T) {
	// 1) Legacy request omitting sync_mail on IMAP domain -> defaults to SyncMail=true, 201 Created.
	// 2) Request on IMAP domain with sync_calendar=true -> 400 Bad Request.
	// 3) Request on EWS domain with sync_mail=false, sync_calendar=false, sync_contacts=false -> 400 Bad Request.
	// 4) Request on EWS domain with sync_mail=false, sync_calendar=true, sync_contacts=true -> 201 Created with flags persisted.
}

func TestBulkStartPassesSyncScopeToAllTasks(t *testing.T) {
	// POST /api/bulk/start on EWS domain with sync_mail=false, sync_calendar=true, sync_contacts=true creates all child tasks with matching scope.
}

func TestDomainDestDAVURLAPI(t *testing.T) {
	// POST /api/domains with dest_dav_url="https://mail.example.com/dav/" succeeds; "http://..." returns 400.
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test -v ./internal/web -run 'TestCreateTaskSyncScope|TestBulkStartPassesSyncScope|TestDomainDestDAVURL'`
Expected: FAIL

- [ ] **Step 3: Implement backend handlers, i18n keys, templates, and JS**

1. `internal/i18n/i18n.go`: `tr` ve `en` çevirilerini ekle: `sync_scope_title`, `scope_mail`, `scope_calendar`, `scope_contacts`, `scope_ews_only_error`, `scope_required_error`, `dest_dav_url`, `dest_dav_url_placeholder`, `step.sync_mail`, `step.sync_calendar`, `step.sync_contacts`, `events_unit`, `contacts_unit`.
2. `internal/web/handlers_domains.go`: `validateDomainPayload` içinde `store.ValidateDAVURL(d.DestDAVURL)`; `handleTestDomain` içinde EWS kaynak seçiliyken hedef DAV erişilebilirliğini kontrol edip JSON yanıtına `dav` alanını ekle.
3. `internal/web/handlers_tasks.go` & `internal/web/handlers_bulk.go`: `sync_mail` (`*bool`, nil→`true`), `sync_calendar`, `sync_contacts`, `dest_dav_url` alanlarını oku, doğrula ve `model.Task`'a aktar; `handleValidateStep` içinde EWS kaynakta takvim/kişi sayısını ve hedefte DAV kimlik doğrulamasını çalıştır.
4. `templates/domains.html` & `static/js/domains.js`: Hedef sunucu formuna opsiyonel `CalDAV / CardDAV URL` alanı ve test sonucunda DAV satırını ekle.
5. `templates/index.html`, `static/js/workspace.js`, `static/css/app.css`:
   - Tekli ve toplu CSV formlarına EWS kaynak aktifken görünen "Taşınacak Veriler" kutucuk grubunu (`[x] E-posta`, `[x] Takvim`, `[x] Kişiler`, üçü de EWS'de varsayılan işaretli) ekle; IMAP seçildiğinde gizle.
   - Görev satırında kapsam rozetlerini (`E-posta`, `Takvim`, `Kişiler`) ve tamamlandığında özet sayaçları (`ileti · etkinlik · kişi`) göster.

- [ ] **Step 4: Run full test suite**

Run: `go vet ./... && go test -count=1 -race ./...`
Expected: ALL PASS

- [ ] **Step 5: Commit**

```bash
git add internal/i18n/i18n.go internal/web/handlers_domains.go internal/web/handlers_tasks.go internal/web/handlers_bulk.go internal/web/web_test.go templates/domains.html templates/index.html static/js/domains.js static/js/workspace.js static/css/app.css
git commit -m "feat(web): add calendar and contacts sync scope UI and API"
```

---

### Task 7: Güvenlik Denetimi, Zimbra 10 Canlı Davet Bastırma Doğrulaması ve Gerçek Hesap Testi

**Files:**
- Modify (yalnız Zimbra 10 `SCHEDULE-AGENT=CLIENT`'ı yok sayarsa): `internal/syncer/ews_dav_runner.go`

**Interfaces:**
- Consumes: Tamamlanmış `monomail-sync` binary ve `zimbra.eyupsultan.vpn.biz.tr` hedef Zimbra 10.1.20 sunucusu.
- Produces: Doğrulanmış statik musl binary, canlı Zimbra 10 davet bastırma kanıtı (0 giden davet e-postası), `savas.erol@eyupsultan.bel.tr` üzerinde doğrulanmış takvim+kişi aktarımı ve ikinci çalıştırmada `0` çift kayıt kanıtı.

- [ ] **Step 1: Run full local verification**

Run: `go vet ./... && go test -count=1 -race ./... && govulncheck ./...`
Expected: 0 warnings, ALL PASS, 0 vulnerabilities.

- [ ] **Step 2: Build static Linux amd64 musl binary**

Run: `docker run --rm -v "$PWD:/src" -w /src golang:1.24-alpine sh -c 'apk add --no-cache gcc musl-dev && CGO_ENABLED=1 go build -ldflags "-s -w -linkmode external -extldflags -static" -o /tmp/monomail-sync-linux-amd64 .'` (veya geçici derleme çıktısı temizlenecek yola yazılır).
Expected: Statically linked ELF x86-64 binary, 0 errors.

- [ ] **Step 3: Live Zimbra 10 RFC 6638 invite suppression test (isolated, zero external mail)**

- `zimbra.eyupsultan.vpn.biz.tr` üzerinde tek bir sentetik `VEVENT` (yalnız iç test adresi veya geçersiz yerel olmayan `.invalid` katılımcı ile `SCHEDULE-AGENT=CLIENT` taşıyan) ile CalDAV `PUT` testi yap; `/var/log/zimbra.log` (Postfix) ve `/opt/zimbra/log/mailbox.log` içinde davet e-postası gönderilip gönderilmediğini kontrol et, ardından test etkinliğini `DELETE` ile temizle.
- Zimbra 10 davet e-postası tetiklediyse `ews_dav_runner.go` içinde `disc.IsZimbra` için `PutCalendarEventZimbraREST` fallback'ini varsayılan yap, testi yeniden doğrula ve commit et.

- [ ] **Step 4: Deploy to `zimbra.eyupsultan.vpn.biz.tr` and run live `Takvim + Kişiler` test on `savas.erol@eyupsultan.bel.tr`**

- `/usr/local/bin/monomail-sync` binary'sini güncelle, `systemctl restart monomail-sync`.
- `savas.erol@eyupsultan.bel.tr` için yalnız `Takvim + Kişiler` (`sync_mail=false`) görevi çalıştır; log ve Zimbra CalDAV/CardDAV üzerinden aktarılan etkinlik/kişi sayılarını doğrula.
- Aynı görevi `Retry` ile ikinci kez çalıştırıp tüm öğelerin `skipped` olduğunu (`0` çift kayıt) doğrula.
- Geçici dosyaları temizle ve `ops-journal` kaydını yaz.
