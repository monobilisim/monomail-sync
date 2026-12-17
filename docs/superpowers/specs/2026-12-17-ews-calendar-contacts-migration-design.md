# Exchange (EWS) → Zimbra / CalDAV-CardDAV Takvim ve Kişi Taşıma Tasarımı

## Amaç ve Gerekçe

`monomail-sync` v2.1.0 ile Exchange (EWS) kaynaklı e-postalar yerel paralel Go motoru üzerinden IMAP hedefine hızla taşınabiliyor. Ancak kurumsal geçişlerde (ör. `eyupsultan.bel.tr` Exchange 2019 → Zimbra 10 geçişi) kullanıcıların takvim etkinlikleri ve kişi listeleri de taşınmadığında geçiş eksik kalıyor ve IT yöneticisi her kullanıcı için harici araç veya elle dışa/içe aktarım yapmak zorunda kalıyor.

Amaç, IT yöneticisinin mevcut tekli ve toplu CSV taşıma ekranından çıkmadan aynı görev içinde E-posta, Takvim ve Kişiler verilerini seçip tek seferde (veya sonradan yalnız Takvim ve Kişiler olarak) Zimbra veya herhangi bir standart CalDAV/CardDAV hedefine taşıyabilmesidir.

## Hedefler

1. Exchange (EWS) kaynağından tüm takvim klasörlerini (ana takvim + alt takvimler) ve kişi klasörlerini (ana adres defteri + alt adres defterleri) yerel Go koduyla okumak.
2. Hedef sunucuya standart CalDAV ve CardDAV protokolleriyle (öncelikle Zimbra `/dav/`, ayrıca RFC 6764 `.well-known` keşfiyle diğer standart sunucular) harici bağımlılık eklemeden yazmak.
3. Tekli ve toplu CSV görev oluşturma ekranında `E-posta`, `Takvim` ve `Kişiler` kapsamını ayrı ayrı seçilebilir kılmak (örneğin e-postası zaten taşınmış bir hesap için yalnız `Takvim + Kişiler` çalıştırabilmek).
4. Yinelenen çalıştırmalarda ve yeniden denemelerde (`Retry`) `UID` bazlı tekilleştirme ile çift etkinlik/kişi oluşmasını önlemek.
5. Mevcut SSE canlı ilerleme, adım listesi (`steps_json`), günlük dosyası (`LOG_imapsync`) ve hata sınıflandırma akışını takvim ve kişi taşımalarını da kapsayacak biçimde genişletmek.
6. Zimbra hedeflerinde ekstra domain ayarı gerektirmeden (`dest_dav_url` boşken `https://<dest_server>/dav/` otomatik çözümüyle) çalışmak.

## Kapsam Dışı (Non-Goals)

- IMAP, CalDAV veya CardDAV kaynaklarından okuma (yalnız Exchange EWS kaynak desteklenir).
- Exchange Görevler (`IPF.Task`) ve Notlar (`IPF.StickyNote`) taşıması.
- İki yönlü eşitleme veya hedefte silme (yalnız ekleme/atlama yönlü taşıma).
- Paylaşımlı takvim yetki/ACL aktarımı ve toplantı daveti yeniden gönderimi (hedefe yazılan etkinlikler katılımcılara e-posta tetiklememeli).

## Anti-Hedefler (Başarısızlık Kriterleri)

- Takvim etkinliği yazılırken Zimbra'nın katılımcılara otomatik toplantı daveti e-postası göndermesi (`METHOD:REQUEST` temizlenmediği için oluşan klasik hata).
- E-posta taşımasında olduğu gibi tek bir hatalı öğe nedeniyle tüm görevin sessizce `Done` bitmesi (eksik aktarılan öğe varsa görev `Error` dönmeli ve hangi öğenin neden başarısız olduğu günlükte görünmeli).
- Yeni harici Go kütüphanesi veya `davmail` gibi harici çalışma zamanı servisi eklemek (statik CGO binary tek dosya kalmalı).
- Mevcut IMAP→IMAP görevlerinin ve mevcut SQLite veritabanlarının bozulması.

## Kısıtlar

- **Güvenlik:** CalDAV/CardDAV bağlantıları yalnız `https://` üzerinden yapılır (`http://` reddedilir). Basic Auth sızıntısını önlemek için otomatik HTTP yönlendirmesi kapalıdır; yalnız `.well-known` keşfi sırasında aynı host ve HTTPS şemasına izin verilir. Parolalar hiçbir loga, hata mesajına veya SSE olayına yazılmaz.
- **Sıfır yeni bağımlılık:** `internal/dav` ve `internal/ews` genişletmeleri yalnız Go standart kütüphanesiyle (`net/http`, `encoding/xml`, `crypto/sha256`, `strings`, `time`) yazılır.
- **Geriye uyumluluk:** Mevcut SQLite `Domains` ve `Tasks` tabloları `ALTER TABLE ADD COLUMN` ile güvenli varsayılan değerlerle göç edilir; eski görevler `sync_mail=1, sync_calendar=0, sync_contacts=0` olarak okunur.
- **Performans:** Takvim ve kişi yazımı koleksiyon başına paralel worker havuzuyla (varsayılan 4 worker) çalışır; EWS `GetItem` çağrıları toplu (batch) yapılır.

## Değerlendirilen Yaklaşımlar

1. **Tek görevde seçilebilir kapsam (`E-posta` / `Takvim` / `Kişiler`) + saf Go CalDAV/CardDAV istemcisi (Seçilen)**
   - Tekli ve toplu formlarda EWS kaynak seçiliyken üç kapsam kutucuğu açılır; aynı görev içinde sırasıyla çalışır. Hedef tarafı standart CalDAV/CardDAV kullanır.
   - *Ödünleşim:* Zimbra'nın yanı sıra Nextcloud, SOGo, Radicale gibi standart sunucularla da çalışır; tek görevden yönetim ve kısmi taşıma sağlar. Standart dışı Exchange dağıtım listeleri (`IPM.DistList`) en iyi çaba düzeyinde ele alınır.
2. **Zimbra REST/SOAP toplu aktarım (`/home/<user>/Calendar?fmt=ics` ve `Contacts?fmt=vcf`)**
   - EWS'ten çekilen veriler Zimbra'nın toplu import uç noktasına tek parça gönderilir.
   - *Ödünleşim:* Yalnız Zimbra'ya kilitlenir; paketteki tek bozuk kayıt tüm aktarımı kırabilir, öğe bazlı tekilleştirme ve canlı ilerleme takibi zayıflar.
3. **Takvim ve Kişiler için ayrı görev tipleri ve ayrı sekme**
   - E-posta akışı değişmez; arayüzde ikinci bir sekme açılır.
   - *Ödünleşim:* IT yöneticisi her kullanıcı veya toplu CSV için iki ayrı iş başlatıp izlemek zorunda kalır.

Kullanıcı **1. yaklaşımı** seçti.

## Ayrıntılı Tasarım

### 1. Veri Modeli ve SQLite Şeması (`internal/model`, `internal/store`)

**`Domains` tablosu ve `model.Domain`:**
- `dest_dav_url TEXT NOT NULL DEFAULT ''` (`DestDAVURL string` JSON: `dest_dav_url`)
- Boş bırakıldığında hedef CalDAV/CardDAV adresi `dest_server` üzerinden otomatik `https://<dest_host>/dav/` olarak türetilir (özel port varsa URL içine yazılır). Doluysa yalnız `https://` şeması kabul edilir.

**`Tasks` tablosu ve `model.Task`:**
- `sync_mail INTEGER NOT NULL DEFAULT 1` (`SyncMail bool`, JSON: `sync_mail`)
- `sync_calendar INTEGER NOT NULL DEFAULT 0` (`SyncCalendar bool`, JSON: `sync_calendar`)
- `sync_contacts INTEGER NOT NULL DEFAULT 0` (`SyncContacts bool`, JSON: `sync_contacts`)
- `dest_dav_url TEXT NOT NULL DEFAULT ''` (`DestDAVURL string`, JSON: `dest_dav_url`)
- `calendar_events_copied INTEGER NOT NULL DEFAULT 0` (`CalendarEventsCopied int`, JSON: `calendar_events_copied`)
- `contacts_copied INTEGER NOT NULL DEFAULT 0` (`ContactsCopied int`, JSON: `contacts_copied`)

**Doğrulama kuralları:**
- `SyncMail`, `SyncCalendar`, `SyncContacts` üçü birden `false` ise `400 Bad Request` dönülür.
- `SourceTLSMode != TLSModeEWS` iken `SyncCalendar || SyncContacts` istenirse `400 Bad Request` dönülür (açıklayıcı hata: takvim ve kişi taşıması yalnız Exchange EWS kaynağında desteklenir).
- API istemcisi `sync_mail` alanını hiç göndermediyse (eski istemciler veya mevcut testler) `SyncMail = true` varsayılır (`*bool` pointer ile ayırt edilir).
- `RetryTask`, `calendar_events_copied` ve `contacts_copied` alanlarını `0` yapar, `sync_mail`, `sync_calendar`, `sync_contacts` ve `dest_dav_url` değerlerini korur.
- `CompleteTask` sonuçta `messages_copied`, `calendar_events_copied`, `contacts_copied` ve `bytes_transferred` değerlerini birlikte saklar.

### 2. EWS Takvim ve Kişi Okuyucu (`internal/ews`)

Mevcut `internal/ews/client.go` istemcisi aynı SOAP/HTTP altyapısıyla iki yeni dosyaya ayrılır: `internal/ews/calendar.go` ve `internal/ews/contacts.go`.

#### Takvim Okuma (`internal/ews/calendar.go`)
- **Klasör keşfi (`ListCalendarFolders`):**
  1. `GetFolder` ile `DistinguishedFolderId Id="calendar"`, `deleteditems` ve `msgfolderroot` kimlikleri çözülür.
  2. `FindFolder Traversal="Deep"` ile `msgfolderroot` altındaki tüm klasörler taranır; `FolderClass` değeri `IPF.Appointment` olan veya `IPF.Appointment.` ile başlayan klasörler toplanır.
  3. **Hariç tutma kuralı (tasarım kararı):** Ebeveyn zincirinde `deleteditems` bulunan silinmiş klasörler ile Exchange otomatik sistem takvimleri (`IPF.Appointment.Birthday`, `Birthdays`, `United States holidays` gibi yalnız salt okunur/sistem doğum günü takvimleri) hariç tutulur.
  4. Ana takvim `IsDefault=true`, `Name="Calendar"` olarak başa konur; alt takvimler göreceli yollarıyla (`DisplayName` ve ebeveyn adıyla çakışma önlenerek) eklenir.
- **Öğe listeleme (`ListCalendarItems`):**
  - `FindItem Traversal="Shallow"` ve `IndexedPageItemView` (`500` öğe/sayfa) kullanılır. `CalendarView` kullanılmaz; böylece yinelenen etkinlikler tek `RecurringMaster` öğesi olarak gelir.
  - `BaseShape=IdOnly` + ek alanlar: `calendar:UID`, `item:Subject`, `item:Size`, `calendar:CalendarItemType`, `calendar:ModifiedOccurrences`.
- **iCalendar çekimi ve tekil istisna birleştirme (`FetchCalendarICSBatch`):**
  - Toplu `GetItem` (batch: `10` öğe veya `12 MiB` bütçe, mevcut `FetchMIMEBatch` deseniyle aynı): `IncludeMimeContent=true` + yedek yapısal alanlar (`Subject`, `Start`, `End`, `IsAllDayEvent`, `Location`, `Body`, `UID`, `LegacyFreeBusyStatus`, `ReminderMinutesBeforeStart`, `Sensitivity`, `Recurrence`, `ModifiedOccurrences`).
  - **Yinelenen toplantılardaki tekil değişiklikler (`ModifiedOccurrences` / `RECURRENCE-ID`):** Ana `RecurringMaster` öğesinde `ModifiedOccurrences` varsa, ilgili istisna `ItemId`'leri ikinci toplu `GetItem(IncludeMimeContent=true)` geçişiyle çekilir. Her istisnanın `VEVENT` bloğu (içinde `RECURRENCE-ID` ve ana `UID` korunarak) ana `VCALENDAR` içine eklenir; ek `VTIMEZONE` tanımları `TZID` bazında tekilleştirilerek birleştirilir.
  - `MimeContent` geçerli bir `VCALENDAR` içeriyorsa `NormalizeICSForCalDAV` ile hazırlanır:
    - Üst düzey `METHOD:...` satırı silinir.
    - **RFC 6638 davet e-postası bastırma:** `ATTENDEE` ve `ORGANIZER` satırlarına `SCHEDULE-AGENT=CLIENT` parametresi eklenir (halihazırda `SCHEDULE-AGENT=` varsa `CLIENT` olarak güncellenir). Böylece katılımcı listesi korunurken RFC 6638 uyumlu sunucuların otomatik davet e-postası göndermesi engellenir.
    - `UID` satırı yoksa `VEVENT` içine deterministik `UID:ews-cal-<sha256(ItemID)[:24]>@monomail-sync` eklenir.
    - Satır sonları RFC 5545 gereği `\r\n` olarak normalize edilir.
  - `MimeContent` boşsa veya bozuksa yapısal `CalendarItem` alanlarından minimal geçerli RFC 5545 `VCALENDAR/VEVENT` üretilir.

#### Kişi Okuma (`internal/ews/contacts.go`)
- **Klasör keşfi (`ListContactFolders`):**
  1. `GetFolder` ile `DistinguishedFolderId Id="contacts"`, `deleteditems` ve `msgfolderroot` çözülür.
  2. `FindFolder Traversal="Deep"` altında `FolderClass == "IPF.Contact"` veya `IPF.Contact.` öneki olan klasörler toplanır.
  3. **Hariç tutma ve eşleme kuralı (tasarım kararı):**
     - Ebeveyn zincirinde `deleteditems` bulunan klasörler ile Exchange otomatik sistem klasörleri (`IPF.Contact.RecipientCache`, `Recipient Cache`, `GAL Contacts`, `Organizational Contacts`, `ExternalContacts`, `PeopleCentricConversation Buddies`, `Quick Contacts`, `Companies`) hariç tutulur.
     - `Suggested Contacts` klasörü varsa (öğe sayısı `> 0`) hedef Zimbra'nın yerleşik `Emailed Contacts` adres defterine (yoksa `Suggested Contacts` alt adres defterine) eşlenir.
  4. Ana klasör `IsDefault=true`, `Name="Contacts"` olarak başa konur; diğer kullanıcı alt adres defterleri kendi adlarıyla listelenir.
- **Öğe listeleme (`ListContactItems`):**
  - `FindItem Traversal="Shallow"` (`500` öğe/sayfa), `IdOnly` + `item:ItemClass`, `item:DisplayName`.
- **Kişi çekimi ve vCard 3.0 dönüşümü (`FetchContactsBatch`):**
  - `GetItem` (`BaseShape=AllProperties`, batch `25` öğe).
  - `IPM.Contact` öğeleri saf Go `ContactToVCard3` fonksiyonuyla RFC 2426 vCard 3.0 (UTF-8, `\r\n`, 75 oktet satır katlama, özel karakter kaçışları `\, \; \n`) formatına çevrilir:
    - `UID`: deterministik `ews-contact-<sha256(ItemID)[:24]>` (aynı Exchange kişisi her çalıştırmada aynı `UID`'yi üretir).
    - `FN` (DisplayName, boşsa ad+soyad, o da boşsa ilk e-posta veya şirket adı), `N` (`Surname;GivenName;MiddleName;;`), `NICKNAME`.
    - `ORG` (`CompanyName;Department`), `TITLE`, `ROLE`.
    - `EMAIL;TYPE=INTERNET` (`EmailAddress1`, `EmailAddress2`, `EmailAddress3`: `SMTP:` öneki veya X.500 DN temizlenir; X.500 DN gelen nadir durumlarda yalnız geçerli `@` içeren adres yazılır).
    - `TEL` (`BusinessPhone`→`WORK,VOICE`, `BusinessPhone2`→`WORK,VOICE`, `HomePhone`→`HOME,VOICE`, `MobilePhone`→`CELL,VOICE`, `BusinessFax`→`WORK,FAX`, `HomeFax`→`HOME,FAX`, `OtherTelephone`→`VOICE`, `Pager`→`PAGER`).
    - `ADR` (`Business`, `Home`, `Other` fiziksel adresleri: `;;Street;City;State;PostalCode;CountryOrRegion`).
    - `BDAY` (`YYYY-MM-DD`), `URL` (`BusinessHomePage`), `CATEGORIES`, `NOTE` (`Body` düz metne sadeleştirilerek).
    - Fotoğraf (varsa ve boyut ≤ 512 KiB ise): `PHOTO;ENCODING=b;TYPE=JPEG:...` (EWS `GetItem` içinde ayrı `contacts:HasPicture` varsa yalnız resim içeren kişiler için `GetUserPhoto` veya fotoğraf eki okunur; fotoğraf okuma hatası kişinin kendisini düşürmez, `WARN` loglanıp fotoğrafsız devam edilir).
  - `IPM.DistList` (Exchange kişisel dağıtım listeleri): CardDAV standardında taşınabilirliği sunucuya göre değiştiği için ilk sürümde kişi kaydını bozmadan atlanır ve günlükte `INFO: skipped Exchange distribution list [ad] in [klasör]` olarak raporlanır (hata sayılmaz).

### 3. Saf Go CalDAV ve CardDAV İstemcisi (`internal/dav`)

Yeni paket `internal/dav` (dosyalar: `client.go`, `caldav.go`, `carddav.go`, `client_test.go`).

- **Bağlantı ve keşif (`Discover`):**
  1. Taban URL çözümü:
     - `DestDAVURL` verilmişse `BuildBaseURL` (yalnız `https://`, gömülü kimlik bilgisi yasak) ile doğrulanır.
     - Boşsa `dest_server` hostundan `https://<host>/dav/` oluşturulur.
  2. `PROPFIND Depth: 0` ile `current-user-principal` istenir (Basic Auth).
     - `401/403` → `ErrAuthFailed`.
     - `404` ve kullanıcı özel URL vermediyse `.well-known/caldav` / `.well-known/carddav` üzerinde yönlendirme başlığı (yalnız aynı host ve HTTPS) okunup tekrar denenir.
  3. Principal URL üzerinden `PROPFIND Depth: 0` ile `calendar-home-set` (`urn:ietf:params:xml:ns:caldav`) ve `addressbook-home-set` (`urn:ietf:params:xml:ns:carddav`) alınır. (Zimbra bu iki özelliği standart olarak `/dav/<kullanıcı>/` altında döndürür; principal boş dönen eski sunucularda doğrudan `/dav/<url-escaped-account>/` fallback olarak kullanılır.)
- **Koleksiyon listeleme, UTF-8 adlandırma ve çakışma çözümü (tasarım kararı):**
  - `ListCalendars`: `calendar-home-set` üzerinde `PROPFIND Depth: 1` (`resourcetype`, `displayname`), `caldav:calendar` içeren koleksiyonlar döner.
  - Koleksiyon URL segmenti ASCII slug'a çevrilmez; yalnız yol bozucu karakterler (`/` ve denetim karakterleri) temizlenip **percent-encoded UTF-8** olarak gönderilir (örn. `Özel Takvim` → `/dav/<user>/%C3%96zel%20Takvim/`). Böylece Zimbra Webmail klasör adını Türkçe karakterleriyle doğru gösterir.
  - `EnsureCalendar(displayName, isDefault)`:
    - `isDefault=true` ise mevcut varsayılan takvim koleksiyonu (`Calendar` adlı veya `href` sonu `/Calendar/` olan, yoksa ilk yazılabilir takvim) kullanılır.
    - Alt takvim adı (büyük/küçük harf duyarsız) mevcut takvim koleksiyonlarında varsa o kullanılır; ayrıca daha önce çakışma nedeniyle `<displayName> (Calendar)` adıyla açılmış bir takvim varsa yeniden çalıştırmada o eşleştirilir.
    - Yoksa `MKCALENDAR <home>/<percent-encoded-name>/` denenir. Zimbra'nın birleşik kök ad alanında aynı isimde bir e-posta klasörü bulunduğu için `405` veya `409` dönerse deterministik `<displayName> (Calendar)` adıyla tekrar denenir.
  - `ListAddressBooks` ve `EnsureAddressBook(displayName, isDefault)`:
    - Aynı mantık `carddav:addressbook` için geçerlidir: `isDefault=true` ise `Contacts`, `Suggested Contacts` için mevcutsa `Emailed Contacts` seçilir; alt adres defteri yoksa RFC 5689 `MKCOL` (`<D:mkcol><D:set><D:prop><D:resourcetype><D:collection/><C:addressbook/></D:resourcetype><D:displayname>...</D:displayname></D:prop></D:set></D:mkcol>`) kullanılır; `405`/`409` çakışmasında `<displayName> (Contacts)` adı denenir ve sonraki çalışmalarda aynı adla eşleştirilir.
- **Tekilleştirme (Idempotency):**
  - Her hedef koleksiyon için mevcut öğelerin `UID` ve `href` bilgileri tek bir `REPORT` sorgusuyla (CalDAV `calendar-query` / CardDAV `addressbook-query`, veya `REPORT` desteklenmezse `PROPFIND Depth: 1` ile mevcut `<hash>.ics`/`.vcf` adları) çekilir.
  - Gönderilecek her öğe için dosya adı `<sha256(UID)[:32]>.ics` (veya `.vcf`) olarak belirlenir.
  - Öğenin `UID`'si hedef koleksiyonda zaten mevcutsa **atlanır** (`skipped`); yoksa `PUT <collection>/<hash>.ics` (`Content-Type: text/calendar; charset=utf-8`, `If-None-Match: *`) veya `.vcf` (`Content-Type: text/vcard; charset=utf-8`, `If-None-Match: *`) ile yazılır. `412 Precondition Failed` dönerse zaten mevcut sayılır ve `skipped` olarak işlenir.
- **Zimbra davet e-postası bastırma ve doğrulama:**
  - Birincil mekanizma RFC 6638 `SCHEDULE-AGENT=CLIENT` parametresidir (katılımcı listesi tam korunur, `METHOD:` kaldırılır).
  - Geliştirme aşamasında gerçek bir kullanıcı takvimine yazmadan önce izole test etkinliğiyle Zimbra 10 `/dav/` üzerinde `SCHEDULE-AGENT=CLIENT` ile `PUT` yapıldığında Postfix kuyruğu ve `mailbox.log` üzerinden davet e-postası tetiklenmediği doğrulanır. Zimbra 10 `SCHEDULE-AGENT=CLIENT`'ı yok sayıp davet gönderiyorsa Zimbra hedefi için `POST /home/<user>/<calendar>?fmt=ics&resolve=skip` (veya Zimbra'nın davetsiz içe aktarım mekanizması) otomatik fallback olarak devreye alınır.

### 4. Orkestrasyon, İlerleme ve Adımlar (`internal/syncer`)

- `ImapsyncRunner.Run` yönlendirmesi:
  - `task.SourceTLSMode == model.TLSModeEWS` ise `runEWSMigration` çalışır (mevcut `runEWSToIMAP` bunun e-posta alt aşamasına dönüşür).
- `runEWSMigration` akışı:
  1. **Bağlantı ve kimlik doğrulama (`connecting`):**
     - Kaynak EWS kimlik doğrulaması (`ewsCli.ValidateCredentials`).
     - `task.SyncMail` seçiliyse hedef IMAP bağlantısı ve girişi.
     - `task.SyncCalendar || task.SyncContacts` seçiliyse hedef DAV istemcisi oluşturulur ve `davCli.Discover(ctx)` ile CalDAV/CardDAV erişimi doğrulanır.
  2. **Tarama (`scanning`):**
     - Seçili tüm veri türlerinin klasör ve toplam öğe sayıları baştan taranır:
       - `SyncMail`: `ListMailFolders` → `mailTotal`
       - `SyncCalendar`: `ListCalendarFolders` → `calTotal`
       - `SyncContacts`: `ListContactFolders` → `contactTotal`
     - `overallTotal = mailTotal + calTotal + contactTotal`, `overallFolders = mailFolders + calFolders + contactFolders`. Böylece ilerleme yüzdesi (`0–100%`) görev boyunca geri sıçramadan tek çizgide akar.
  3. **Aktarım (`syncing`):**
     - Sırayla seçili aşamalar çalışır:
       - **E-posta (`sync_mail`):** Mevcut 6 worker'lı paralel EWS→IMAP motoru.
       - **Takvim (`sync_calendar`):** Her takvim klasörü için `EnsureCalendar` → `ListExistingUIDs` → 4 worker paralel `FetchCalendarICSBatch` + `PutEvent`. `current_folder` değeri `[Takvim] <ad>` (İngilizce `[Calendar] <name>`).
       - **Kişiler (`sync_contacts`):** Her kişi klasörü için `EnsureAddressBook` → `ListExistingUIDs` → 4 worker paralel `FetchContactsBatch` + `PutContact`. `current_folder` değeri `[Kişiler] <ad>` (İngilizce `[Contacts] <name>`).
     - **Hata izolasyonu ve adım durumları (tasarım kararı):**
      - Ortak kimlik doğrulama hatası (`401/403` EWS veya hedef giriş) ya da iptal (`ctx.Canceled`) görevi anında durdurur.
      - Tek bir aşamaya özgü hatalarda (öğe bazlı hatalar, 50 hata eşiği aşımı, IMAP `OVERQUOTA`, `MKCALENDAR 403`) yalnız o aşama durdurulup `steps_json` içinde `"failed"` ve hata özetiyle işaretlenir; kalan bağımsız seçili aşamalar (ör. E-posta kotaya takılsa bile Takvim ve Kişiler) çalışmaya devam eder.
      - `advanceStepsToPhase` ve `FinalizeSteps` mevcut `"failed"` adımları `"completed"` olarak ezmez.
      - Görev sonunda herhangi bir aşamada hata varsa (`stageErrs > 0`) görev `TaskStatusError` döner ve `error_detail` alanında aşama bazlı hata özeti (`mail: 3, calendar: 0, contacts: 1`) yazılır; öncelik sırası `auth > quota > tls > network > system > unknown` olarak belirlenir.
  4. **Doğrulama ve sonuç (`verifying` → `completed`):**
     - Günlüğe özet yazılır: kopyalanan ve atlanan e-posta, takvim etkinliği, kişi ve toplam bayt.
     - `SyncResult` içinde `MessagesCopied`, `CalendarEventsCopied`, `ContactsCopied`, `BytesTransferred` döner ve DB'ye kaydedilir.

- **Adım listesi (`steps_json`):**
  - `NewInitialStepsForScope(lang, syncMail, syncCal, syncContacts)` yalnız seçili aşamaların adımlarını üretir (`queued`, `connecting`, `scanning`, seçiliyse `sync_mail`, seçiliyse `sync_calendar`, seçiliyse `sync_contacts`, `verifying`, `result`). Eski `NewInitialSteps(lang)` IMAP→IMAP görevleri için değişmeden kalır.

### 5. Web API ve Arayüz (`internal/web`, `templates/`, `static/js/`, `internal/i18n`)

- **Domain ayarları (`templates/domains.html`, `internal/web/handlers_domains.go`):**
  - Hedef sunucu kartına opsiyonel `CalDAV / CardDAV URL` alanı eklenir (placeholder: `Otomatik: https://<hedef-sunucu>/dav/`).
  - "Bağlantıyı Test Et" (`POST /api/domains/test`) EWS kaynak seçiliyken hedef DAV uç noktasının erişilebilirliğini (`HEAD/OPTIONS`) de kontrol edip sonuçta gösterir.
- **Tekli ve Toplu CSV Taşıma (`templates/index.html`, `static/js/workspace.js`):**
  - Aktif domain (veya override) `ews` kaynaklıysa formda belirgin bir **"Taşınacak Veriler"** çubuğu görünür:
    - `[x] E-posta`
    - `[x] Takvim`
    - `[x] Kişiler`
  - Varsayılan olarak EWS seçiliyken üçü de işaretlidir; yönetici e-postayı önceden taşıdıysa `E-posta` tikini kaldırıp yalnız `Takvim` + `Kişiler` başlatabilir.
  - Kaynak IMAP (`tls`/`starttls`/`none`) seçiliyse bu kutucuklar gizlenir (arka planda `sync_mail=true, sync_calendar=false, sync_contacts=false`).
  - Tekli doğrulamada (`POST /api/validate-step`) EWS kaynak özetinde e-posta klasörlerinin yanında takvim ve kişi sayıları, hedef doğrulamasında seçiliyse CalDAV/CardDAV giriş sonucu da gösterilir.
- **Görev Kuyruğu (`templates/index.html`, `static/js/workspace.js`):**
  - Görev satırında kapsam rozetleri (`E-posta`, `Takvim`, `Kişiler`) ve tamamlandığında taşınan özet sayaçlar (`12.400 ileti · 340 etkinlik · 185 kişi`) gösterilir.
  - `GET /api/tasks/:id` ve SSE `task_progress` olayları yeni alanları içerir; eski istemcilerle uyumludur.

## Uygulayıcıya Bırakılan Detaylar

- vCard 3.0 satır katlama, EWS HTML→düz metin dönüşümü (kişi `Body` / takvim `Body` için) ve ICS `METHOD:` temizleme yardımcı fonksiyonlarının iç implementasyon ayrıntıları.
- `internal/dav` içindeki XML namespace struct tanımları ve birim testlerinde kullanılacak `httptest.NewTLSServer` mock yanıtları.
- CSS rozet ve kutucuk stilleri (mevcut tasarım sistemindeki `.checkbox-label`, `.badge` sınıflarına uyumlu olarak).
- Canlı doğrulama: tasarım ve uygulama bittikten sonra `zimbra.eyupsultan.vpn.biz.tr` üzerinde önce izole test etkinliğiyle `SCHEDULE-AGENT=CLIENT` davet bastırması (Postfix kuyruğu + `mailbox.log` üzerinden) doğrulanacak, ardından `savas.erol@eyupsultan.bel.tr` üzerinde yalnız `Takvim + Kişiler` taşıması çalıştırılıp Zimbra CalDAV/CardDAV üzerinde gerçek veri doğrulaması yapılacaktır.
