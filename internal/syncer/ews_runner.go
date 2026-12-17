package syncer

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"imap-sync/internal/dav"
	"imap-sync/internal/ews"
	"imap-sync/internal/i18n"
	"imap-sync/internal/model"

	goimap "github.com/emersion/go-imap"
	imapclient "github.com/emersion/go-imap/client"
)

const (
	ewsDefaultWorkers  = 6
	ewsDefaultBatch    = 10
	ewsMaxBatchBytes   = 12 << 20
	ewsMaxItemErrors   = 50
	imapHeaderChunkLen = 2000
)

type ewsSyncSession struct {
	taskID         int64
	lang           string
	safeLog        string
	mailOnly       bool
	logFile        *os.File
	logMu          sync.Mutex
	progMu         sync.Mutex
	emitMu         sync.Mutex
	curProg        model.TaskProgress
	onProgress     func(model.TaskProgress)
	overallFolders int
	overallTotal   atomic.Int64
	overallDone    atomic.Int64
	overallCopied  atomic.Int64
	bytesCopied    atomic.Int64
	msgsCopied     atomic.Int64
	calCopied      atomic.Int64
	contactsCopied atomic.Int64
	copyStartTime  time.Time
}

func (s *ewsSyncSession) logf(format string, args ...any) {
	if s.logFile == nil {
		return
	}
	line := fmt.Sprintf("[%s] %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
	s.logMu.Lock()
	_, _ = s.logFile.WriteString(line)
	s.logMu.Unlock()
}

func (s *ewsSyncSession) mutateAndEmit(fn func()) {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	s.progMu.Lock()
	if fn != nil {
		fn()
	}
	snap := s.curProg
	snap.Steps = cloneSteps(s.curProg.Steps)
	s.progMu.Unlock()
	if s.onProgress != nil {
		s.onProgress(snap)
	}
}

func (s *ewsSyncSession) setPhase(phase model.TaskPhase, stepKey, detail string) {
	s.mutateAndEmit(func() {
		s.curProg.Phase = phase
		s.curProg.Steps = advanceStepsToPhase(s.curProg.Steps, stepKey, detail, time.Now().Unix())
	})
}

func (s *ewsSyncSession) markStepFailed(stepKey, detail string) {
	s.mutateAndEmit(func() {
		s.curProg.Steps = markStepFailed(s.curProg.Steps, stepKey, detail, time.Now().Unix())
	})
}

func (s *ewsSyncSession) markStepCompleted(stepKey, detail string) {
	s.mutateAndEmit(func() {
		s.curProg.Steps = markStepCompleted(s.curProg.Steps, stepKey, detail, time.Now().Unix())
	})
}

func (s *ewsSyncSession) updateProgress(stepKey, folderName string, foldersDone int) {
	s.mutateAndEmit(func() {
		done := int(s.overallDone.Load())
		total := int(s.overallTotal.Load())
		copied := s.overallCopied.Load()
		totalBytes := s.bytesCopied.Load()
		foldersTotal := s.overallFolders

		pct := 0
		if total > 0 {
			pct = done * 100 / total
			if pct > 99 {
				pct = 99
			}
		} else if foldersTotal > 0 {
			pct = foldersDone * 100 / foldersTotal
			if pct > 99 {
				pct = 99
			}
		}

		elapsed := time.Since(s.copyStartTime).Seconds()
		speedStr := ""
		etaSecs := 0
		if elapsed >= 0.5 && copied > 0 {
			rate := float64(copied) / elapsed
			unit := "items/s"
			if s.mailOnly {
				unit = "msgs/s"
			}
			speedStr = fmt.Sprintf("%.1f %s", rate, unit)
			remaining := total - done
			if remaining > 0 && rate > 0.01 {
				etaSecs = int(float64(remaining) / rate)
			}
		}

		if pct < s.curProg.Percent {
			pct = s.curProg.Percent
		}
		if foldersDone < s.curProg.FoldersDone {
			foldersDone = s.curProg.FoldersDone
		}
		if done < s.curProg.MsgsDone {
			done = s.curProg.MsgsDone
		}

		s.curProg.Phase = model.TaskPhaseSyncing
		s.curProg.Percent = pct
		s.curProg.CurrentFolder = folderName
		s.curProg.FoldersDone = foldersDone
		s.curProg.FoldersTotal = foldersTotal
		s.curProg.MsgsDone = done
		s.curProg.MsgsTotal = total
		s.curProg.Speed = speedStr
		s.curProg.BytesCopied = formatBytesHuman(totalBytes)
		s.curProg.EtaSeconds = etaSecs
		s.curProg.Steps = advanceStepsToPhase(s.curProg.Steps, stepKey, folderName, time.Now().Unix())
	})
}

func (s *ewsSyncSession) fail(err error, output string) SyncResult {
	s.logf("ERROR: %v (%s)", err, output)
	cat := classifyEWSSyncError(err, output, s.lang)
	_, detail, _ := ClassifyErrorWithLang(output, err, s.lang)
	return s.failWithCategory(cat, detail)
}

func (s *ewsSyncSession) failWithCategory(cat model.SyncErrorCategory, detail string) SyncResult {
	if cat == "" {
		cat = model.ErrorCategoryUnknown
	}
	hint := i18n.ErrorHint(s.lang, string(cat))
	var finalSteps []model.TaskStep
	s.mutateAndEmit(func() {
		if s.curProg.Percent >= 100 {
			s.curProg.Percent = 99
		}
		finalSteps = FinalizeSteps(s.curProg.Steps, model.TaskStatusError, detail, s.lang)
		s.curProg.Phase = model.TaskPhaseFailed
		s.curProg.Steps = finalSteps
	})
	return SyncResult{
		Status:               model.TaskStatusError,
		Phase:                model.TaskPhaseFailed,
		MessagesCopied:       int(s.msgsCopied.Load()),
		CalendarEventsCopied: int(s.calCopied.Load()),
		ContactsCopied:       int(s.contactsCopied.Load()),
		BytesTransferred:     s.bytesCopied.Load(),
		LogFile:              s.safeLog,
		ErrorCategory:        cat,
		ErrorDetail:          detail,
		ErrorHint:            hint,
		Steps:                finalSteps,
	}
}

func (s *ewsSyncSession) cancelRes() SyncResult {
	detail := i18n.StepLabel(s.lang, "cancelled")
	s.logf("CANCELLED: %s", detail)
	var finalSteps []model.TaskStep
	s.mutateAndEmit(func() {
		if s.curProg.Percent >= 100 {
			s.curProg.Percent = 99
		}
		finalSteps = FinalizeSteps(s.curProg.Steps, model.TaskStatusCancelled, detail, s.lang)
		s.curProg.Phase = model.TaskPhaseCancelled
		s.curProg.Steps = finalSteps
	})
	return SyncResult{
		Status:               model.TaskStatusCancelled,
		Phase:                model.TaskPhaseCancelled,
		MessagesCopied:       int(s.msgsCopied.Load()),
		CalendarEventsCopied: int(s.calCopied.Load()),
		ContactsCopied:       int(s.contactsCopied.Load()),
		BytesTransferred:     s.bytesCopied.Load(),
		LogFile:              s.safeLog,
		Steps:                finalSteps,
	}
}

func (r *ImapsyncRunner) runEWSMigration(ctx context.Context, task model.Task, safeLog string, onProgress func(model.TaskProgress)) SyncResult {
	lang := r.lang()
	logPath := filepath.Join(r.logDir(), safeLog)
	logFile, _ := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0640)
	defer func() {
		if logFile != nil {
			_ = logFile.Close()
		}
	}()

	steps := NewInitialStepsForScope(lang, task.SyncMail, task.SyncCalendar, task.SyncContacts)
	steps = advanceStepsToPhase(steps, "connecting", "", time.Now().Unix())
	sess := &ewsSyncSession{
		taskID:     task.ID,
		lang:       lang,
		safeLog:    safeLog,
		mailOnly:   task.SyncMail && !task.SyncCalendar && !task.SyncContacts,
		logFile:    logFile,
		onProgress: onProgress,
		curProg: model.TaskProgress{
			TaskID: task.ID,
			Phase:  model.TaskPhaseConnecting,
			Steps:  cloneSteps(steps),
		},
	}
	sess.mutateAndEmit(nil)

	srcPort := task.SourcePort
	if srcPort <= 0 {
		srcPort = ews.DefaultPort
	}
	ewsCli, err := ews.NewClient(ews.Config{
		Server:        strings.TrimSpace(task.SourceServer),
		Port:          srcPort,
		SkipTLSVerify: task.SourceSkipTLSVerify,
		Username:      task.SourceAccount,
		Password:      task.SourcePassword,
		Timeout:       90 * time.Second,
		RootCAs:       r.EWSRootCAs,
	})
	if err != nil {
		return sess.fail(err, err.Error())
	}
	defer ewsCli.Close()

	sess.logf("EWS migration started: source=%s (%s) scopes=[mail:%v calendar:%v contacts:%v] dest=%s",
		ewsCli.EndpointURL(), task.SourceAccount, task.SyncMail, task.SyncCalendar, task.SyncContacts, task.DestinationAccount)

	if err := ewsCli.ValidateCredentials(ctx); err != nil {
		if ctx.Err() != nil {
			return sess.cancelRes()
		}
		return sess.fail(err, "Host1 EWS login failed: "+err.Error())
	}
	sess.logf("Host1 EWS authentication OK")

	var (
		ctrlIMAP *imapclient.Client
		dialDest func() (*imapclient.Client, error)
	)
	if task.SyncMail {
		dstHost, dstPort, dstMode, err := resolveSideEndpoint(task.DestinationServer, task.DestinationPort, task.DestTLSMode)
		if err != nil {
			return sess.fail(err, err.Error())
		}
		dialDest = func() (*imapclient.Client, error) {
			return dialAndLoginIMAP(ctx, dstHost, dstPort, dstMode, task.DestSkipTLSVerify, task.DestinationAccount, task.DestinationPassword)
		}
		ctrlIMAP, err = dialDest()
		if err != nil {
			if ctx.Err() != nil {
				return sess.cancelRes()
			}
			return sess.fail(err, "Host2 IMAP login failed: "+err.Error())
		}
		defer func() {
			if ctrlIMAP != nil {
				_ = ctrlIMAP.Logout()
				_ = ctrlIMAP.Terminate()
			}
		}()
		sess.logf("Host2 IMAP authentication OK (%s:%d, %s)", dstHost, dstPort, dstMode)
	}

	var (
		davCli *dav.Client
		disc   *dav.DiscoveryResult
	)
	if task.SyncCalendar || task.SyncContacts {
		davCli, err = dav.NewClient(dav.Config{
			BaseURL:       strings.TrimSpace(task.DestDAVURL),
			DestServer:    strings.TrimSpace(task.DestinationServer),
			Username:      task.DestinationAccount,
			Password:      task.DestinationPassword,
			SkipTLSVerify: task.DestSkipTLSVerify,
			Timeout:       90 * time.Second,
			RootCAs:       r.DAVRootCAs,
		})
		if err != nil {
			return sess.fail(err, "Host2 DAV client init failed: "+err.Error())
		}
		defer davCli.Close()

		disc, err = davCli.Discover(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return sess.cancelRes()
			}
			return sess.fail(err, "Host2 DAV discovery failed: "+err.Error())
		}
		sess.logf("Host2 DAV discovery OK: base=%s calHome=%s abHome=%s zimbra=%v",
			davCli.BaseURL(), disc.CalendarHomeURL, disc.AddressBookHomeURL, disc.IsZimbra)
	}

	sess.setPhase(model.TaskPhaseScanning, "scanning", "")

	scanStart := time.Now()
	var (
		mailFolders    []ews.MailFolder
		destFolders    map[string]string
		destDelim      string
		mailScanErr    error
		calFolders     []ews.CalendarFolder
		calScanErr     error
		contactFolders []ews.ContactFolder
		contactScanErr error
	)

	if task.SyncMail {
		mailFolders, mailScanErr = ewsCli.ListMailFolders(ctx)
		if mailScanErr != nil {
			if ctx.Err() != nil {
				return sess.cancelRes()
			}
			if errors.Is(mailScanErr, ews.ErrAuthFailed) {
				return sess.fail(mailScanErr, "Host1 EWS ListMailFolders failed: "+mailScanErr.Error())
			}
			sess.logf("WARN: Host1 EWS ListMailFolders failed: %v", mailScanErr)
		} else {
			destFolders, destDelim, mailScanErr = listIMAPFolders(ctrlIMAP)
			if mailScanErr != nil {
				mailFolders = nil
				if ctx.Err() != nil {
					return sess.cancelRes()
				}
				if isAuthFatalError(mailScanErr, "", lang) {
					return sess.fail(mailScanErr, "Host2 IMAP LIST failed: "+mailScanErr.Error())
				}
				sess.logf("WARN: Host2 IMAP LIST failed: %v", mailScanErr)
			}
		}
	}

	if task.SyncCalendar {
		calFolders, calScanErr = ewsCli.ListCalendarFolders(ctx)
		if calScanErr != nil {
			if ctx.Err() != nil {
				return sess.cancelRes()
			}
			if errors.Is(calScanErr, ews.ErrAuthFailed) {
				return sess.fail(calScanErr, "Host1 EWS ListCalendarFolders failed: "+calScanErr.Error())
			}
			sess.logf("WARN: Host1 EWS ListCalendarFolders failed: %v", calScanErr)
		}
	}

	if task.SyncContacts {
		contactFolders, contactScanErr = ewsCli.ListContactFolders(ctx)
		if contactScanErr != nil {
			if ctx.Err() != nil {
				return sess.cancelRes()
			}
			if errors.Is(contactScanErr, ews.ErrAuthFailed) {
				return sess.fail(contactScanErr, "Host1 EWS ListContactFolders failed: "+contactScanErr.Error())
			}
			sess.logf("WARN: Host1 EWS ListContactFolders failed: %v", contactScanErr)
		}
	}

	totalItems := 0
	for _, f := range mailFolders {
		totalItems += f.TotalCount
	}
	for _, f := range calFolders {
		totalItems += f.TotalCount
	}
	for _, f := range contactFolders {
		totalItems += f.TotalCount
	}

	overallFolders := len(mailFolders) + len(calFolders) + len(contactFolders)
	sess.overallFolders = overallFolders
	sess.overallTotal.Store(int64(totalItems))
	sess.copyStartTime = time.Now()

	sess.logf("Scanned folders (mail=%d, calendar=%d, contacts=%d, items=%d) in %s",
		len(mailFolders), len(calFolders), len(contactFolders), totalItems, time.Since(scanStart).Round(time.Millisecond))

	sess.progMu.Lock()
	sess.curProg.FoldersTotal = overallFolders
	sess.curProg.MsgsTotal = totalItems
	sess.progMu.Unlock()

	var outcomes []stageOutcome
	foldersDoneBase := 0

	if task.SyncMail {
		sess.setPhase(model.TaskPhaseSyncing, "sync_mail", "")
		out := runEWSMailStage(ctx, sess, ewsCli, &ctrlIMAP, dialDest, mailFolders, destFolders, destDelim, mailScanErr, foldersDoneBase)
		if ctrlIMAP != nil {
			_ = ctrlIMAP.Logout()
			_ = ctrlIMAP.Terminate()
			ctrlIMAP = nil
		}
		if out.cancelled {
			return sess.cancelRes()
		}
		if out.aborted {
			return abortStage(sess, out)
		}
		if out.errCount > 0 {
			sess.markStepFailed("sync_mail", out.detail())
		} else {
			sess.markStepCompleted("sync_mail", "")
		}
		outcomes = append(outcomes, out)
		foldersDoneBase += len(mailFolders)
	}

	if task.SyncCalendar {
		sess.setPhase(model.TaskPhaseSyncing, "sync_calendar", "")
		out := runEWSCalendarStage(ctx, sess, ewsCli, davCli, disc.CalendarHomeURL, calFolders, calScanErr, foldersDoneBase)
		if out.cancelled {
			return sess.cancelRes()
		}
		if out.aborted {
			return abortStage(sess, out)
		}
		if out.errCount > 0 {
			sess.markStepFailed("sync_calendar", out.detail())
		} else {
			sess.markStepCompleted("sync_calendar", "")
		}
		outcomes = append(outcomes, out)
		foldersDoneBase += len(calFolders)
	}

	if task.SyncContacts {
		sess.setPhase(model.TaskPhaseSyncing, "sync_contacts", "")
		out := runEWSContactsStage(ctx, sess, ewsCli, davCli, disc.AddressBookHomeURL, contactFolders, contactScanErr, foldersDoneBase)
		if out.cancelled {
			return sess.cancelRes()
		}
		if out.aborted {
			return abortStage(sess, out)
		}
		if out.errCount > 0 {
			sess.markStepFailed("sync_contacts", out.detail())
		} else {
			sess.markStepCompleted("sync_contacts", "")
		}
		outcomes = append(outcomes, out)
		foldersDoneBase += len(contactFolders)
	}

	totalErrs := 0
	highestCat := model.SyncErrorCategory("")
	firstDetail := ""
	stageParts := make([]string, 0, len(outcomes))
	for _, o := range outcomes {
		stageParts = append(stageParts, fmt.Sprintf("%s: %d", o.name, o.errCount))
		if o.errCount > 0 {
			totalErrs += o.errCount
			if errorCategoryPriority(o.errCat) > errorCategoryPriority(highestCat) {
				highestCat = o.errCat
			}
			if firstDetail == "" {
				firstDetail = o.detail()
			}
		}
	}

	if totalErrs > 0 {
		summary := strings.Join(stageParts, ", ")
		if firstDetail != "" {
			summary = summary + "; " + firstDetail
		}
		summary = truncateDetail(summary)
		sess.logf("ERROR: migration finished with stage errors (%s)", summary)
		return sess.failWithCategory(highestCat, summary)
	}

	sess.setPhase(model.TaskPhaseVerifying, "verifying", "")

	totalBytes := sess.bytesCopied.Load()
	msgsCopied := int(sess.msgsCopied.Load())
	calCopied := int(sess.calCopied.Load())
	contactsCopied := int(sess.contactsCopied.Load())

	sess.logf("Completed EWS migration: messages=%d calendar=%d contacts=%d bytes=%s elapsed=%s",
		msgsCopied, calCopied, contactsCopied, formatBytesHuman(totalBytes), time.Since(sess.copyStartTime).Round(time.Second))

	var finalSteps []model.TaskStep
	sess.mutateAndEmit(func() {
		finalSteps = FinalizeSteps(sess.curProg.Steps, model.TaskStatusDone, "", lang)
		sess.curProg.Phase = model.TaskPhaseCompleted
		sess.curProg.Percent = 100
		sess.curProg.FoldersDone = overallFolders
		if sess.curProg.MsgsTotal > 0 && sess.curProg.MsgsDone < sess.curProg.MsgsTotal {
			sess.curProg.MsgsDone = sess.curProg.MsgsTotal
		}
		sess.curProg.BytesCopied = formatBytesHuman(totalBytes)
		sess.curProg.EtaSeconds = 0
		sess.curProg.Steps = finalSteps
	})

	return SyncResult{
		Status:               model.TaskStatusDone,
		Phase:                model.TaskPhaseCompleted,
		MessagesCopied:       msgsCopied,
		CalendarEventsCopied: calCopied,
		ContactsCopied:       contactsCopied,
		BytesTransferred:     totalBytes,
		LogFile:              safeLog,
		Steps:                finalSteps,
	}
}

func abortStage(sess *ewsSyncSession, out stageOutcome) SyncResult {
	sess.markStepFailed(out.key, out.fatalDetail())
	fErr := out.fatalErr
	fText := out.fatalText
	if fErr == nil && fText == "" {
		fErr = out.firstErr
		fText = out.firstText
	}
	return sess.fail(fErr, fText)
}

func runEWSMailStage(
	ctx context.Context,
	sess *ewsSyncSession,
	ewsCli *ews.Client,
	ctrlIMAPPtr **imapclient.Client,
	dialDest func() (*imapclient.Client, error),
	folders []ews.MailFolder,
	destFolders map[string]string,
	destDelim string,
	scanErr error,
	foldersDoneBase int,
) stageOutcome {
	out := stageOutcome{key: "sync_mail", name: "mail"}
	tracker := &stageErrTracker{lang: sess.lang, maxErrors: ewsMaxItemErrors}
	if scanErr != nil {
		tracker.record(scanErr, scanErr.Error(), 1)
		return tracker.toOutcome(out, 0)
	}

	ctrlIMAP := *ctrlIMAPPtr
	stageStartTime := time.Now()
	var (
		msgsCopiedAtomic  atomic.Int64
		msgsSkippedAtomic atomic.Int64
		bytesCopiedAtomic atomic.Int64
	)

	for idx, folder := range folders {
		if ctx.Err() != nil {
			out.cancelled = true
			out.copied = int(msgsCopiedAtomic.Load())
			return out
		}

		destName := ensureDestFolder(ctrlIMAP, destFolders, destDelim, folder.IMAPPath, sess.logf)
		sess.updateProgress("sync_mail", destName, foldersDoneBase+idx)

		if folder.TotalCount == 0 {
			sess.logf("Folder %d/%d [%s]: 0 messages, skipping", idx+1, len(folders), destName)
			continue
		}

		existingIDs, err := fetchDestMessageIDs(ctrlIMAP, destName)
		if err != nil {
			// Reconnect control IMAP client once if it timed out during a previous large folder.
			_ = ctrlIMAP.Terminate()
			ctrlIMAP, err = dialDest()
			*ctrlIMAPPtr = ctrlIMAP
			if err != nil {
				if ctx.Err() != nil {
					out.cancelled = true
					out.copied = int(msgsCopiedAtomic.Load())
					return out
				}
				tracker.record(err, "Host2 IMAP reconnect failed: "+err.Error(), 1)
				return tracker.toOutcome(out, int(msgsCopiedAtomic.Load()))
			}
			existingIDs, err = fetchDestMessageIDs(ctrlIMAP, destName)
			if err != nil {
				if ctx.Err() != nil {
					out.cancelled = true
					out.copied = int(msgsCopiedAtomic.Load())
					return out
				}
				tracker.record(err, fmt.Sprintf("Host2 deduplication failed on [%s]: %v", destName, err), 1)
				return tracker.toOutcome(out, int(msgsCopiedAtomic.Load()))
			}
		}

		srcItems, err := ewsCli.ListFolderItems(ctx, folder.ID)
		if err != nil {
			if ctx.Err() != nil {
				out.cancelled = true
				out.copied = int(msgsCopiedAtomic.Load())
				return out
			}
			tracker.record(err, fmt.Sprintf("Host1 EWS FindItem [%s] failed: %v", folder.IMAPPath, err), 1)
			return tracker.toOutcome(out, int(msgsCopiedAtomic.Load()))
		}

		if len(srcItems) > folder.TotalCount {
			sess.overallTotal.Add(int64(len(srcItems) - folder.TotalCount))
		}

		var toCopy []ews.ItemSummary
		skippedHere := 0
		for _, it := range srcItems {
			if it.MessageID != "" && existingIDs[it.MessageID] {
				skippedHere++
				msgsSkippedAtomic.Add(1)
				sess.overallDone.Add(1)
				continue
			}
			toCopy = append(toCopy, it)
		}

		sess.logf("Folder %d/%d [%s]: source=%d, existing=%d, skipped=%d, to_copy=%d",
			idx+1, len(folders), destName, len(srcItems), len(existingIDs), skippedHere, len(toCopy))

		if skippedHere > 0 {
			sess.updateProgress("sync_mail", destName, foldersDoneBase+idx)
		}
		if len(toCopy) == 0 {
			continue
		}

		// Cap each GetItem batch by both item count and estimated byte budget to avoid OOM on large attachments.
		var batches [][]ews.ItemSummary
		var curBatch []ews.ItemSummary
		var curBytes int64
		for _, it := range toCopy {
			estSize := it.Size
			if estSize < 0 {
				estSize = 0
			}
			if len(curBatch) > 0 && (len(curBatch) >= ewsDefaultBatch || curBytes+estSize > ewsMaxBatchBytes) {
				batches = append(batches, curBatch)
				curBatch = nil
				curBytes = 0
			}
			curBatch = append(curBatch, it)
			curBytes += estSize
		}
		if len(curBatch) > 0 {
			batches = append(batches, curBatch)
		}

		workerCount := min(ewsDefaultWorkers, len(batches))

		folderCtx, cancelFolder := context.WithCancel(ctx)
		batchCh := make(chan []ews.ItemSummary, len(batches))
		for _, b := range batches {
			batchCh <- b
		}
		close(batchCh)

		var wg sync.WaitGroup
		for w := 0; w < workerCount; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				dstCli, dErr := dialDest()
				if dErr != nil {
					if folderCtx.Err() == nil {
						sess.logf("WARN: Host2 IMAP worker connect failed: %v", dErr)
						tracker.record(dErr, fmt.Sprintf("Host2 IMAP worker connect failed: %v", dErr), 1)
						tracker.stopStage()
						cancelFolder()
					}
					return
				}
				defer func() {
					_ = dstCli.Logout()
					_ = dstCli.Terminate()
				}()

				for batch := range batchCh {
					if folderCtx.Err() != nil {
						return
					}
					ids := make([]string, len(batch))
					metaByID := make(map[string]ews.ItemSummary, len(batch))
					for i, it := range batch {
						ids[i] = it.ID
						metaByID[it.ID] = it
					}

					fetched, fErr := ewsCli.FetchMIMEBatch(folderCtx, ids)
					if fErr != nil {
						if folderCtx.Err() != nil {
							return
						}
						sess.logf("WARN: EWS batch fetch error in [%s]: %v", destName, fErr)
						sess.overallDone.Add(int64(len(ids)))
						exceeded := tracker.record(fErr, fmt.Sprintf("EWS fetch [%s]: %v", destName, fErr), int64(len(ids)))
						sess.updateProgress("sync_mail", destName, foldersDoneBase+idx)
						if exceeded {
							cancelFolder()
							return
						}
						continue
					}

					for _, msg := range fetched {
						if folderCtx.Err() != nil {
							return
						}
						if msg.Err != nil || len(msg.RawMIME) == 0 {
							itemErr := msg.Err
							if itemErr == nil {
								itemErr = errors.New("empty MIME payload")
							}
							sess.logf("WARN: skipping unreadable EWS item %s in [%s]: %v", msg.ID, destName, itemErr)
							sess.overallDone.Add(1)
							if tracker.record(itemErr, fmt.Sprintf("unreadable item [%s]: %v", destName, itemErr), 1) {
								cancelFolder()
								return
							}
							continue
						}

						var flags []string
						if msg.IsRead {
							flags = []string{goimap.SeenFlag}
						}
						ts := msg.ReceivedAt
						if ts.IsZero() {
							if meta, ok := metaByID[msg.ID]; ok && !meta.ReceivedAt.IsZero() {
								ts = meta.ReceivedAt
							} else {
								ts = time.Now()
							}
						}

						appendErr := dstCli.Append(destName, flags, ts, bytes.NewReader(msg.RawMIME))
						if appendErr != nil && !isMailboxStorageQuotaErr(appendErr) {
							// Reconnect once on broken pipe / idle timeout.
							_ = dstCli.Terminate()
							newCli, rErr := dialDest()
							if rErr == nil {
								dstCli = newCli
								appendErr = dstCli.Append(destName, flags, ts, bytes.NewReader(msg.RawMIME))
							}
						}
						if appendErr != nil {
							if folderCtx.Err() != nil {
								return
							}
							if isMailboxStorageQuotaErr(appendErr) {
								sess.logf("WARN: Host2 IMAP OVERQUOTA in [%s]: %v", destName, appendErr)
								tracker.record(appendErr, "Host2 OVERQUOTA: "+appendErr.Error(), 1)
								tracker.stopStage()
								cancelFolder()
								return
							}
							sess.logf("WARN: IMAP APPEND failed in [%s] (%d bytes): %v", destName, len(msg.RawMIME), appendErr)
							sess.overallDone.Add(1)
							if tracker.record(appendErr, fmt.Sprintf("IMAP APPEND [%s]: %v", destName, appendErr), 1) {
								cancelFolder()
								return
							}
							continue
						}

						msgsCopiedAtomic.Add(1)
						sess.msgsCopied.Add(1)
						sess.overallCopied.Add(1)
						bytesCopiedAtomic.Add(int64(len(msg.RawMIME)))
						sess.bytesCopied.Add(int64(len(msg.RawMIME)))
						sess.overallDone.Add(1)
					}
					sess.updateProgress("sync_mail", destName, foldersDoneBase+idx)
				}
			}()
		}
		wg.Wait()
		cancelFolder()

		if ctx.Err() != nil {
			out.cancelled = true
			out.copied = int(msgsCopiedAtomic.Load())
			return out
		}
		if tracker.isAborted() || tracker.isStageStopped() || tracker.exceeded() {
			return tracker.toOutcome(out, int(msgsCopiedAtomic.Load()))
		}
	}

	copied := int(msgsCopiedAtomic.Load())
	skipped := int(msgsSkippedAtomic.Load())
	totalBytes := bytesCopiedAtomic.Load()
	itemErrs := int(tracker.count.Load())

	sess.logf("Completed EWS->IMAP sync: copied=%d skipped=%d errors=%d bytes=%s elapsed=%s",
		copied, skipped, itemErrs, formatBytesHuman(totalBytes), time.Since(stageStartTime).Round(time.Second))

	return tracker.toOutcome(out, copied)
}

func isMailboxStorageQuotaErr(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return containsAny(lower,
		"overquota",
		"mailbox is full",
		"quota limit",
		"not enough disk quota",
		"exceeded storage",
		"insufficient storage",
	)
}

func dialAndLoginIMAP(ctx context.Context, host string, port int, mode model.TLSMode, skipVerify bool, user, pass string) (*imapclient.Client, error) {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}

	tlsCfg := &tls.Config{
		ServerName:         host,
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: skipVerify,
	}

	var c *imapclient.Client
	switch mode {
	case model.TLSModeTLS:
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
		c, err = imapclient.New(tlsConn)
	case model.TLSModeStartTLS:
		c, err = imapclient.New(rawConn)
		if err == nil && !c.IsTLS() {
			if stErr := c.StartTLS(tlsCfg); stErr != nil {
				_ = c.Terminate()
				return nil, stErr
			}
		}
	case model.TLSModeNone:
		c, err = imapclient.New(rawConn)
	default:
		_ = rawConn.Close()
		return nil, fmt.Errorf("unsupported destination tls mode: %s", mode)
	}
	if err != nil {
		_ = rawConn.Close()
		return nil, err
	}

	c.Timeout = 180 * time.Second
	if err := c.Login(user, pass); err != nil {
		_ = c.Terminate()
		return nil, err
	}
	return c, nil
}

func listIMAPFolders(c *imapclient.Client) (map[string]string, string, error) {
	ch := make(chan *goimap.MailboxInfo, 64)
	done := make(chan error, 1)
	go func() {
		done <- c.List("", "*", ch)
	}()
	existing := make(map[string]string)
	delim := "/"
	for mb := range ch {
		existing[strings.ToLower(mb.Name)] = mb.Name
		if mb.Delimiter != "" {
			delim = mb.Delimiter
		}
	}
	if err := <-done; err != nil {
		return nil, delim, err
	}
	return existing, delim, nil
}

func ensureDestFolder(c *imapclient.Client, existing map[string]string, delim, desired string, logf func(string, ...any)) string {
	if delim == "" {
		delim = "/"
	}
	parts := strings.Split(desired, "/")
	target := strings.Join(parts, delim)
	if actual, ok := existing[strings.ToLower(target)]; ok {
		return actual
	}
	cur := ""
	for _, seg := range parts {
		if delim != "/" {
			seg = strings.ReplaceAll(seg, delim, "-")
		}
		if cur == "" {
			cur = seg
		} else {
			cur = cur + delim + seg
		}
		if _, ok := existing[strings.ToLower(cur)]; ok {
			continue
		}
		if err := c.Create(cur); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "already exists") {
				logf("WARN: CREATE folder [%s]: %v", cur, err)
			}
		}
		existing[strings.ToLower(cur)] = cur
	}
	return cur
}

func fetchDestMessageIDs(c *imapclient.Client, folder string) (map[string]bool, error) {
	mbox, err := c.Select(folder, true)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool, mbox.Messages)
	if mbox.Messages == 0 {
		return ids, nil
	}

	section := &goimap.BodySectionName{
		BodyPartName: goimap.BodyPartName{
			Specifier: goimap.HeaderSpecifier,
			Fields:    []string{"MESSAGE-ID"},
		},
		Peek: true,
	}
	fetchItems := []goimap.FetchItem{section.FetchItem()}

	for start := uint32(1); start <= mbox.Messages; start += imapHeaderChunkLen {
		end := start + imapHeaderChunkLen - 1
		if end > mbox.Messages {
			end = mbox.Messages
		}
		seq := new(goimap.SeqSet)
		seq.AddRange(start, end)

		msgCh := make(chan *goimap.Message, 256)
		done := make(chan error, 1)
		go func() {
			done <- c.Fetch(seq, fetchItems, msgCh)
		}()

		for m := range msgCh {
			if m == nil {
				continue
			}
			lit := m.GetBody(section)
			if lit == nil {
				continue
			}
			if mid := parseMessageIDFromHeader(lit); mid != "" {
				ids[mid] = true
			}
		}
		if err := <-done; err != nil {
			return ids, err
		}
	}
	return ids, nil
}

func parseMessageIDFromHeader(r io.Reader) string {
	sc := bufio.NewScanner(io.LimitReader(r, 16384))
	var val strings.Builder
	capturing := false
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			break
		}
		if capturing {
			if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
				val.WriteString(strings.TrimSpace(line))
				continue
			}
			break
		}
		if len(line) >= 11 && strings.EqualFold(line[:11], "message-id:") {
			capturing = true
			val.WriteString(strings.TrimSpace(line[11:]))
		}
	}
	return ews.NormalizeMessageID(val.String())
}

func formatBytesHuman(b int64) string {
	const unit = 1024.0
	f := float64(b)
	switch {
	case f >= unit*unit*unit:
		return fmt.Sprintf("%.2f GiB", f/(unit*unit*unit))
	case f >= unit*unit:
		return fmt.Sprintf("%.2f MiB", f/(unit*unit))
	case f >= unit:
		return fmt.Sprintf("%.1f KiB", f/unit)
	default:
		return fmt.Sprintf("%d B", b)
	}
}
