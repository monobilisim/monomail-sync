package model

type TLSMode string

const (
	TLSModeTLS      TLSMode = "tls"
	TLSModeStartTLS TLSMode = "starttls"
	TLSModeNone     TLSMode = "none"
	TLSModeEWS      TLSMode = "ews"
)

func (m TLSMode) Valid() bool {
	return m == TLSModeTLS || m == TLSModeStartTLS || m == TLSModeNone || m == TLSModeEWS
}

func DefaultPortForTLSMode(m TLSMode) int {
	switch m {
	case TLSModeTLS:
		return 993
	case TLSModeEWS:
		return 443
	default:
		return 143
	}
}

type Domain struct {
	ID                  int64   `json:"id"`
	Name                string  `json:"name"`
	DisplayName         string  `json:"display_name"`
	SourceProvider      string  `json:"source_provider"`
	SourceServer        string  `json:"source_server"`
	SourcePort          int     `json:"source_port"`
	SourceTLSMode       TLSMode `json:"source_tls_mode"`
	SourceSkipTLSVerify bool    `json:"source_skip_tls_verify"`
	SourceDomainSuffix  string  `json:"source_domain_suffix"`
	DestProvider        string  `json:"dest_provider"`
	DestServer          string  `json:"dest_server"`
	DestPort            int     `json:"dest_port"`
	DestTLSMode         TLSMode `json:"dest_tls_mode"`
	DestSkipTLSVerify   bool    `json:"dest_skip_tls_verify"`
	DestDomainSuffix    string  `json:"dest_domain_suffix"`
	DestDAVURL          string  `json:"dest_dav_url"`
	IsActive            bool    `json:"is_active"`
	CreatedAt           int64   `json:"created_at"`
	UpdatedAt           int64   `json:"updated_at"`
}

type TaskStatus string

const (
	TaskStatusPending    TaskStatus = "Pending"
	TaskStatusInProgress TaskStatus = "In Progress"
	TaskStatusDone       TaskStatus = "Done"
	TaskStatusError      TaskStatus = "Error"
	TaskStatusCancelled  TaskStatus = "Cancelled"
)

type TaskPhase string

const (
	TaskPhaseQueued     TaskPhase = "queued"
	TaskPhaseValidating TaskPhase = "validating"
	TaskPhaseConnecting TaskPhase = "connecting"
	TaskPhaseScanning   TaskPhase = "scanning"
	TaskPhaseSyncing    TaskPhase = "syncing"
	TaskPhaseVerifying  TaskPhase = "verifying"
	TaskPhaseCompleted  TaskPhase = "completed"
	TaskPhaseFailed     TaskPhase = "failed"
	TaskPhaseCancelled  TaskPhase = "cancelled"
)

type TaskStep struct {
	Key       string `json:"key"`
	Label     string `json:"label"`
	Status    string `json:"status"`
	Detail    string `json:"detail,omitempty"`
	Timestamp int64  `json:"timestamp,omitempty"`
}

type TaskProgress struct {
	TaskID        int64      `json:"task_id"`
	Phase         TaskPhase  `json:"phase"`
	Percent       int        `json:"percent"`
	CurrentFolder string     `json:"current_folder"`
	FoldersDone   int        `json:"folders_done"`
	FoldersTotal  int        `json:"folders_total"`
	MsgsDone      int        `json:"msgs_done"`
	MsgsTotal     int        `json:"msgs_total"`
	Speed         string     `json:"speed"`
	BytesCopied   string     `json:"bytes_copied"`
	EtaSeconds    int        `json:"eta_seconds"`
	Steps         []TaskStep `json:"steps"`
}

type SyncErrorCategory string

const (
	ErrorCategoryAuth    SyncErrorCategory = "auth"
	ErrorCategoryTLS     SyncErrorCategory = "tls"
	ErrorCategoryNetwork SyncErrorCategory = "network"
	ErrorCategoryQuota   SyncErrorCategory = "quota"
	ErrorCategorySystem  SyncErrorCategory = "system"
	ErrorCategoryUnknown SyncErrorCategory = "unknown"
)

type Task struct {
	ID                   int64             `json:"id"`
	DomainID             *int64            `json:"domain_id"`
	DomainName           string            `json:"domain_name"`
	BulkJobID            *int64            `json:"bulk_job_id"`
	SourceAccount        string            `json:"source_account"`
	SourceServer         string            `json:"source_server"`
	SourcePort           int               `json:"source_port"`
	SourceTLSMode        TLSMode           `json:"source_tls_mode"`
	SourceSkipTLSVerify  bool              `json:"source_skip_tls_verify"`
	SourcePassword       string            `json:"-"`
	DestinationAccount   string            `json:"destination_account"`
	DestinationServer    string            `json:"destination_server"`
	DestinationPort      int               `json:"dest_port"`
	DestTLSMode          TLSMode           `json:"dest_tls_mode"`
	DestSkipTLSVerify    bool              `json:"dest_skip_tls_verify"`
	DestinationPassword  string            `json:"-"`
	SyncMail             bool              `json:"sync_mail"`
	SyncCalendar         bool              `json:"sync_calendar"`
	SyncContacts         bool              `json:"sync_contacts"`
	DestDAVURL           string            `json:"dest_dav_url"`
	Status               TaskStatus        `json:"status"`
	Phase                TaskPhase         `json:"phase"`
	ProgressPercent      int               `json:"progress_percent"`
	CurrentFolder        string            `json:"current_folder"`
	FoldersDone          int               `json:"folders_done"`
	FoldersTotal         int               `json:"folders_total"`
	MsgsDone             int               `json:"msgs_done"`
	MsgsTotal            int               `json:"msgs_total"`
	Speed                string            `json:"speed"`
	BytesCopied          string            `json:"bytes_copied"`
	EtaSeconds           int               `json:"eta_seconds"`
	MessagesCopied       int               `json:"messages_copied"`
	CalendarEventsCopied int               `json:"calendar_events_copied"`
	ContactsCopied       int               `json:"contacts_copied"`
	BytesTransferred     int64             `json:"bytes_transferred"`
	LogFile              string            `json:"log_file"`
	ErrorCategory        SyncErrorCategory `json:"error_category"`
	ErrorDetail          string            `json:"error_detail"`
	ErrorHint            string            `json:"error_hint"`
	Steps                []TaskStep        `json:"steps"`
	CreatedAt            int64             `json:"created_at"`
	StartedAt            int64             `json:"started_at"`
	EndedAt              int64             `json:"ended_at"`
}

func (t Task) HasAnySyncScope() bool {
	return t.SyncMail || t.SyncCalendar || t.SyncContacts
}

type TaskFilter struct {
	DomainID *int64
	Status   string
	Query    string
	Page     int
	PageSize int
}

type TaskListResult struct {
	Tasks      []Task `json:"tasks"`
	Total      int    `json:"total"`
	Page       int    `json:"page"`
	PageSize   int    `json:"page_size"`
	TotalPages int    `json:"total_pages"`
}

const (
	BulkStatusQueued        = "queued"
	BulkStatusRunning       = "running"
	BulkStatusCompleted     = "completed"
	BulkStatusPartialFailed = "partial_failed"
	BulkStatusFailed        = "failed"
	BulkStatusCancelled     = "cancelled"
)

type BulkJob struct {
	ID             int64  `json:"id"`
	DomainID       *int64 `json:"domain_id"`
	DomainName     string `json:"domain_name"`
	Name           string `json:"name"`
	Status         string `json:"status"`
	TotalItems     int    `json:"total_items"`
	CompletedItems int    `json:"completed_items"`
	FailedItems    int    `json:"failed_items"`
	CancelledItems int    `json:"cancelled_items"`
	CreatedBy      string `json:"created_by"`
	CreatedAt      int64  `json:"created_at"`
	StartedAt      int64  `json:"started_at"`
	EndedAt        int64  `json:"ended_at"`
	Tasks          []Task `json:"tasks"`
}

type BulkPreviewRow struct {
	Index               int      `json:"index"`
	SourceAccount       string   `json:"source_account"`
	SourcePassword      string   `json:"-"`
	DestinationAccount  string   `json:"destination_account"`
	DestinationPassword string   `json:"-"`
	Valid               bool     `json:"valid"`
	SourceValid         *bool    `json:"source_valid,omitempty"`
	DestValid           *bool    `json:"dest_valid,omitempty"`
	Warnings            []string `json:"warnings,omitempty"`
	Error               string   `json:"error,omitempty"`
}

type BulkActionRequest struct {
	Action  string  `json:"action"`
	TaskIDs []int64 `json:"task_ids"`
}

type BulkActionItemResult struct {
	ID          int64  `json:"id"`
	OK          bool   `json:"ok"`
	Error       string `json:"error,omitempty"`
	SourceValid *bool  `json:"source_valid,omitempty"`
	DestValid   *bool  `json:"dest_valid,omitempty"`
}

type BulkActionResult struct {
	Action  string                 `json:"action"`
	Results []BulkActionItemResult `json:"results"`
}

type DashboardStats struct {
	TotalTasks      int     `json:"total_tasks"`
	CompletedTasks  int     `json:"completed_tasks"`
	FailedTasks     int     `json:"failed_tasks"`
	PendingTasks    int     `json:"pending_tasks"`
	InProgressTasks int     `json:"in_progress_tasks"`
	CancelledTasks  int     `json:"cancelled_tasks"`
	SuccessRate     float64 `json:"success_rate"`
}

type FolderStat struct {
	Name     string  `json:"name"`
	Messages uint32  `json:"messages"`
	Size     uint64  `json:"size"`
	SizeMB   float64 `json:"size_mb"`
}

type MailboxStats struct {
	Mailboxes     []FolderStat `json:"mailboxes"`
	TotalMessages uint32       `json:"total_messages"`
	TotalSize     uint64       `json:"total_size"`
	TotalSizeMB   float64      `json:"total_size_mb"`
}

type FolderComparison struct {
	Folder         string  `json:"folder"`
	SourceMessages uint32  `json:"source_messages"`
	SourceSize     uint64  `json:"source_size"`
	SourceSizeMB   float64 `json:"source_size_mb"`
	DestMessages   uint32  `json:"dest_messages"`
	DestSize       uint64  `json:"dest_size"`
	DestSizeMB     float64 `json:"dest_size_mb"`
	DiffMessages   int64   `json:"diff_messages"`
}

type SessionInfo struct {
	ID           int64  `json:"id"`
	User         string `json:"user"`
	IPAddress    string `json:"ip_address"`
	UserAgent    string `json:"user_agent"`
	CreatedAt    int64  `json:"created_at"`
	LastActivity int64  `json:"last_activity"`
	ExpiresAt    int64  `json:"expires_at"`
	Active       bool   `json:"active"`
	IsCurrent    bool   `json:"is_current"`
}

type AuditEntry struct {
	ID        int64  `json:"id"`
	User      string `json:"user"`
	Action    string `json:"action"`
	Details   string `json:"details"`
	IPAddress string `json:"ip_address"`
	CreatedAt int64  `json:"created_at"`
}

type SystemInfo struct {
	Version              string `json:"version"`
	Uptime               string `json:"uptime"`
	Goroutines           int    `json:"goroutines"`
	MemoryAllocMB        uint64 `json:"memory_alloc"`
	MemoryTotalMB        uint64 `json:"memory_total"`
	MemorySysMB          uint64 `json:"memory_sys"`
	NumCPU               int    `json:"num_cpu"`
	ImapsyncAvailable    bool   `json:"imapsync_available"`
	ImapsyncVersion      string `json:"imapsync_version"`
	EncryptionConfigured bool   `json:"encryption_configured"`
	DefaultAdminActive   bool   `json:"default_admin_active"`
}

type SettingsCompat struct {
	SourceServer             string `json:"SourceServer"`
	SourceAccountPrefix      string `json:"SourceAccountPrefix"`
	SourceUseTLS             bool   `json:"SourceUseTLS"`
	DestinationServer        string `json:"DestinationServer"`
	DestinationAccountPrefix string `json:"DestinationAccountPrefix"`
	DestinationUseTLS        bool   `json:"DestinationUseTLS"`
}

type ProviderPreset struct {
	Name    string  `json:"name"`
	Host    string  `json:"host"`
	Port    int     `json:"port"`
	UseTLS  bool    `json:"use_tls"`
	TLSMode TLSMode `json:"tls_mode"`
}

var Providers = []ProviderPreset{
	{Name: "Custom", Host: "", Port: 993, UseTLS: true, TLSMode: TLSModeTLS},
	{Name: "Gmail", Host: "imap.gmail.com", Port: 993, UseTLS: true, TLSMode: TLSModeTLS},
	{Name: "Google Workspace", Host: "imap.gmail.com", Port: 993, UseTLS: true, TLSMode: TLSModeTLS},
	{Name: "Outlook", Host: "outlook.office365.com", Port: 993, UseTLS: true, TLSMode: TLSModeTLS},
	{Name: "Exchange (EWS)", Host: "", Port: 443, UseTLS: true, TLSMode: TLSModeEWS},
	{Name: "Exchange (DavMail EWS)", Host: "127.0.0.1", Port: 1143, UseTLS: false, TLSMode: TLSModeNone},
	{Name: "Yahoo", Host: "imap.mail.yahoo.com", Port: 993, UseTLS: true, TLSMode: TLSModeTLS},
	{Name: "Yandex", Host: "imap.yandex.com", Port: 993, UseTLS: true, TLSMode: TLSModeTLS},
	{Name: "Zoho Mail", Host: "imap.zoho.com", Port: 993, UseTLS: true, TLSMode: TLSModeTLS},
	{Name: "iCloud", Host: "imap.mail.me.com", Port: 993, UseTLS: true, TLSMode: TLSModeTLS},
	{Name: "GMX", Host: "imap.gmx.com", Port: 993, UseTLS: true, TLSMode: TLSModeTLS},
	{Name: "ProtonMail", Host: "127.0.0.1", Port: 1143, UseTLS: false, TLSMode: TLSModeNone},
}
