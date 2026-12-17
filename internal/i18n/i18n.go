package i18n

import (
	"maps"
	"strings"
)

type Localizer struct {
	lang     string
	sections map[string]map[string]string
	flat     map[string]string
}

func NormalizeLang(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "tr", "tr-tr":
		return "tr"
	default:
		return "en"
	}
}

func SupportedLanguages() []string {
	return []string{"en", "tr"}
}

func New(lang string) *Localizer {
	norm := NormalizeLang(lang)
	raw := translations[norm]
	sections := make(map[string]map[string]string, len(raw))
	flat := make(map[string]string)

	for sec, kv := range raw {
		secCopy := make(map[string]string, len(kv))
		maps.Copy(secCopy, kv)
		sections[sec] = secCopy
		for k, v := range kv {
			flat[sec+"."+k] = v
		}
	}

	return &Localizer{
		lang:     norm,
		sections: sections,
		flat:     flat,
	}
}

func (l *Localizer) Lang() string {
	return l.lang
}

func (l *Localizer) T(key string) string {
	if val, ok := l.flat[key]; ok {
		return val
	}
	return key
}

func (l *Localizer) Section(section string) map[string]string {
	sec, ok := l.sections[section]
	if !ok {
		return map[string]string{}
	}
	out := make(map[string]string, len(sec))
	maps.Copy(out, sec)
	return out
}

func (l *Localizer) All() map[string]string {
	out := make(map[string]string, len(l.flat))
	maps.Copy(out, l.flat)
	return out
}

func (l *Localizer) Sections() map[string]map[string]string {
	out := make(map[string]map[string]string, len(l.sections))
	for sec, kv := range l.sections {
		c := make(map[string]string, len(kv))
		maps.Copy(c, kv)
		out[sec] = c
	}
	return out
}

func T(lang, key string) string {
	norm := NormalizeLang(lang)
	if sec, k, ok := strings.Cut(key, "."); ok {
		if m, exists := translations[norm][sec]; exists {
			if val, found := m[k]; found {
				return val
			}
		}
	}
	return key
}

func Map(lang string) map[string]string {
	return New(lang).All()
}

func Sections(lang string) map[string]map[string]string {
	return New(lang).Sections()
}

func StepLabel(lang, phase string) string {
	key := "steps." + phase
	val := T(lang, key)
	if val == key {
		return phase
	}
	return val
}

func ErrorCategoryLabel(lang, category string) string {
	if category == "" {
		category = "unknown"
	}
	key := "errors.cat_" + category
	val := T(lang, key)
	if val == key {
		return T(lang, "errors.cat_unknown")
	}
	return val
}

func ErrorHint(lang, category string) string {
	if category == "" {
		category = "unknown"
	}
	key := "errors.hint_" + category
	val := T(lang, key)
	if val == key {
		return T(lang, "errors.hint_unknown")
	}
	return val
}

var translations = map[string]map[string]map[string]string{
	"en": {
		"common": {
			"app_name":             "Monomail-Sync",
			"loading":              "Loading...",
			"save":                 "Save",
			"cancel":               "Cancel",
			"delete":               "Delete",
			"edit":                 "Edit",
			"create":               "Create",
			"close":                "Close",
			"confirm":              "Confirm",
			"refresh":              "Refresh",
			"search":               "Search",
			"reset":                "Reset",
			"clear":                "Clear",
			"yes":                  "Yes",
			"no":                   "No",
			"actions":              "Actions",
			"status":               "Status",
			"created_at":           "Created",
			"updated_at":           "Updated",
			"all":                  "All",
			"none":                 "None",
			"back":                 "Back",
			"copy":                 "Copy",
			"optional":             "Optional",
			"required":             "Required",
			"theme_dark":           "Dark",
			"theme_light":          "Light",
			"theme_toggle":         "Toggle Theme",
			"lang_en":              "EN",
			"lang_tr":              "TR",
			"lang_switch":          "Switch Language",
			"tls_mode_tls":         "SSL/TLS (993)",
			"tls_mode_starttls":    "STARTTLS (143)",
			"tls_mode_none":        "Plaintext (No TLS)",
			"tls_mode_ews":         "Exchange EWS (HTTPS 443)",
			"tls_none_warning":     "Plaintext IMAP sends passwords unencrypted. Use TLS or STARTTLS whenever possible.",
			"skip_tls_verify":      "Allow self-signed certificate",
			"skip_tls_verify_hint": "Enable only for internal mail servers with self-signed certificates.",
			"port":                 "Port",
			"server":               "Server",
			"provider":             "Provider",
			"domain_suffix":        "Account Suffix",
			"domain_suffix_hint":   "Appended automatically when the username has no @ sign (example: @old.com).",
		},
		"layout_nav": {
			"brand":               "Monomail-Sync",
			"workspace":           "Sync Workspace",
			"domains":             "Domains",
			"admin":               "System & Security",
			"logout":              "Sign Out",
			"active_domain_label": "Active Domain",
			"direction_label":     "Migration Path",
			"switch_domain":       "Switch Domain",
			"manage_domains":      "Manage Domains",
			"setup_warning":       "Placeholder server detected (imap.example.com). Configure your real mail servers before starting a migration.",
			"setup_action":        "Configure Domain",
		},
		"login": {
			"title":                 "Sign In - Monomail-Sync",
			"sign_in":               "Sign In",
			"description":           "Sign in with your administrator account to manage mail migrations.",
			"username":              "Username",
			"password":              "Password",
			"submit":                "Sign In",
			"invalid_credentials":   "Invalid username or password.",
			"rate_limited":          "Too many sign-in attempts. Wait a few minutes and try again.",
			"csrf_error":            "Security token expired. Refresh the page and try again.",
			"default_creds_warning": "Default credentials (admin/admin) are active. Change your password right after signing in.",
		},
		"index": {
			"title":                     "Sync Workspace - Monomail-Sync",
			"subtitle":                  "Validate accounts, run single or bulk migrations, and track live step-by-step progress.",
			"kpi_total":                 "Total Tasks",
			"kpi_in_progress":           "In Progress",
			"kpi_completed":             "Completed",
			"kpi_failed":                "Failed",
			"kpi_pending":               "Queued",
			"kpi_cancelled":             "Cancelled",
			"kpi_success_rate":          "Success Rate",
			"tab_single":                "Single Account Sync",
			"tab_bulk":                  "Bulk Account Migration",
			"source_details":            "Source Mailbox",
			"destination_details":       "Destination Mailbox",
			"account":                   "Account / Email",
			"account_name":              "Username or Email",
			"password":                  "Password",
			"server":                    "IMAP Server",
			"port":                      "Port",
			"tls_mode":                  "Security",
			"skip_tls":                  "Allow self-signed certificate",
			"suffix_hint":               "If you enter only a username without @, the active domain suffix is added automatically.",
			"override_servers":          "Customize server settings for this task",
			"validate":                  "1. Validate & Compare Folders",
			"sync":                      "2. Start Synchronization",
			"reset_form":                "Reset Form",
			"source_connecting":         "Connecting to source server...",
			"source_success":            "Source connection verified",
			"dest_connecting":           "Connecting to destination server...",
			"dest_success":              "Destination connection verified",
			"dest_waiting":              "Waiting for source check...",
			"dest_skipped":              "Skipped",
			"connection_failed":         "Could not reach IMAP server",
			"auth_failed":               "Wrong username or password",
			"missing_field":             "Required field is empty",
			"source_label":              "Source",
			"dest_label":                "Destination",
			"stats_loading":             "Reading mailbox folders and sizes...",
			"stats_success":             "Folder comparison ready",
			"stats_error":               "Could not read mailbox folders",
			"folder":                    "Folder",
			"source_count":              "Source Messages",
			"source_size":               "Source Size",
			"dest_count":                "Dest Messages",
			"dest_size":                 "Dest Size",
			"diff_count":                "Difference",
			"total":                     "Total",
			"comparison_title":          "Mailbox Folder Comparison",
			"no_folders":                "No selectable folders found.",
			"bulk_title":                "Bulk Account Migration",
			"bulk_description":          "Paste account pairs or upload a CSV/TXT file, preview rows for errors, optionally test IMAP logins, then start all migrations in parallel.",
			"format_hint":               "Format per line: source_user,source_pass,dest_user,dest_pass (comma, colon, or semicolon separated).",
			"fill_sample":               "Fill Sample Format",
			"upload_file":               "Upload CSV / TXT",
			"job_name":                  "Batch Name",
			"job_name_placeholder":      "e.g. Finance Team Migration",
			"preview_btn":               "1. Preview List",
			"prevalidate_btn":           "Pre-Test Connections",
			"start_bulk_btn":            "2. Start Migration for Selected Accounts",
			"preview_title":             "Import Preview",
			"preview_empty":             "Paste or upload at least one account line to preview.",
			"preview_valid_count":       "Valid",
			"preview_invalid_count":     "Needs Attention",
			"row_index":                 "#",
			"row_source":                "Source Account",
			"row_dest":                  "Destination Account",
			"row_status":                "Validation",
			"row_warnings":              "Notes",
			"row_valid":                 "Ready",
			"row_invalid":               "Invalid",
			"row_missing_fields":        "Missing required columns (need 4 fields)",
			"row_duplicate":             "Duplicate source account in list",
			"row_invalid_chars":         "Contains unsupported control characters",
			"progress_title":            "Live Bulk Migration Progress",
			"overall_progress":          "Overall Progress",
			"recent_jobs":               "Recent Bulk Batches",
			"no_jobs":                   "No bulk migration batches yet.",
			"job_status_queued":         "Queued",
			"job_status_running":        "Running",
			"job_status_completed":      "Completed",
			"job_status_partial_failed": "Completed with Errors",
			"job_status_failed":         "Failed",
			"job_status_cancelled":      "Cancelled",
			"queue_title":               "Migration Queue & Bulk Actions",
			"scope_active_domain":       "Active Domain Only",
			"scope_all_domains":         "All Domains",
			"search_placeholder":        "Search by account or server...",
			"filter_all":                "All",
			"filter_pending":            "Pending",
			"filter_in_progress":        "In Progress",
			"filter_done":               "Done",
			"filter_error":              "Error",
			"filter_cancelled":          "Cancelled",
			"select_all":                "Select all visible",
			"selected_count":            "selected",
			"bulk_retry":                "Retry Selected",
			"bulk_cancel":               "Cancel Selected",
			"bulk_validate":             "Validate Selected",
			"bulk_delete":               "Delete Selected",
			"confirm_bulk_delete":       "Delete the selected tasks? Running tasks will be skipped.",
			"confirm_delete":            "Delete this task permanently?",
			"col_domain":                "Domain",
			"col_source":                "Source",
			"col_destination":           "Destination",
			"col_status":                "Status",
			"col_progress":              "Progress",
			"col_details":               "Details",
			"col_actions":               "Actions",
			"status_pending":            "Pending",
			"status_in_progress":        "In Progress",
			"status_done":               "Done",
			"status_error":              "Error",
			"status_cancelled":          "Cancelled",
			"btn_steps":                 "Steps",
			"btn_log":                   "Log",
			"btn_retry":                 "Retry",
			"btn_cancel":                "Cancel",
			"btn_delete":                "Delete",
			"empty_queue":               "No migration tasks match the current filter.",
			"log_modal_title":           "Task Log & Steps",
			"log_empty":                 "No log output recorded yet.",
			"steps_modal_title":         "Step-by-Step Progress",
			"error_hint_label":          "Recommended Action",
			"error_detail_label":        "Technical Detail",
			"sse_connected":             "Live updates connected",
			"sse_reconnecting":          "Reconnecting live updates...",
			"sync_added":                "Migration task added to queue.",
			"task_retried":              "Task re-queued.",
			"task_cancelled":            "Task cancelled.",
			"task_deleted":              "Task deleted.",
			"bulk_action_done":          "Bulk action completed.",
			"bulk_delete_running_error": "Cannot delete a task while it is in progress. Cancel it first.",
		},
		"domains": {
			"title":                     "Domain Management - Monomail-Sync",
			"subtitle":                  "Configure source and destination mail server profiles per domain so operators never have to re-type server addresses.",
			"add_domain":                "Add Domain",
			"edit_domain":               "Edit Domain",
			"activate":                  "Set Active",
			"active_badge":              "Active Domain",
			"test_connection":           "Test Servers",
			"delete_domain":             "Delete",
			"confirm_delete":            "Delete this domain profile? Existing completed tasks keep their domain name snapshot.",
			"name":                      "Domain Name",
			"name_placeholder":          "e.g. acme.com",
			"display_name":              "Display Label",
			"display_name_placeholder":  "e.g. Acme Corp Migration",
			"source_section":            "Source Server",
			"dest_section":              "Destination Server",
			"provider_preset":           "Provider Preset",
			"imap_server":               "IMAP Host",
			"imap_port":                 "Port",
			"tls_mode":                  "TLS Mode",
			"skip_tls_verify":           "Allow self-signed certificate",
			"account_suffix":            "Default Account Suffix",
			"suffix_placeholder":        "e.g. @acme.com",
			"test_success":              "Both servers are reachable.",
			"test_failed":               "Server reachability check failed.",
			"test_source_ok":            "Source reachable",
			"test_dest_ok":              "Destination reachable",
			"saved_success":             "Domain saved.",
			"activated_success":         "Active domain switched.",
			"deleted_success":           "Domain deleted.",
			"delete_last_error":         "Cannot delete the last remaining domain.",
			"delete_active_tasks_error": "Cannot delete domain while it has pending or running tasks.",
			"empty_domains":             "No domains configured yet.",
			"reachability_title":        "Connectivity Test Result",
		},
		"admin": {
			"title":                    "System & Security - Monomail-Sync",
			"subtitle":                 "Manage administrator password, active sessions, audit trail, and runtime health.",
			"password_section":         "Change Administrator Password",
			"current_password":         "Current Password",
			"new_password":             "New Password (min 8, max 72 chars)",
			"confirm_password":         "Confirm New Password",
			"change_password_btn":      "Update Password",
			"password_changed":         "Password updated. Other active sessions have been signed out.",
			"password_mismatch":        "New passwords do not match.",
			"password_too_short":       "Password must be at least 8 characters.",
			"password_too_long":        "Password cannot exceed 72 bytes.",
			"password_wrong_current":   "Current password is incorrect.",
			"system_section":           "System Health & Security Checks",
			"version":                  "Version",
			"uptime":                   "Uptime",
			"goroutines":               "Goroutines",
			"memory_usage":             "Memory (Alloc / Sys)",
			"cpu_cores":                "CPU Cores",
			"imapsync_status":          "imapsync Binary",
			"imapsync_ok":              "Available",
			"imapsync_missing":         "Not Found",
			"encryption_status":        "Credential Encryption Key",
			"encryption_ok":            "Configured (AES-256-GCM)",
			"encryption_missing":       "Missing",
			"admin_creds_status":       "Admin Account Security",
			"admin_creds_default_warn": "Default admin/admin password is still active. Change it immediately.",
			"admin_creds_ok":           "Custom password active",
			"sessions_section":         "Active Sessions",
			"session_user":             "User",
			"session_ip":               "IP Address",
			"session_agent":            "User Agent",
			"session_created":          "Signed In",
			"session_last_activity":    "Last Activity",
			"session_current":          "Current",
			"terminate_session":        "Revoke",
			"terminate_all":            "Revoke All Other Sessions",
			"confirm_terminate_all":    "Revoke all other active sessions?",
			"session_terminated":       "Session revoked.",
			"no_sessions":              "No active sessions found.",
			"audit_section":            "Audit Log",
			"audit_time":               "Time",
			"audit_user":               "User",
			"audit_action":             "Action",
			"audit_details":            "Details",
			"audit_ip":                 "IP Address",
			"no_audit":                 "No audit entries recorded yet.",
		},
		"steps": {
			"queued":     "Queued",
			"validating": "Validating Credentials",
			"connecting": "Connecting to IMAP Servers",
			"scanning":   "Scanning Folders",
			"syncing":    "Transferring Messages",
			"verifying":  "Finalizing & Verifying",
			"completed":  "Completed",
			"failed":     "Failed",
			"cancelled":  "Cancelled",
		},
		"errors": {
			"cat_auth":                  "Authentication Error",
			"cat_tls":                   "TLS / Certificate Error",
			"cat_network":               "Network / Timeout Error",
			"cat_quota":                 "Quota / Storage Limit",
			"cat_system":                "System / Process Error",
			"cat_unknown":               "Unexpected Error",
			"hint_auth":                 "Check the username, email suffix, and password. For Gmail/Workspace/Yahoo/iCloud, use an App Password and verify IMAP access is enabled.",
			"hint_tls":                  "TLS handshake or certificate check failed. Verify the server hostname, port (993 for SSL/TLS, 143 for STARTTLS), or enable 'Allow self-signed certificate' for internal servers.",
			"hint_network":              "Could not reach the IMAP server or the connection timed out. Check the hostname, port, firewall rules, and DNS resolution.",
			"hint_quota":                "Destination mailbox quota or rate limit was exceeded. Increase the user quota or wait before retrying.",
			"hint_system":               "Local sync process or disk error occurred. Check server disk space, imapsync availability, and task logs.",
			"hint_unknown":              "Check the task log for the exact server response, verify credentials, and retry.",
			"server_restart_interrupted": "Interrupted because the server restarted; you can retry this task.",
		},
		"notify": {
			"success_subject": "Monomail-Sync: Synchronization Completed",
			"success_body":    "Synchronization completed successfully.",
			"fail_subject":    "Monomail-Sync: Synchronization Failed",
			"fail_body":       "Synchronization failed. Check the task log for details.",
		},
	},
	"tr": {
		"common": {
			"app_name":             "Monomail-Sync",
			"loading":              "Yükleniyor...",
			"save":                 "Kaydet",
			"cancel":               "İptal",
			"delete":               "Sil",
			"edit":                 "Düzenle",
			"create":               "Oluştur",
			"close":                "Kapat",
			"confirm":              "Onayla",
			"refresh":              "Yenile",
			"search":               "Ara",
			"reset":                "Sıfırla",
			"clear":                "Temizle",
			"yes":                  "Evet",
			"no":                   "Hayır",
			"actions":              "İşlemler",
			"status":               "Durum",
			"created_at":           "Oluşturulma",
			"updated_at":           "Güncellenme",
			"all":                  "Tümü",
			"none":                 "Yok",
			"back":                 "Geri",
			"copy":                 "Kopyala",
			"optional":             "İsteğe Bağlı",
			"required":             "Zorunlu",
			"theme_dark":           "Koyu",
			"theme_light":          "Açık",
			"theme_toggle":         "Tema Değiştir",
			"lang_en":              "EN",
			"lang_tr":              "TR",
			"lang_switch":          "Dil Değiştir",
			"tls_mode_tls":         "SSL/TLS (993)",
			"tls_mode_starttls":    "STARTTLS (143)",
			"tls_mode_none":        "Şifresiz (TLS Yok)",
			"tls_mode_ews":         "Exchange EWS (HTTPS 443)",
			"tls_none_warning":     "Şifresiz IMAP parolaları açık metin iletir. Mümkünse TLS veya STARTTLS kullanın.",
			"skip_tls_verify":      "Kendinden imzalı sertifikaya izin ver",
			"skip_tls_verify_hint": "Yalnız iç ağdaki kendinden imzalı sertifika kullanan sunucular için açın.",
			"port":                 "Port",
			"server":               "Sunucu",
			"provider":             "Sağlayıcı",
			"domain_suffix":        "Hesap Son Eki",
			"domain_suffix_hint":   "Kullanıcı adında @ yoksa otomatik eklenir (örnek: @eski.com).",
		},
		"layout_nav": {
			"brand":               "Monomail-Sync",
			"workspace":           "Taşıma Merkezi",
			"domains":             "Alan Adları",
			"admin":               "Sistem & Güvenlik",
			"logout":              "Çıkış Yap",
			"active_domain_label": "Aktif Alan Adı",
			"direction_label":     "Taşıma Yönü",
			"switch_domain":       "Alan Adı Değiştir",
			"manage_domains":      "Alan Adlarını Yönet",
			"setup_warning":       "Örnek sunucu adresi algılandı (imap.example.com). Taşıma başlatmadan önce gerçek posta sunucularınızı tanımlayın.",
			"setup_action":        "Alan Adını Yapılandır",
		},
		"login": {
			"title":                 "Giriş Yap - Monomail-Sync",
			"sign_in":               "Giriş Yap",
			"description":           "Posta taşıma işlemlerini yönetmek için yönetici hesabınızla oturum açın.",
			"username":              "Kullanıcı Adı",
			"password":              "Parola",
			"submit":                "Giriş Yap",
			"invalid_credentials":   "Kullanıcı adı veya parola hatalı.",
			"rate_limited":          "Çok fazla hatalı giriş denemesi yapıldı. Birkaç dakika bekleyip tekrar deneyin.",
			"csrf_error":            "Güvenlik anahtarının süresi doldu. Sayfayı yenileyip tekrar deneyin.",
			"default_creds_warning": "Varsayılan admin/admin parolası hala etkin. Giriş yaptıktan hemen sonra parolanızı değiştirin.",
		},
		"index": {
			"title":                     "Taşıma Merkezi - Monomail-Sync",
			"subtitle":                  "Hesapları doğrulayın, tekli veya toplu taşıma başlatın ve adım adım ilerlemeyi canlı izleyin.",
			"kpi_total":                 "Toplam İşlem",
			"kpi_in_progress":           "Devam Eden",
			"kpi_completed":             "Tamamlanan",
			"kpi_failed":                "Hatalı",
			"kpi_pending":               "Kuyrukta",
			"kpi_cancelled":             "İptal Edilen",
			"kpi_success_rate":          "Başarı Oranı",
			"tab_single":                "Tek Hesap Taşıma",
			"tab_bulk":                  "Toplu Hesap Taşıma",
			"source_details":            "Kaynak Posta Kutusu",
			"destination_details":       "Hedef Posta Kutusu",
			"account":                   "Hesap / E-posta",
			"account_name":              "Kullanıcı Adı veya E-posta",
			"password":                  "Parola",
			"server":                    "IMAP Sunucusu",
			"port":                      "Port",
			"tls_mode":                  "Güvenlik",
			"skip_tls":                  "Kendinden imzalı sertifikaya izin ver",
			"suffix_hint":               "Yalnız kullanıcı adı yazarsanız (@ olmadan), aktif alan adının son eki otomatik eklenir.",
			"override_servers":          "Sunucu ayarlarını bu işlem için özelleştir",
			"validate":                  "1. Bağlantıyı Doğrula ve Klasörleri Karşılaştır",
			"sync":                      "2. Senkronizasyonu Başlat",
			"reset_form":                "Formu Temizle",
			"source_connecting":         "Kaynak sunucuya bağlanılıyor...",
			"source_success":            "Kaynak bağlantısı doğrulandı",
			"dest_connecting":           "Hedef sunucuya bağlanılıyor...",
			"dest_success":              "Hedef bağlantısı doğrulandı",
			"dest_waiting":              "Kaynak kontrolü bekleniyor...",
			"dest_skipped":              "Atlandı",
			"connection_failed":         "IMAP sunucusuna erişilemedi",
			"auth_failed":               "Kullanıcı adı veya parola hatalı",
			"missing_field":             "Gerekli alan boş bırakılamaz",
			"source_label":              "Kaynak",
			"dest_label":                "Hedef",
			"stats_loading":             "Klasörler ve boyutlar okunuyor...",
			"stats_success":             "Klasör karşılaştırması hazır",
			"stats_error":               "Posta kutusu istatistikleri alınamadı",
			"folder":                    "Klasör",
			"source_count":              "Kaynak İleti",
			"source_size":               "Kaynak Boyut",
			"dest_count":                "Hedef İleti",
			"dest_size":                 "Hedef Boyut",
			"diff_count":                "Fark",
			"total":                     "Toplam",
			"comparison_title":          "Klasör Karşılaştırması",
			"no_folders":                "Seçilebilir klasör bulunamadı.",
			"bulk_title":                "Toplu Hesap Taşıma",
			"bulk_description":          "Hesap listesini yapıştırın veya CSV/TXT dosyası yükleyin, hatalı satırları önizlemede görün, isterseniz bağlantıları test edip toplu taşımayı başlatın.",
			"format_hint":               "Satır biçimi: kaynak_hesap,kaynak_parola,hedef_hesap,hedef_parola (virgül, iki nokta veya noktalı virgül ile ayrılır).",
			"fill_sample":               "Örnek Formatı Doldur",
			"upload_file":               "CSV / TXT Yükle",
			"job_name":                  "Toplu İşlem Adı",
			"job_name_placeholder":      "Örn. Muhasebe Ekibi Taşıması",
			"preview_btn":               "1. Listeyi Önizle",
			"prevalidate_btn":           "Bağlantıları Önden Test Et",
			"start_bulk_btn":            "2. Seçili Hesapları Taşımayı Başlat",
			"preview_title":             "İçe Aktarma Önizlemesi",
			"preview_empty":             "Önizleme için en az bir hesap satırı girin veya dosya yükleyin.",
			"preview_valid_count":       "Hazır",
			"preview_invalid_count":     "Hatalı",
			"row_index":                 "#",
			"row_source":                "Kaynak Hesap",
			"row_dest":                  "Hedef Hesap",
			"row_status":                "Doğrulama",
			"row_warnings":              "Uyarılar",
			"row_valid":                 "Hazır",
			"row_invalid":               "Geçersiz",
			"row_missing_fields":        "Eksik alan var (4 sütun gerekli)",
			"row_duplicate":             "Listede yinelenen kaynak hesap",
			"row_invalid_chars":         "Desteklenmeyen kontrol karakteri içeriyor",
			"progress_title":            "Canlı Toplu Taşıma İlerlemesi",
			"overall_progress":          "Genel İlerleme",
			"recent_jobs":               "Son Toplu İşlemler",
			"no_jobs":                   "Henüz toplu taşıma kaydı yok.",
			"job_status_queued":         "Kuyrukta",
			"job_status_running":        "Çalışıyor",
			"job_status_completed":      "Tamamlandı",
			"job_status_partial_failed": "Kısmi Hata ile Bitti",
			"job_status_failed":         "Başarısız",
			"job_status_cancelled":      "İptal Edildi",
			"queue_title":               "İşlem Kuyruğu ve Çoklu İşlem Yönetimi",
			"scope_active_domain":       "Yalnız Aktif Alan Adı",
			"scope_all_domains":         "Tüm Alan Adları",
			"search_placeholder":        "Hesap veya sunucu ara...",
			"filter_all":                "Tümü",
			"filter_pending":            "Kuyrukta",
			"filter_in_progress":        "Devam Eden",
			"filter_done":               "Tamamlanan",
			"filter_error":              "Hatalı",
			"filter_cancelled":          "İptal Edilen",
			"select_all":                "Görünür satırları seç",
			"selected_count":            "seçili",
			"bulk_retry":                "Seçilenleri Yeniden Başlat",
			"bulk_cancel":               "Seçilenleri İptal Et",
			"bulk_validate":             "Seçilenleri Doğrula",
			"bulk_delete":               "Seçilenleri Sil",
			"confirm_bulk_delete":       "Seçili görevler silinsin mi? Çalışan görevler atlanır.",
			"confirm_delete":            "Bu görev kalıcı olarak silinsin mi?",
			"col_domain":                "Alan Adı",
			"col_source":                "Kaynak",
			"col_destination":           "Hedef",
			"col_status":                "Durum",
			"col_progress":              "İlerleme",
			"col_details":               "Ayrıntı",
			"col_actions":               "İşlemler",
			"status_pending":            "Kuyrukta",
			"status_in_progress":        "Devam Ediyor",
			"status_done":               "Tamamlandı",
			"status_error":              "Hata",
			"status_cancelled":          "İptal Edildi",
			"btn_steps":                 "Adımlar",
			"btn_log":                   "Günlük",
			"btn_retry":                 "Tekrar Dene",
			"btn_cancel":                "İptal",
			"btn_delete":                "Sil",
			"empty_queue":               "Seçili filtreye uyan taşıma görevi bulunamadı.",
			"log_modal_title":           "Görev Günlüğü ve Adımlar",
			"log_empty":                 "Henüz günlük çıktısı oluşmadı.",
			"steps_modal_title":         "Adım Adım İlerleme",
			"error_hint_label":          "Önerilen Çözüm",
			"error_detail_label":        "Teknik Hata Ayrıntısı",
			"sse_connected":             "Canlı akış bağlı",
			"sse_reconnecting":          "Canlı akış yeniden bağlanıyor...",
			"sync_added":                "Taşıma görevi kuyruğa eklendi.",
			"task_retried":              "Görev yeniden kuyruğa alındı.",
			"task_cancelled":            "Görev iptal edildi.",
			"task_deleted":              "Görev silindi.",
			"bulk_action_done":          "Toplu işlem tamamlandı.",
			"bulk_delete_running_error": "Çalışmakta olan görev silinemez. Önce iptal edin.",
		},
		"domains": {
			"title":                     "Alan Adı Yönetimi - Monomail-Sync",
			"subtitle":                  "Her alan adı için kaynak ve hedef posta sunucusu ayarlarını tanımlayın; operatörler her seferinde sunucu adresi girmek zorunda kalmasın.",
			"add_domain":                "Alan Adı Ekle",
			"edit_domain":               "Alan Adını Düzenle",
			"activate":                  "Aktif Yap",
			"active_badge":              "Aktif Alan Adı",
			"test_connection":           "Sunucuları Test Et",
			"delete_domain":             "Sil",
			"confirm_delete":            "Bu alan adı profili silinsin mi? Tamamlanmış görevlerdeki alan adı kaydı korunur.",
			"name":                      "Alan Adı",
			"name_placeholder":          "Örn. sirket.com",
			"display_name":              "Görünen Ad",
			"display_name_placeholder":  "Örn. Şirket Ana Taşıma",
			"source_section":            "Kaynak Sunucu",
			"dest_section":              "Hedef Sunucu",
			"provider_preset":           "Sağlayıcı Şablonu",
			"imap_server":               "IMAP Sunucusu",
			"imap_port":                 "Port",
			"tls_mode":                  "TLS Modu",
			"skip_tls_verify":           "Kendinden imzalı sertifikaya izin ver",
			"account_suffix":            "Varsayılan Hesap Son Eki",
			"suffix_placeholder":        "Örn. @sirket.com",
			"test_success":              "Her iki sunucuya da erişilebiliyor.",
			"test_failed":               "Sunucu erişim testi başarısız oldu.",
			"test_source_ok":            "Kaynak erişilebilir",
			"test_dest_ok":              "Hedef erişilebilir",
			"saved_success":             "Alan adı kaydedildi.",
			"activated_success":         "Aktif alan adı değiştirildi.",
			"deleted_success":           "Alan adı silindi.",
			"delete_last_error":         "Son kalan alan adı silinemez.",
			"delete_active_tasks_error": "Kuyrukta veya çalışmakta olan görevleri bulunan alan adı silinemez.",
			"empty_domains":             "Henüz tanımlı alan adı yok.",
			"reachability_title":        "Bağlantı Testi Sonucu",
		},
		"admin": {
			"title":                    "Sistem & Güvenlik - Monomail-Sync",
			"subtitle":                 "Yönetici parolasını, aktif oturumları, denetim kayıtlarını ve sistem sağlığını yönetin.",
			"password_section":         "Yönetici Parolasını Değiştir",
			"current_password":         "Mevcut Parola",
			"new_password":             "Yeni Parola (en az 8, en fazla 72 karakter)",
			"confirm_password":         "Yeni Parola (Tekrar)",
			"change_password_btn":      "Parolayı Güncelle",
			"password_changed":         "Parola güncellendi. Diğer aktif oturumlar kapatıldı.",
			"password_mismatch":        "Yeni parolalar eşleşmiyor.",
			"password_too_short":       "Parola en az 8 karakter olmalıdır.",
			"password_too_long":        "Parola 72 baytı geçemez.",
			"password_wrong_current":   "Mevcut parola hatalı.",
			"system_section":           "Sistem Sağlığı ve Güvenlik Kontrolleri",
			"version":                  "Sürüm",
			"uptime":                   "Çalışma Süresi",
			"goroutines":               "Goroutine Sayısı",
			"memory_usage":             "Bellek (Kullanılan / Sistem)",
			"cpu_cores":                "CPU Çekirdeği",
			"imapsync_status":          "imapsync Aracı",
			"imapsync_ok":              "Hazır",
			"imapsync_missing":         "Bulunamadı",
			"encryption_status":        "Parola Şifreleme Anahtarı",
			"encryption_ok":            "Yapılandırıldı (AES-256-GCM)",
			"encryption_missing":       "Eksik",
			"admin_creds_status":       "Yönetici Hesabı Güvenliği",
			"admin_creds_default_warn": "Varsayılan admin/admin parolası hala aktif. Hemen değiştirin.",
			"admin_creds_ok":           "Özel parola aktif",
			"sessions_section":         "Aktif Oturumlar",
			"session_user":             "Kullanıcı",
			"session_ip":               "IP Adresi",
			"session_agent":            "Tarayıcı / İstemci",
			"session_created":          "Giriş Zamanı",
			"session_last_activity":    "Son Etkinlik",
			"session_current":          "Bu Oturum",
			"terminate_session":        "Sonlandır",
			"terminate_all":            "Diğer Tüm Oturumları Kapat",
			"confirm_terminate_all":    "Diğer tüm aktif oturumlar kapatılsın mı?",
			"session_terminated":       "Oturum sonlandırıldı.",
			"no_sessions":              "Aktif oturum bulunamadı.",
			"audit_section":            "Denetim Günlüğü",
			"audit_time":               "Zaman",
			"audit_user":               "Kullanıcı",
			"audit_action":             "İşlem",
			"audit_details":            "Ayrıntı",
			"audit_ip":                 "IP Adresi",
			"no_audit":                 "Henüz denetim kaydı yok.",
		},
		"steps": {
			"queued":     "Kuyrukta Bekliyor",
			"validating": "Kimlik Bilgileri Doğrulanıyor",
			"connecting": "IMAP Sunucularına Bağlanılıyor",
			"scanning":   "Klasörler Taranıyor",
			"syncing":    "İletiler Aktarılıyor",
			"verifying":  "Doğrulanıyor ve Tamamlanıyor",
			"completed":  "Tamamlandı",
			"failed":     "Başarısız Oldu",
			"cancelled":  "İptal Edildi",
		},
		"errors": {
			"cat_auth":                  "Kimlik Doğrulama Hatası",
			"cat_tls":                   "TLS / Sertifika Hatası",
			"cat_network":               "Ağ / Zaman Aşımı Hatası",
			"cat_quota":                 "Kota / Depolama Sınırı",
			"cat_system":                "Sistem / Süreç Hatası",
			"cat_unknown":               "Beklenmeyen Hata",
			"hint_auth":                 "Kullanıcı adını, alan adı son ekini ve parolayı kontrol edin. Gmail, Workspace, Yahoo veya iCloud kullanıyorsanız Uygulama Şifresi oluşturup IMAP erişimini açın.",
			"hint_tls":                  "TLS el sıkışması veya sertifika doğrulaması başarısız oldu. Sunucu adını ve portu (SSL/TLS için 993, STARTTLS için 143) kontrol edin; iç sunucuysa 'Kendinden imzalı sertifikaya izin ver' seçeneğini açın.",
			"hint_network":              "IMAP sunucusuna ulaşılamadı veya bağlantı zaman aşımına uğradı. Sunucu adresini, portu, güvenlik duvarı kurallarını ve DNS çözümlemesini kontrol edin.",
			"hint_quota":                "Hedef posta kutusu kotası veya hız sınırı aşıldı. Kullanıcının kotasını artırıp biraz bekledikten sonra yeniden deneyin.",
			"hint_system":               "Yerel aktarım sürecinde veya diskte hata oluştu. Disk alanını, imapsync kurulumunu ve görev günlüğünü kontrol edin.",
			"hint_unknown":              "Sunucu yanıtını görmek için görev günlüğünü açın, hesap bilgilerini doğrulayıp yeniden deneyin.",
			"server_restart_interrupted": "Sunucu yeniden başlatıldığı için kesildi; yeniden başlatabilirsiniz.",
		},
		"notify": {
			"success_subject": "Monomail-Sync: Senkronizasyon Tamamlandı",
			"success_body":    "Senkronizasyon işlemi başarıyla tamamlandı.",
			"fail_subject":    "Monomail-Sync: Senkronizasyon Başarısız",
			"fail_body":       "Senkronizasyon başarısız oldu. Ayrıntılar için görev günlüğünü inceleyin.",
		},
	},
}
