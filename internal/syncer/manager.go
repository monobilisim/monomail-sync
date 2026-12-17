package syncer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"imap-sync/config"
	"imap-sync/internal/i18n"
	"imap-sync/internal/model"
	"imap-sync/internal/store"
	"imap-sync/logger"
)

const (
	DefaultMaxWorkers  = 3
	subscriberBufSize  = 64
	dbProgressInterval = 500 * time.Millisecond
	sseProgressMinGap  = 500 * time.Millisecond
)

var ErrManagerClosed = errors.New("sync manager is shutting down")

type SSEEvent struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

type ManagerOption func(*Manager)

func WithNotifier(n Notifier) ManagerOption {
	return func(m *Manager) {
		m.notifier = n
	}
}

func WithLanguage(lang string) ManagerOption {
	return func(m *Manager) {
		if lang != "" {
			m.lang = lang
		}
	}
}

type Manager struct {
	store      *store.Store
	runner     SyncRunner
	notifier   Notifier
	maxWorkers int
	logDir     string
	lang       string

	dispatchMu sync.Mutex

	mu            sync.RWMutex
	started       bool
	shuttingDown  bool
	rootCtx       context.Context
	rootCancel    context.CancelFunc
	activeCancels map[int64]context.CancelFunc
	cancelReasons map[int64]string
	liveProgress  map[int64]*model.TaskProgress

	wakeCh   chan struct{}
	wg       sync.WaitGroup
	notifyWg sync.WaitGroup

	subMu      sync.RWMutex
	nextID     atomic.Uint64
	subs       map[uint64]chan SSEEvent
	subsClosed bool
}

func NewManager(st *store.Store, runner SyncRunner, maxWorkers int, logDir string, opts ...ManagerOption) *Manager {
	if maxWorkers <= 0 {
		maxWorkers = DefaultMaxWorkers
	}
	if logDir == "" {
		logDir = DefaultLogDir
	}
	if runner == nil {
		runner = NewImapsyncRunner(logDir)
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	m := &Manager{
		store:         st,
		runner:        runner,
		maxWorkers:    maxWorkers,
		logDir:        logDir,
		lang:          config.Conf.Language,
		rootCtx:       rootCtx,
		rootCancel:    rootCancel,
		activeCancels: make(map[int64]context.CancelFunc),
		cancelReasons: make(map[int64]string),
		liveProgress:  make(map[int64]*model.TaskProgress),
		wakeCh:        make(chan struct{}, maxWorkers),
		subs:          make(map[uint64]chan SSEEvent),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

func (m *Manager) SetNotifier(n Notifier) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.notifier = n
}

func (m *Manager) getNotifier() Notifier {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.notifier
}

func (m *Manager) Start() {
	m.mu.Lock()
	if m.started || m.shuttingDown {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.mu.Unlock()

	for i := 0; i < m.maxWorkers; i++ {
		m.wg.Add(1)
		go m.workerLoop()
	}
	m.notifyWorkers()
}

func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	if m.shuttingDown {
		m.mu.Unlock()
		return nil
	}
	m.shuttingDown = true
	started := m.started
	cancels := make([]context.CancelFunc, 0, len(m.activeCancels))
	for id, cancel := range m.activeCancels {
		if _, exists := m.cancelReasons[id]; !exists {
			m.cancelReasons[id] = i18n.T(m.effectiveLang(), "errors.server_restart_interrupted")
		}
		cancels = append(cancels, cancel)
	}
	m.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	m.rootCancel()
	m.CloseSubscribers()

	if !started {
		notifyDone := make(chan struct{})
		go func() {
			m.notifyWg.Wait()
			close(notifyDone)
		}()
		if ctx == nil {
			<-notifyDone
			return nil
		}
		select {
		case <-notifyDone:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		m.notifyWg.Wait()
		close(done)
	}()

	if ctx == nil {
		<-done
		return nil
	}

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) CloseSubscribers() {
	m.subMu.Lock()
	defer m.subMu.Unlock()
	if m.subsClosed {
		return
	}
	m.subsClosed = true
	for id, ch := range m.subs {
		delete(m.subs, id)
		close(ch)
	}
}

func (m *Manager) effectiveLang() string {
	if m.lang != "" {
		return m.lang
	}
	return config.Conf.Language
}

func (m *Manager) isShuttingDown() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.shuttingDown
}

func (m *Manager) notifyWorkers() {
	for i := 0; i < m.maxWorkers; i++ {
		select {
		case m.wakeCh <- struct{}{}:
		default:
			return
		}
	}
}

func (m *Manager) Subscribe() (uint64, <-chan SSEEvent, func()) {
	m.subMu.Lock()
	if m.subsClosed {
		m.subMu.Unlock()
		closedCh := make(chan SSEEvent)
		close(closedCh)
		return 0, closedCh, func() {}
	}
	id := m.nextID.Add(1)
	ch := make(chan SSEEvent, subscriberBufSize)
	m.subs[id] = ch
	m.subMu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			m.subMu.Lock()
			if existing, ok := m.subs[id]; ok {
				delete(m.subs, id)
				close(existing)
			}
			m.subMu.Unlock()
		})
	}
	return id, ch, unsub
}

func (m *Manager) publish(evt SSEEvent) {
	m.subMu.RLock()
	defer m.subMu.RUnlock()
	for _, ch := range m.subs {
		select {
		case ch <- evt:
		default:
		}
	}
}

func initialStepsForTask(lang string, t model.Task) []model.TaskStep {
	if t.SourceTLSMode == model.TLSModeEWS {
		return NewInitialStepsForScope(lang, t.SyncMail, t.SyncCalendar, t.SyncContacts)
	}
	return NewInitialSteps(lang)
}

func (m *Manager) EnqueueTask(ctx context.Context, t *model.Task) (*model.Task, error) {
	if t == nil {
		return nil, store.ErrInvalidInput
	}
	if m.isShuttingDown() {
		return nil, ErrManagerClosed
	}

	copyTask := *t
	copyTask.Status = model.TaskStatusPending
	copyTask.Phase = model.TaskPhaseQueued
	if len(copyTask.Steps) == 0 {
		copyTask.Steps = initialStepsForTask(m.effectiveLang(), copyTask)
	}

	created, err := m.store.CreateTask(ctx, &copyTask)
	if err != nil {
		return nil, err
	}

	m.emitTaskUpdate(ctx, created)
	m.emitStatsUpdate(ctx, created.DomainID)
	m.notifyWorkers()
	return created, nil
}

func (m *Manager) EnqueueBulkJob(ctx context.Context, job *model.BulkJob, tasks []model.Task) (*model.BulkJob, error) {
	if job == nil {
		return nil, store.ErrInvalidInput
	}
	if m.isShuttingDown() {
		return nil, ErrManagerClosed
	}

	lang := m.effectiveLang()
	prepared := make([]model.Task, len(tasks))
	for i := range tasks {
		prepared[i] = tasks[i]
		prepared[i].Status = model.TaskStatusPending
		prepared[i].Phase = model.TaskPhaseQueued
		if len(prepared[i].Steps) == 0 {
			prepared[i].Steps = initialStepsForTask(lang, prepared[i])
		}
	}

	created, err := m.store.CreateBulkJob(ctx, job, prepared)
	if err != nil {
		return nil, err
	}

	m.publish(SSEEvent{Type: "bulk_update", Data: created})
	for i := range created.Tasks {
		t := created.Tasks[i]
		m.publish(SSEEvent{Type: "task_update", Data: sanitizeTaskForEvent(&t)})
	}
	m.emitStatsUpdate(ctx, created.DomainID)
	m.notifyWorkers()
	return created, nil
}

func (m *Manager) CancelTask(ctx context.Context, id int64, reason string) error {
	if reason == "" {
		reason = i18n.StepLabel(m.effectiveLang(), "cancelled")
	}

	m.dispatchMu.Lock()
	m.mu.Lock()
	cancel, active := m.activeCancels[id]
	if active {
		m.cancelReasons[id] = reason
	}
	m.mu.Unlock()

	if active {
		m.dispatchMu.Unlock()
		cancel()
		return nil
	}

	err := m.store.CancelTask(ctx, id, reason)
	m.dispatchMu.Unlock()
	if err != nil {
		return err
	}

	if updated, getErr := m.store.GetTask(ctx, id); getErr == nil {
		m.emitTaskUpdate(ctx, updated)
		if updated.BulkJobID != nil {
			m.emitBulkUpdate(ctx, *updated.BulkJobID)
		}
		m.emitStatsUpdate(ctx, updated.DomainID)
	}
	return nil
}

func (m *Manager) RetryTask(ctx context.Context, id int64) (*model.Task, error) {
	if m.isShuttingDown() {
		return nil, ErrManagerClosed
	}

	m.dispatchMu.Lock()
	m.mu.RLock()
	_, active := m.activeCancels[id]
	m.mu.RUnlock()
	if active {
		m.dispatchMu.Unlock()
		return nil, store.ErrTaskInProgress
	}

	retried, err := m.store.RetryTask(ctx, id)
	if err != nil {
		m.dispatchMu.Unlock()
		return nil, err
	}

	initSteps := initialStepsForTask(m.effectiveLang(), *retried)
	_ = m.store.UpdateTaskProgress(ctx, id, model.TaskProgress{
		TaskID: id,
		Phase:  model.TaskPhaseQueued,
		Steps:  initSteps,
	})
	retried.Steps = initSteps
	m.dispatchMu.Unlock()

	m.emitTaskUpdate(ctx, retried)
	if retried.BulkJobID != nil {
		m.emitBulkUpdate(ctx, *retried.BulkJobID)
	}
	m.emitStatsUpdate(ctx, retried.DomainID)
	m.notifyWorkers()
	return retried, nil
}

func (m *Manager) DeleteTask(ctx context.Context, id int64) error {
	m.dispatchMu.Lock()
	m.mu.RLock()
	_, active := m.activeCancels[id]
	m.mu.RUnlock()
	if active {
		m.dispatchMu.Unlock()
		return store.ErrTaskInProgress
	}

	existing, getErr := m.store.GetTask(ctx, id)
	if getErr != nil {
		m.dispatchMu.Unlock()
		return getErr
	}

	err := m.store.DeleteTask(ctx, id)
	m.dispatchMu.Unlock()
	if err != nil {
		return err
	}

	m.publish(SSEEvent{
		Type: "task_update",
		Data: map[string]any{
			"id":        id,
			"deleted":   true,
			"domain_id": existing.DomainID,
		},
	})
	if existing.BulkJobID != nil {
		m.emitBulkUpdate(ctx, *existing.BulkJobID)
	}
	m.emitStatsUpdate(ctx, existing.DomainID)
	return nil
}

func (m *Manager) GetLiveProgress(taskID int64) *model.TaskProgress {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.liveProgress[taskID]
	if !ok || p == nil {
		return nil
	}
	cp := *p
	cp.Steps = cloneSteps(p.Steps)
	return &cp
}

func (m *Manager) workerLoop() {
	defer m.wg.Done()
	for {
		if m.isShuttingDown() {
			return
		}
		task, taskCtx, logBasename := m.claimNextTask()
		if task == nil {
			select {
			case <-m.rootCtx.Done():
				return
			case <-m.wakeCh:
				continue
			}
		}
		m.notifyWorkers()
		m.executeTask(taskCtx, task, logBasename)
	}
}

func (m *Manager) claimNextTask() (*model.Task, context.Context, string) {
	m.dispatchMu.Lock()
	defer m.dispatchMu.Unlock()

	if m.isShuttingDown() {
		return nil, nil, ""
	}

	pending, err := m.store.ListPendingTasks(m.rootCtx, m.maxWorkers*4+10)
	if err != nil {
		if m.rootCtx.Err() == nil {
			logger.Log.Warnf("Failed to list pending tasks: %v", err)
		}
		return nil, nil, ""
	}

	var chosen *model.Task
	m.mu.RLock()
	for i := range pending {
		if _, active := m.activeCancels[pending[i].ID]; !active {
			t := pending[i]
			chosen = &t
			break
		}
	}
	m.mu.RUnlock()

	if chosen == nil {
		return nil, nil, ""
	}

	logBasename := SanitizeLogBasename(chosen.ID, fmt.Sprintf("task_%d_%d.log", chosen.ID, time.Now().Unix()))
	if err := m.store.UpdateTaskStart(m.rootCtx, chosen.ID, logBasename); err != nil {
		if m.rootCtx.Err() == nil {
			logger.Log.Warnf("Failed to mark task %d as started: %v", chosen.ID, err)
		}
		return nil, nil, ""
	}

	taskCtx, cancel := context.WithCancel(m.rootCtx)
	initSteps := initialStepsForTask(m.effectiveLang(), *chosen)
	initSteps = advanceStepsToPhase(initSteps, "connecting", "", time.Now().Unix())

	m.mu.Lock()
	if m.shuttingDown {
		m.mu.Unlock()
		cancel()
		_ = m.store.CancelTask(context.Background(), chosen.ID, i18n.T(m.effectiveLang(), "errors.server_restart_interrupted"))
		return nil, nil, ""
	}
	m.activeCancels[chosen.ID] = cancel
	delete(m.cancelReasons, chosen.ID)
	m.liveProgress[chosen.ID] = &model.TaskProgress{
		TaskID: chosen.ID,
		Phase:  model.TaskPhaseConnecting,
		Steps:  initSteps,
	}
	m.mu.Unlock()

	chosen.Status = model.TaskStatusInProgress
	chosen.Phase = model.TaskPhaseConnecting
	chosen.LogFile = logBasename
	chosen.Steps = initSteps
	return chosen, taskCtx, logBasename
}

func (m *Manager) executeTask(taskCtx context.Context, task *model.Task, logBasename string) {
	defer func() {
		m.mu.Lock()
		if cancel, ok := m.activeCancels[task.ID]; ok {
			cancel()
			delete(m.activeCancels, task.ID)
		}
		delete(m.liveProgress, task.ID)
		m.mu.Unlock()
	}()

	m.emitTaskUpdate(context.Background(), task)
	if task.BulkJobID != nil {
		m.emitBulkUpdate(context.Background(), *task.BulkJobID)
	}
	m.emitStatsUpdate(context.Background(), task.DomainID)

	var (
		progMu          sync.Mutex
		lastDBAt        time.Time
		lastSSEAt       time.Time
		lastPhase       = task.Phase
		lastPct         = -1
		lastFolder      = ""
		lastFoldersDone = -1
	)

	onProgress := func(p model.TaskProgress) {
		p.TaskID = task.ID
		m.mu.Lock()
		cp := p
		cp.Steps = cloneSteps(p.Steps)
		m.liveProgress[task.ID] = &cp
		m.mu.Unlock()

		now := time.Now()
		progMu.Lock()
		phaseChanged := p.Phase != lastPhase
		pctChanged := p.Percent != lastPct
		folderChanged := p.CurrentFolder != lastFolder || p.FoldersDone != lastFoldersDone
		shouldPersist := phaseChanged || folderChanged || now.Sub(lastDBAt) >= dbProgressInterval
		shouldEmit := phaseChanged || folderChanged || pctChanged || now.Sub(lastSSEAt) >= sseProgressMinGap
		if shouldPersist {
			lastDBAt = now
		}
		if shouldEmit {
			lastSSEAt = now
		}
		lastPhase = p.Phase
		lastPct = p.Percent
		lastFolder = p.CurrentFolder
		lastFoldersDone = p.FoldersDone
		progMu.Unlock()

		if shouldPersist && taskCtx.Err() == nil {
			_ = m.store.UpdateTaskProgress(taskCtx, task.ID, p)
		}
		if shouldEmit {
			m.publish(SSEEvent{
				Type: "task_update",
				Data: p,
			})
		}
	}

	result := m.runner.Run(taskCtx, *task, logBasename, onProgress)

	if result.Status == model.TaskStatusCancelled {
		m.mu.RLock()
		customReason := m.cancelReasons[task.ID]
		m.mu.RUnlock()
		if customReason != "" {
			result.ErrorHint = customReason
		} else if result.ErrorHint == "" {
			result.ErrorHint = i18n.StepLabel(m.effectiveLang(), "cancelled")
		}
	}

	m.mu.Lock()
	delete(m.cancelReasons, task.ID)
	m.mu.Unlock()

	persistCtx, persistCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer persistCancel()

	if err := m.store.CompleteTaskWithCounts(
		persistCtx,
		task.ID,
		result.Status,
		result.Phase,
		result.MessagesCopied,
		result.CalendarEventsCopied,
		result.ContactsCopied,
		result.BytesTransferred,
		result.ErrorCategory,
		result.ErrorDetail,
		result.ErrorHint,
		result.Steps,
	); err != nil {
		logger.Log.Warnf("Failed to persist completion for task %d: %v", task.ID, err)
	}

	if updated, err := m.store.GetTask(persistCtx, task.ID); err == nil {
		m.emitTaskUpdate(persistCtx, updated)
	} else {
		m.publish(SSEEvent{
			Type: "task_update",
			Data: map[string]any{
				"id":                     task.ID,
				"task_id":                task.ID,
				"status":                 result.Status,
				"phase":                  result.Phase,
				"error_category":         result.ErrorCategory,
				"error_detail":           result.ErrorDetail,
				"error_hint":             result.ErrorHint,
				"messages_copied":        result.MessagesCopied,
				"calendar_events_copied": result.CalendarEventsCopied,
				"contacts_copied":        result.ContactsCopied,
				"steps":                  result.Steps,
			},
		})
	}

	if task.BulkJobID != nil {
		m.emitBulkUpdate(persistCtx, *task.BulkJobID)
	}
	m.emitStatsUpdate(persistCtx, task.DomainID)

	if notifier := m.getNotifier(); notifier != nil {
		if result.Status == model.TaskStatusDone || result.Status == model.TaskStatusError {
			taskCopy := *task
			resultCopy := result
			m.notifyWg.Add(1)
			go func() {
				defer m.notifyWg.Done()
				notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer notifyCancel()
				_ = notifier.NotifyTask(notifyCtx, &taskCopy, resultCopy)
			}()
		}
	}
}

func sanitizeTaskForEvent(t *model.Task) model.Task {
	cp := *t
	cp.SourcePassword = ""
	cp.DestinationPassword = ""
	cp.Steps = cloneSteps(t.Steps)
	return cp
}

func (m *Manager) emitTaskUpdate(_ context.Context, t *model.Task) {
	if t == nil {
		return
	}
	m.publish(SSEEvent{
		Type: "task_update",
		Data: sanitizeTaskForEvent(t),
	})
}

func (m *Manager) emitBulkUpdate(ctx context.Context, bulkJobID int64) {
	job, err := m.store.GetBulkJob(ctx, bulkJobID)
	if err != nil || job == nil {
		return
	}
	m.publish(SSEEvent{
		Type: "bulk_update",
		Data: job,
	})
}

func (m *Manager) emitStatsUpdate(ctx context.Context, domainID *int64) {
	stats, err := m.store.GetDashboardStats(ctx, domainID)
	if err != nil || stats == nil {
		return
	}
	m.publish(SSEEvent{
		Type: "stats_update",
		Data: map[string]any{
			"domain_id": domainID,
			"stats":     stats,
		},
	})
}
