package syncer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"imap-sync/internal/dav"
	"imap-sync/internal/ews"
	"imap-sync/internal/i18n"
	"imap-sync/internal/model"
)

const (
	davDefaultWorkers = 4
	davMaxItemErrors  = 50
	davCalendarBatch  = 10
	davContactBatch   = ews.DefaultContactBatchSize
)

type stageOutcome struct {
	key       string
	name      string
	copied    int
	errCount  int
	firstErr  error
	firstText string
	fatalErr  error
	fatalText string
	errCat    model.SyncErrorCategory
	aborted   bool
	cancelled bool
}

func (o stageOutcome) detail() string {
	if o.firstText != "" {
		return truncateDetail(o.firstText)
	}
	if o.firstErr != nil {
		return truncateDetail(o.firstErr.Error())
	}
	return ""
}

func (o stageOutcome) fatalDetail() string {
	if o.fatalText != "" {
		return truncateDetail(o.fatalText)
	}
	if o.fatalErr != nil {
		return truncateDetail(o.fatalErr.Error())
	}
	return o.detail()
}

type stageErrTracker struct {
	lang         string
	maxErrors    int64
	count        atomic.Int64
	stageStopped atomic.Bool
	mu           sync.Mutex
	firstErr     error
	firstText    string
	errCat       model.SyncErrorCategory
	aborted      bool
	fatalErr     error
	fatalText    string
}

func (t *stageErrTracker) errorLimit() int64 {
	if t.maxErrors > 0 {
		return t.maxErrors
	}
	return davMaxItemErrors
}

func (t *stageErrTracker) stopStage() {
	t.stageStopped.Store(true)
}

func (t *stageErrTracker) isStageStopped() bool {
	return t.stageStopped.Load()
}

func (t *stageErrTracker) exceeded() bool {
	return t.count.Load() > t.errorLimit()
}

func (t *stageErrTracker) record(err error, msg string, countDelta int64) bool {
	if err == nil && msg == "" {
		return false
	}
	if isAuthFatalError(err, msg, t.lang) {
		t.mu.Lock()
		t.aborted = true
		t.errCat = model.ErrorCategoryAuth
		if t.fatalErr == nil && t.fatalText == "" {
			t.fatalErr = err
			t.fatalText = msg
		}
		if t.firstErr == nil && t.firstText == "" {
			t.firstErr = err
			t.firstText = msg
		}
		t.mu.Unlock()
		return true
	}

	cat := classifyEWSSyncError(err, msg, t.lang)
	t.mu.Lock()
	if t.firstErr == nil && t.firstText == "" {
		t.firstErr = err
		t.firstText = msg
	}
	if errorCategoryPriority(cat) > errorCategoryPriority(t.errCat) {
		t.errCat = cat
	}
	t.mu.Unlock()

	if countDelta > 0 {
		return t.count.Add(countDelta) > t.errorLimit()
	}
	return false
}

func (t *stageErrTracker) isAborted() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.aborted
}

func (t *stageErrTracker) toOutcome(base stageOutcome, copied int) stageOutcome {
	t.mu.Lock()
	defer t.mu.Unlock()
	base.copied = copied
	base.errCount = int(t.count.Load())
	if base.errCount == 0 && (t.firstErr != nil || t.firstText != "" || t.aborted) {
		base.errCount = 1
	}
	base.firstErr = t.firstErr
	base.firstText = t.firstText
	base.fatalErr = t.fatalErr
	base.fatalText = t.fatalText
	base.errCat = t.errCat
	if base.errCat == "" && base.errCount > 0 {
		base.errCat = model.ErrorCategoryUnknown
	}
	base.aborted = t.aborted
	return base
}

func isAuthFatalError(err error, msg, lang string) bool {
	if err != nil {
		if errors.Is(err, ews.ErrAuthFailed) || errors.Is(err, dav.ErrAuthFailed) {
			return true
		}
		cat, _, _ := ClassifyErrorWithLang("", err, lang)
		return cat == model.ErrorCategoryAuth
	}
	if msg != "" {
		cat, _, _ := ClassifyErrorWithLang(msg, nil, lang)
		return cat == model.ErrorCategoryAuth
	}
	return false
}

func classifyEWSSyncError(err error, msg, lang string) model.SyncErrorCategory {
	if err != nil {
		switch {
		case errors.Is(err, ews.ErrAuthFailed), errors.Is(err, dav.ErrAuthFailed):
			return model.ErrorCategoryAuth
		case errors.Is(err, ews.ErrTLSFailed), errors.Is(err, dav.ErrTLSFailed):
			return model.ErrorCategoryTLS
		case errors.Is(err, ews.ErrConnectionFailed), errors.Is(err, dav.ErrConnectionFailed), errors.Is(err, ews.ErrServerBusy):
			return model.ErrorCategoryNetwork
		case errors.Is(err, dav.ErrForbidden):
			return model.ErrorCategorySystem
		}
		cat, _, _ := ClassifyErrorWithLang("", err, lang)
		if cat != model.ErrorCategoryUnknown {
			return cat
		}
	}
	if msg != "" {
		cat, _, _ := ClassifyErrorWithLang(msg, nil, lang)
		if err != nil && cat == model.ErrorCategoryAuth {
			return model.ErrorCategoryUnknown
		}
		return cat
	}
	return model.ErrorCategoryUnknown
}

func davCollectionName(displayName, path string, isDefault bool) string {
	if !isDefault {
		if strings.TrimSpace(path) != "" {
			return path
		}
		return displayName
	}
	if strings.TrimSpace(displayName) != "" {
		return displayName
	}
	return path
}

func errorCategoryPriority(cat model.SyncErrorCategory) int {
	switch cat {
	case model.ErrorCategoryAuth:
		return 6
	case model.ErrorCategoryQuota:
		return 5
	case model.ErrorCategoryTLS:
		return 4
	case model.ErrorCategoryNetwork:
		return 3
	case model.ErrorCategorySystem:
		return 2
	case model.ErrorCategoryUnknown:
		return 1
	default:
		return 0
	}
}

func formatStageFolderLabel(lang, kind, name string) string {
	clean := strings.TrimSpace(name)
	isTR := i18n.NormalizeLang(lang) == "tr"
	switch kind {
	case "calendar":
		if clean == "" {
			clean = "Calendar"
		}
		if isTR {
			return "[Takvim] " + clean
		}
		return "[Calendar] " + clean
	case "contacts":
		if clean == "" {
			clean = "Contacts"
		}
		if isTR {
			return "[Kişiler] " + clean
		}
		return "[Contacts] " + clean
	default:
		return clean
	}
}

func uidExists(existing map[string]struct{}, uid string) bool {
	if uid == "" || len(existing) == 0 {
		return false
	}
	if _, ok := existing[uid]; ok {
		return true
	}
	_, ok := existing[dav.ResourceHash(uid)]
	return ok
}

func chunkSlice[T any](items []T, size int) [][]T {
	if size <= 0 {
		size = 1
	}
	if len(items) == 0 {
		return nil
	}
	out := make([][]T, 0, (len(items)+size-1)/size)
	for start := 0; start < len(items); start += size {
		end := start + size
		if end > len(items) {
			end = len(items)
		}
		out = append(out, items[start:end])
	}
	return out
}

func runEWSCalendarStage(
	ctx context.Context,
	sess *ewsSyncSession,
	ewsCli *ews.Client,
	davCli *dav.Client,
	disc *dav.DiscoveryResult,
	folders []ews.CalendarFolder,
	scanErr error,
	foldersDoneBase int,
) stageOutcome {
	out := stageOutcome{key: "sync_calendar", name: "calendar"}
	tracker := &stageErrTracker{lang: sess.lang, maxErrors: davMaxItemErrors}

	if scanErr != nil {
		tracker.record(scanErr, "Host1 EWS ListCalendarFolders failed: "+scanErr.Error(), 1)
		return tracker.toOutcome(out, 0)
	}
	calHomeURL := ""
	isZimbra := false
	if disc != nil {
		calHomeURL = disc.CalendarHomeURL
		isZimbra = disc.IsZimbra
	}
	if strings.TrimSpace(calHomeURL) == "" {
		err := errors.New("CalDAV calendar-home-set URL not discovered")
		tracker.record(err, err.Error(), 1)
		return tracker.toOutcome(out, 0)
	}
	if isZimbra {
		sess.logf("Zimbra target detected: using REST calendar import to suppress meeting invite emails")
	}

	var (
		copiedAtomic  atomic.Int64
		skippedAtomic atomic.Int64
	)

	for idx, folder := range folders {
		if ctx.Err() != nil {
			out.cancelled = true
			out.copied = int(copiedAtomic.Load())
			return out
		}

		folderName := davCollectionName(folder.DisplayName, folder.Path, folder.IsDefault)
		label := formatStageFolderLabel(sess.lang, "calendar", folderName)
		sess.updateProgress("sync_calendar", label, foldersDoneBase+idx)

		srcItems, err := ewsCli.ListCalendarItems(ctx, folder.ID)
		if err != nil {
			if ctx.Err() != nil {
				out.cancelled = true
				out.copied = int(copiedAtomic.Load())
				return out
			}
			sess.logf("WARN: EWS ListCalendarItems [%s] failed: %v", folderName, err)
			if tracker.record(err, fmt.Sprintf("EWS ListCalendarItems [%s]: %v", folderName, err), 1) {
				return tracker.toOutcome(out, int(copiedAtomic.Load()))
			}
			continue
		}
		if len(srcItems) == 0 {
			sess.logf("Calendar [%s]: 0 events, skipping", folderName)
			continue
		}

		col, err := davCli.EnsureCalendar(ctx, calHomeURL, folderName, folder.IsDefault)
		if err != nil {
			if ctx.Err() != nil {
				out.cancelled = true
				out.copied = int(copiedAtomic.Load())
				return out
			}
			sess.logf("WARN: CalDAV EnsureCalendar [%s] failed: %v", folderName, err)
			if tracker.record(err, fmt.Sprintf("CalDAV EnsureCalendar [%s]: %v", folderName, err), 1) {
				return tracker.toOutcome(out, int(copiedAtomic.Load()))
			}
			continue
		}

		existingUIDs, err := davCli.ListCalendarUIDs(ctx, col.Href)
		if err != nil {
			if ctx.Err() != nil {
				out.cancelled = true
				out.copied = int(copiedAtomic.Load())
				return out
			}
			sess.logf("WARN: CalDAV ListCalendarUIDs [%s] failed: %v", folderName, err)
			if tracker.record(err, fmt.Sprintf("CalDAV ListCalendarUIDs [%s]: %v", folderName, err), 1) {
				return tracker.toOutcome(out, int(copiedAtomic.Load()))
			}
			continue
		}

		if len(srcItems) > folder.TotalCount {
			sess.overallTotal.Add(int64(len(srcItems) - folder.TotalCount))
		}

		var toCopy []ews.CalendarItemSummary
		skippedHere := 0
		for _, it := range srcItems {
			if uidExists(existingUIDs, it.UID) {
				skippedHere++
				skippedAtomic.Add(1)
				sess.overallDone.Add(1)
				continue
			}
			toCopy = append(toCopy, it)
		}

		sess.logf("Calendar [%s]: source=%d, existing=%d, skipped=%d, to_copy=%d",
			folderName, len(srcItems), len(existingUIDs), skippedHere, len(toCopy))

		if skippedHere > 0 {
			sess.updateProgress("sync_calendar", label, foldersDoneBase+idx)
		}
		if len(toCopy) == 0 {
			continue
		}

		zimbraCalPath := ""
		if isZimbra {
			zimbraCalPath = dav.ZimbraCollectionPath(calHomeURL, col.Href)
		}

		batches := chunkSlice(toCopy, davCalendarBatch)
		workerCount := min(davDefaultWorkers, len(batches))

		stageCtx, cancelStage := context.WithCancel(ctx)
		batchCh := make(chan []ews.CalendarItemSummary, len(batches))
		for _, b := range batches {
			batchCh <- b
		}
		close(batchCh)

		var wg sync.WaitGroup
		for w := 0; w < workerCount; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for batch := range batchCh {
					if stageCtx.Err() != nil {
						return
					}
					events, fErr := ewsCli.FetchCalendarICSBatch(stageCtx, batch)
					if fErr != nil {
						if stageCtx.Err() != nil {
							return
						}
						sess.logf("WARN: EWS calendar batch fetch error in [%s]: %v", folderName, fErr)
						sess.overallDone.Add(int64(len(batch)))
						exceeded := tracker.record(fErr, fmt.Sprintf("EWS FetchCalendarICSBatch [%s]: %v", folderName, fErr), int64(len(batch)))
						sess.updateProgress("sync_calendar", label, foldersDoneBase+idx)
						if exceeded {
							cancelStage()
							return
						}
						continue
					}

					for _, ev := range events {
						if stageCtx.Err() != nil {
							return
						}
						if ev.Err != nil || len(ev.RawICS) == 0 {
							itemErr := ev.Err
							if itemErr == nil {
								itemErr = errors.New("empty ICS payload")
							}
							sess.logf("WARN: skipping unreadable calendar event %q in [%s]: %v", ev.Subject, folderName, itemErr)
							sess.overallDone.Add(1)
							if tracker.record(itemErr, fmt.Sprintf("calendar event [%s]: %v", folderName, itemErr), 1) {
								cancelStage()
								return
							}
							continue
						}
						if uidExists(existingUIDs, ev.UID) {
							skippedAtomic.Add(1)
							sess.overallDone.Add(1)
							continue
						}

						var (
							created bool
							putErr  error
						)
						if isZimbra {
							putErr = davCli.PutCalendarEventZimbraREST(stageCtx, zimbraCalPath, ev.RawICS)
							if putErr == nil {
								created = true
							}
						} else {
							created, putErr = davCli.PutCalendarEvent(stageCtx, col.Href, ev.UID, ev.RawICS)
						}
						if putErr != nil {
							if stageCtx.Err() != nil {
								return
							}
							method := "CalDAV PUT"
							if isZimbra {
								method = "Zimbra REST POST"
							}
							sess.logf("WARN: %s failed for %q in [%s]: %v", method, ev.Subject, folderName, putErr)
							sess.overallDone.Add(1)
							if tracker.record(putErr, fmt.Sprintf("%s [%s]: %v", method, folderName, putErr), 1) {
								cancelStage()
								return
							}
							continue
						}
						if created {
							copiedAtomic.Add(1)
							sess.calCopied.Add(1)
							sess.overallCopied.Add(1)
							sess.bytesCopied.Add(int64(len(ev.RawICS)))
						} else {
							skippedAtomic.Add(1)
						}
						sess.overallDone.Add(1)
					}
					sess.updateProgress("sync_calendar", label, foldersDoneBase+idx)
				}
			}()
		}
		wg.Wait()
		cancelStage()

		if ctx.Err() != nil {
			out.cancelled = true
			out.copied = int(copiedAtomic.Load())
			return out
		}
		if tracker.isAborted() || tracker.isStageStopped() || tracker.exceeded() {
			return tracker.toOutcome(out, int(copiedAtomic.Load()))
		}
	}

	copied := int(copiedAtomic.Load())
	sess.logf("Completed EWS->CalDAV sync: copied=%d skipped=%d errors=%d",
		copied, skippedAtomic.Load(), tracker.count.Load())
	return tracker.toOutcome(out, copied)
}

func runEWSContactsStage(
	ctx context.Context,
	sess *ewsSyncSession,
	ewsCli *ews.Client,
	davCli *dav.Client,
	abHomeURL string,
	folders []ews.ContactFolder,
	scanErr error,
	foldersDoneBase int,
) stageOutcome {
	out := stageOutcome{key: "sync_contacts", name: "contacts"}
	tracker := &stageErrTracker{lang: sess.lang, maxErrors: davMaxItemErrors}

	if scanErr != nil {
		tracker.record(scanErr, "Host1 EWS ListContactFolders failed: "+scanErr.Error(), 1)
		return tracker.toOutcome(out, 0)
	}
	if strings.TrimSpace(abHomeURL) == "" {
		err := errors.New("CardDAV addressbook-home-set URL not discovered")
		tracker.record(err, err.Error(), 1)
		return tracker.toOutcome(out, 0)
	}

	var (
		copiedAtomic  atomic.Int64
		skippedAtomic atomic.Int64
	)

	for idx, folder := range folders {
		if ctx.Err() != nil {
			out.cancelled = true
			out.copied = int(copiedAtomic.Load())
			return out
		}

		folderName := davCollectionName(folder.DisplayName, folder.Path, folder.IsDefault)
		label := formatStageFolderLabel(sess.lang, "contacts", folderName)
		sess.updateProgress("sync_contacts", label, foldersDoneBase+idx)

		srcItems, err := ewsCli.ListContactItems(ctx, folder.ID)
		if err != nil {
			if ctx.Err() != nil {
				out.cancelled = true
				out.copied = int(copiedAtomic.Load())
				return out
			}
			sess.logf("WARN: EWS ListContactItems [%s] failed: %v", folderName, err)
			if tracker.record(err, fmt.Sprintf("EWS ListContactItems [%s]: %v", folderName, err), 1) {
				return tracker.toOutcome(out, int(copiedAtomic.Load()))
			}
			continue
		}
		if len(srcItems) == 0 {
			sess.logf("Contacts [%s]: 0 contacts, skipping", folderName)
			continue
		}

		col, err := davCli.EnsureAddressBook(ctx, abHomeURL, folderName, folder.IsDefault, folder.IsSuggested)
		if err != nil {
			if ctx.Err() != nil {
				out.cancelled = true
				out.copied = int(copiedAtomic.Load())
				return out
			}
			sess.logf("WARN: CardDAV EnsureAddressBook [%s] failed: %v", folderName, err)
			if tracker.record(err, fmt.Sprintf("CardDAV EnsureAddressBook [%s]: %v", folderName, err), 1) {
				return tracker.toOutcome(out, int(copiedAtomic.Load()))
			}
			continue
		}

		existingUIDs, err := davCli.ListContactUIDs(ctx, col.Href)
		if err != nil {
			if ctx.Err() != nil {
				out.cancelled = true
				out.copied = int(copiedAtomic.Load())
				return out
			}
			sess.logf("WARN: CardDAV ListContactUIDs [%s] failed: %v", folderName, err)
			if tracker.record(err, fmt.Sprintf("CardDAV ListContactUIDs [%s]: %v", folderName, err), 1) {
				return tracker.toOutcome(out, int(copiedAtomic.Load()))
			}
			continue
		}

		if len(srcItems) > folder.TotalCount {
			sess.overallTotal.Add(int64(len(srcItems) - folder.TotalCount))
		}

		var toCopy []ews.ContactItemSummary
		skippedHere := 0
		for _, it := range srcItems {
			if !it.IsDistList() && uidExists(existingUIDs, ews.DeterministicContactUID(it.ID)) {
				skippedHere++
				skippedAtomic.Add(1)
				sess.overallDone.Add(1)
				continue
			}
			toCopy = append(toCopy, it)
		}

		sess.logf("Contacts [%s]: source=%d, existing=%d, skipped=%d, to_copy=%d",
			folderName, len(srcItems), len(existingUIDs), skippedHere, len(toCopy))

		if skippedHere > 0 {
			sess.updateProgress("sync_contacts", label, foldersDoneBase+idx)
		}
		if len(toCopy) == 0 {
			continue
		}

		batches := chunkSlice(toCopy, davContactBatch)
		workerCount := min(davDefaultWorkers, len(batches))

		stageCtx, cancelStage := context.WithCancel(ctx)
		batchCh := make(chan []ews.ContactItemSummary, len(batches))
		for _, b := range batches {
			batchCh <- b
		}
		close(batchCh)

		var wg sync.WaitGroup
		for w := 0; w < workerCount; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for batch := range batchCh {
					if stageCtx.Err() != nil {
						return
					}
					cards, fErr := ewsCli.FetchContactsBatch(stageCtx, batch)
					if fErr != nil {
						if stageCtx.Err() != nil {
							return
						}
						sess.logf("WARN: EWS contacts batch fetch error in [%s]: %v", folderName, fErr)
						sess.overallDone.Add(int64(len(batch)))
						exceeded := tracker.record(fErr, fmt.Sprintf("EWS FetchContactsBatch [%s]: %v", folderName, fErr), int64(len(batch)))
						sess.updateProgress("sync_contacts", label, foldersDoneBase+idx)
						if exceeded {
							cancelStage()
							return
						}
						continue
					}

					for _, card := range cards {
						if stageCtx.Err() != nil {
							return
						}
						if card.Skipped {
							sess.logf("INFO: skipped contact %q in [%s]: %s", card.DisplayName, folderName, card.SkipReason)
							skippedAtomic.Add(1)
							sess.overallDone.Add(1)
							continue
						}
						if card.Err != nil || len(card.RawVCard) == 0 {
							itemErr := card.Err
							if itemErr == nil {
								itemErr = errors.New("empty vCard payload")
							}
							sess.logf("WARN: skipping unreadable contact %q in [%s]: %v", card.DisplayName, folderName, itemErr)
							sess.overallDone.Add(1)
							if tracker.record(itemErr, fmt.Sprintf("contact [%s]: %v", folderName, itemErr), 1) {
								cancelStage()
								return
							}
							continue
						}
						if card.PhotoWarn != "" {
							sess.logf("WARN: contact photo skipped for %q in [%s]: %s", card.DisplayName, folderName, card.PhotoWarn)
						}
						if uidExists(existingUIDs, card.UID) {
							skippedAtomic.Add(1)
							sess.overallDone.Add(1)
							continue
						}

						created, putErr := davCli.PutContact(stageCtx, col.Href, card.UID, card.RawVCard)
						if putErr != nil {
							if stageCtx.Err() != nil {
								return
							}
							sess.logf("WARN: CardDAV PUT failed for %q in [%s]: %v", card.DisplayName, folderName, putErr)
							sess.overallDone.Add(1)
							if tracker.record(putErr, fmt.Sprintf("CardDAV PUT [%s]: %v", folderName, putErr), 1) {
								cancelStage()
								return
							}
							continue
						}
						if created {
							copiedAtomic.Add(1)
							sess.contactsCopied.Add(1)
							sess.overallCopied.Add(1)
							sess.bytesCopied.Add(int64(len(card.RawVCard)))
						} else {
							skippedAtomic.Add(1)
						}
						sess.overallDone.Add(1)
					}
					sess.updateProgress("sync_contacts", label, foldersDoneBase+idx)
				}
			}()
		}
		wg.Wait()
		cancelStage()

		if ctx.Err() != nil {
			out.cancelled = true
			out.copied = int(copiedAtomic.Load())
			return out
		}
		if tracker.isAborted() || tracker.isStageStopped() || tracker.exceeded() {
			return tracker.toOutcome(out, int(copiedAtomic.Load()))
		}
	}

	copied := int(copiedAtomic.Load())
	sess.logf("Completed EWS->CardDAV sync: copied=%d skipped=%d errors=%d",
		copied, skippedAtomic.Load(), tracker.count.Load())
	return tracker.toOutcome(out, copied)
}
