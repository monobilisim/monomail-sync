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

func (r *ImapsyncRunner) runEWSToIMAP(ctx context.Context, task model.Task, safeLog string, onProgress func(model.TaskProgress)) SyncResult {
	lang := r.lang()
	logPath := filepath.Join(r.logDir(), safeLog)
	logFile, _ := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0640)
	var logMu sync.Mutex
	logf := func(format string, args ...any) {
		if logFile == nil {
			return
		}
		line := fmt.Sprintf("[%s] %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
		logMu.Lock()
		_, _ = logFile.WriteString(line)
		logMu.Unlock()
	}
	defer func() {
		if logFile != nil {
			_ = logFile.Close()
		}
	}()

	steps := NewInitialSteps(lang)
	steps = advanceStepsToPhase(steps, "connecting", "", time.Now().Unix())
	var (
		progMu sync.Mutex
		emitMu sync.Mutex
	)
	curProg := model.TaskProgress{
		TaskID: task.ID,
		Phase:  model.TaskPhaseConnecting,
		Steps:  cloneSteps(steps),
	}

	emit := func(p model.TaskProgress) {
		if onProgress == nil {
			return
		}
		p.Steps = cloneSteps(p.Steps)
		emitMu.Lock()
		onProgress(p)
		emitMu.Unlock()
	}

	fail := func(err error, output string, copied int, totalBytes int64) SyncResult {
		logf("ERROR: %v (%s)", err, output)
		cat, detail, hint := ClassifyErrorWithLang(output, err, lang)
		progMu.Lock()
		finalSteps := FinalizeSteps(curProg.Steps, model.TaskStatusError, detail, lang)
		curProg.Phase = model.TaskPhaseFailed
		curProg.Steps = finalSteps
		snap := curProg
		progMu.Unlock()
		emit(snap)
		return SyncResult{
			Status:           model.TaskStatusError,
			Phase:            model.TaskPhaseFailed,
			MessagesCopied:   copied,
			BytesTransferred: totalBytes,
			LogFile:          safeLog,
			ErrorCategory:    cat,
			ErrorDetail:      detail,
			ErrorHint:        hint,
			Steps:            finalSteps,
		}
	}

	cancelRes := func(copied int, totalBytes int64) SyncResult {
		detail := i18n.StepLabel(lang, "cancelled")
		logf("CANCELLED: %s", detail)
		progMu.Lock()
		finalSteps := FinalizeSteps(curProg.Steps, model.TaskStatusCancelled, detail, lang)
		curProg.Phase = model.TaskPhaseCancelled
		curProg.Steps = finalSteps
		snap := curProg
		progMu.Unlock()
		emit(snap)
		return SyncResult{
			Status:           model.TaskStatusCancelled,
			Phase:            model.TaskPhaseCancelled,
			MessagesCopied:   copied,
			BytesTransferred: totalBytes,
			LogFile:          safeLog,
			Steps:            finalSteps,
		}
	}

	emit(curProg)

	srcPort := task.SourcePort
	if srcPort <= 0 {
		srcPort = ews.DefaultPort
	}
	dstHost, dstPort, dstMode, err := resolveSideEndpoint(task.DestinationServer, task.DestinationPort, task.DestTLSMode)
	if err != nil {
		return fail(err, err.Error(), 0, 0)
	}

	ewsCli, err := ews.NewClient(ews.Config{
		Server:        strings.TrimSpace(task.SourceServer),
		Port:          srcPort,
		SkipTLSVerify: task.SourceSkipTLSVerify,
		Username:      task.SourceAccount,
		Password:      task.SourcePassword,
		Timeout:       90 * time.Second,
	})
	if err != nil {
		return fail(err, err.Error(), 0, 0)
	}
	defer ewsCli.Close()

	logf("EWS->IMAP native sync started: source=%s (%s) -> dest=%s:%d (%s, %s)",
		ewsCli.EndpointURL(), task.SourceAccount, dstHost, dstPort, dstMode, task.DestinationAccount)

	if err := ewsCli.ValidateCredentials(ctx); err != nil {
		if ctx.Err() != nil {
			return cancelRes(0, 0)
		}
		return fail(err, "Host1 EWS login failed: "+err.Error(), 0, 0)
	}
	logf("Host1 EWS authentication OK")

	dialDest := func() (*imapclient.Client, error) {
		return dialAndLoginIMAP(ctx, dstHost, dstPort, dstMode, task.DestSkipTLSVerify, task.DestinationAccount, task.DestinationPassword)
	}

	ctrlIMAP, err := dialDest()
	if err != nil {
		if ctx.Err() != nil {
			return cancelRes(0, 0)
		}
		return fail(err, "Host2 IMAP login failed: "+err.Error(), 0, 0)
	}
	defer func() {
		_ = ctrlIMAP.Logout()
		_ = ctrlIMAP.Terminate()
	}()
	logf("Host2 IMAP authentication OK")

	progMu.Lock()
	curProg.Phase = model.TaskPhaseScanning
	curProg.Steps = advanceStepsToPhase(curProg.Steps, "scanning", "", time.Now().Unix())
	scanSnap := curProg
	progMu.Unlock()
	emit(scanSnap)

	scanStart := time.Now()
	folders, err := ewsCli.ListMailFolders(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return cancelRes(0, 0)
		}
		return fail(err, "Host1 EWS ListMailFolders failed: "+err.Error(), 0, 0)
	}

	totalMsgs := 0
	for _, f := range folders {
		totalMsgs += f.TotalCount
	}
	logf("Scanned %d mail folders (%d total messages) in %s", len(folders), totalMsgs, time.Since(scanStart).Round(time.Millisecond))

	destFolders, destDelim, err := listIMAPFolders(ctrlIMAP)
	if err != nil {
		if ctx.Err() != nil {
			return cancelRes(0, 0)
		}
		return fail(err, "Host2 IMAP LIST failed: "+err.Error(), 0, 0)
	}

	progMu.Lock()
	curProg.FoldersTotal = len(folders)
	curProg.MsgsTotal = totalMsgs
	curProg.Phase = model.TaskPhaseSyncing
	curProg.Steps = advanceStepsToPhase(curProg.Steps, "syncing", "", time.Now().Unix())
	syncSnap := curProg
	progMu.Unlock()
	emit(syncSnap)

	var (
		msgsDoneAtomic    atomic.Int64
		msgsCopiedAtomic  atomic.Int64
		msgsSkippedAtomic atomic.Int64
		bytesCopiedAtomic atomic.Int64
		itemErrorsAtomic  atomic.Int64
		copyStartTime     = time.Now()
	)

	updateProgress := func(folderIdx int, folderName string) {
		done := int(msgsDoneAtomic.Load())
		copied := msgsCopiedAtomic.Load()
		totalBytes := bytesCopiedAtomic.Load()

		pct := 0
		if totalMsgs > 0 {
			pct = done * 100 / totalMsgs
			if pct > 99 {
				pct = 99
			}
		} else if len(folders) > 0 {
			pct = folderIdx * 100 / len(folders)
			if pct > 99 {
				pct = 99
			}
		}

		elapsed := time.Since(copyStartTime).Seconds()
		speedStr := ""
		etaSecs := 0
		if elapsed >= 0.5 && copied > 0 {
			rate := float64(copied) / elapsed
			speedStr = fmt.Sprintf("%.1f msgs/s", rate)
			remaining := totalMsgs - done
			if remaining > 0 && rate > 0.01 {
				etaSecs = int(float64(remaining) / rate)
			}
		}

		progMu.Lock()
		curProg.Phase = model.TaskPhaseSyncing
		curProg.Percent = pct
		curProg.CurrentFolder = folderName
		curProg.FoldersDone = folderIdx
		curProg.FoldersTotal = len(folders)
		curProg.MsgsDone = done
		curProg.MsgsTotal = totalMsgs
		curProg.Speed = speedStr
		curProg.BytesCopied = formatBytesHuman(totalBytes)
		curProg.EtaSeconds = etaSecs
		curProg.Steps = advanceStepsToPhase(curProg.Steps, "syncing", folderName, time.Now().Unix())
		snap := curProg
		snap.Steps = cloneSteps(curProg.Steps)
		progMu.Unlock()
		emit(snap)
	}

	for idx, folder := range folders {
		if ctx.Err() != nil {
			return cancelRes(int(msgsCopiedAtomic.Load()), bytesCopiedAtomic.Load())
		}

		destName := ensureDestFolder(ctrlIMAP, destFolders, destDelim, folder.IMAPPath, logf)
		updateProgress(idx, destName)

		if folder.TotalCount == 0 {
			logf("Folder %d/%d [%s]: 0 messages, skipping", idx+1, len(folders), destName)
			continue
		}

		existingIDs, err := fetchDestMessageIDs(ctrlIMAP, destName)
		if err != nil {
			// Reconnect control IMAP client once if it timed out during a previous large folder.
			_ = ctrlIMAP.Terminate()
			ctrlIMAP, err = dialDest()
			if err != nil {
				if ctx.Err() != nil {
					return cancelRes(int(msgsCopiedAtomic.Load()), bytesCopiedAtomic.Load())
				}
				return fail(err, "Host2 IMAP reconnect failed: "+err.Error(), int(msgsCopiedAtomic.Load()), bytesCopiedAtomic.Load())
			}
			existingIDs, err = fetchDestMessageIDs(ctrlIMAP, destName)
			if err != nil {
				if ctx.Err() != nil {
					return cancelRes(int(msgsCopiedAtomic.Load()), bytesCopiedAtomic.Load())
				}
				return fail(err, fmt.Sprintf("Host2 deduplication failed on [%s]: %v", destName, err), int(msgsCopiedAtomic.Load()), bytesCopiedAtomic.Load())
			}
		}

		srcItems, err := ewsCli.ListFolderItems(ctx, folder.ID)
		if err != nil {
			if ctx.Err() != nil {
				return cancelRes(int(msgsCopiedAtomic.Load()), bytesCopiedAtomic.Load())
			}
			return fail(err, fmt.Sprintf("Host1 EWS FindItem [%s] failed: %v", folder.IMAPPath, err), int(msgsCopiedAtomic.Load()), bytesCopiedAtomic.Load())
		}

		var toCopy []ews.ItemSummary
		skippedHere := 0
		for _, it := range srcItems {
			if it.MessageID != "" && existingIDs[it.MessageID] {
				skippedHere++
				msgsDoneAtomic.Add(1)
				msgsSkippedAtomic.Add(1)
				continue
			}
			toCopy = append(toCopy, it)
		}

		logf("Folder %d/%d [%s]: source=%d, existing=%d, skipped=%d, to_copy=%d",
			idx+1, len(folders), destName, len(srcItems), len(existingIDs), skippedHere, len(toCopy))

		if skippedHere > 0 {
			updateProgress(idx, destName)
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

		workerCount := ewsDefaultWorkers
		if len(batches) < workerCount {
			workerCount = len(batches)
		}

		folderCtx, cancelFolder := context.WithCancel(ctx)
		batchCh := make(chan []ews.ItemSummary, len(batches))
		for _, b := range batches {
			batchCh <- b
		}
		close(batchCh)

		var fatalMu sync.Mutex
		var fatalErr error
		setFatal := func(e error) {
			fatalMu.Lock()
			if fatalErr == nil {
				fatalErr = e
			}
			fatalMu.Unlock()
			cancelFolder()
		}

		var wg sync.WaitGroup
		for w := 0; w < workerCount; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				dstCli, dErr := dialDest()
				if dErr != nil {
					if folderCtx.Err() == nil {
						setFatal(fmt.Errorf("Host2 IMAP worker connect failed: %w", dErr))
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
						if errors.Is(fErr, ews.ErrAuthFailed) {
							setFatal(fErr)
							return
						}
						logf("WARN: EWS batch fetch error in [%s]: %v", destName, fErr)
						if itemErrorsAtomic.Add(int64(len(ids))) > ewsMaxItemErrors {
							setFatal(fmt.Errorf("too many EWS fetch errors: %w", fErr))
							return
						}
						msgsDoneAtomic.Add(int64(len(ids)))
						updateProgress(idx, destName)
						continue
					}

					for _, msg := range fetched {
						if folderCtx.Err() != nil {
							return
						}
						if msg.Err != nil || len(msg.RawMIME) == 0 {
							logf("WARN: skipping unreadable EWS item %s in [%s]: %v", msg.ID, destName, msg.Err)
							if itemErrorsAtomic.Add(1) > ewsMaxItemErrors {
								setFatal(fmt.Errorf("too many unreadable items: %v", msg.Err))
								return
							}
							msgsDoneAtomic.Add(1)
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
						if appendErr != nil {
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
							if strings.Contains(strings.ToUpper(appendErr.Error()), "OVERQUOTA") {
								setFatal(fmt.Errorf("Host2 OVERQUOTA: %w", appendErr))
								return
							}
							logf("WARN: IMAP APPEND failed in [%s] (%d bytes): %v", destName, len(msg.RawMIME), appendErr)
							if itemErrorsAtomic.Add(1) > ewsMaxItemErrors {
								setFatal(fmt.Errorf("too many IMAP APPEND errors: %w", appendErr))
								return
							}
							msgsDoneAtomic.Add(1)
							continue
						}

						msgsCopiedAtomic.Add(1)
						bytesCopiedAtomic.Add(int64(len(msg.RawMIME)))
						msgsDoneAtomic.Add(1)
					}
					updateProgress(idx, destName)
				}
			}()
		}
		wg.Wait()
		cancelFolder()

		if fatalErr != nil {
			if ctx.Err() != nil {
				return cancelRes(int(msgsCopiedAtomic.Load()), bytesCopiedAtomic.Load())
			}
			return fail(fatalErr, fatalErr.Error(), int(msgsCopiedAtomic.Load()), bytesCopiedAtomic.Load())
		}
	}

	copied := int(msgsCopiedAtomic.Load())
	skipped := int(msgsSkippedAtomic.Load())
	totalBytes := bytesCopiedAtomic.Load()
	itemErrs := int(itemErrorsAtomic.Load())

	progMu.Lock()
	curProg.Phase = model.TaskPhaseVerifying
	curProg.Steps = advanceStepsToPhase(curProg.Steps, "verifying", "", time.Now().Unix())
	verSnap := curProg
	progMu.Unlock()
	emit(verSnap)

	logf("Completed EWS->IMAP sync: copied=%d skipped=%d errors=%d bytes=%s elapsed=%s",
		copied, skipped, itemErrs, formatBytesHuman(totalBytes), time.Since(copyStartTime).Round(time.Second))

	if itemErrs > 0 {
		msg := fmt.Sprintf("EWS sync finished with %d failed messages (copied=%d, skipped=%d); inspect task log before retiring source mailbox", itemErrs, copied, skipped)
		return fail(errors.New(msg), msg, copied, totalBytes)
	}

	progMu.Lock()
	finalSteps := FinalizeSteps(curProg.Steps, model.TaskStatusDone, "", lang)
	curProg.Phase = model.TaskPhaseCompleted
	curProg.Percent = 100
	curProg.FoldersDone = len(folders)
	curProg.MsgsDone = totalMsgs
	curProg.BytesCopied = formatBytesHuman(totalBytes)
	curProg.EtaSeconds = 0
	curProg.Steps = finalSteps
	snap := curProg
	progMu.Unlock()
	emit(snap)

	return SyncResult{
		Status:           model.TaskStatusDone,
		Phase:            model.TaskPhaseCompleted,
		MessagesCopied:   copied,
		BytesTransferred: totalBytes,
		LogFile:          safeLog,
		Steps:            finalSteps,
	}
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
