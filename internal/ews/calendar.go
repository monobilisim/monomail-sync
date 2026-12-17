package ews

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

type CalendarFolder struct {
	ID          string
	ParentID    string
	DisplayName string
	Path        string
	TotalCount  int
	IsDefault   bool
}

type CalendarItemSummary struct {
	ID                    string
	UID                   string
	Subject               string
	CalendarItemType      string
	Size                  int64
	ModifiedOccurrenceIDs []string
}

type CalendarEvent struct {
	ID      string
	UID     string
	Subject string
	RawICS  []byte
	Err     error
}

func (c *Client) ListCalendarFolders(ctx context.Context) ([]CalendarFolder, error) {
	primaryCalID, deletedID, rootID, err := c.resolveCalendarDistinguishedFolders(ctx)
	if err != nil {
		return nil, err
	}

	type rawCalFolder struct {
		folder    xmlMailFolder
		isCalElem bool
	}

	var allRaw []rawCalFolder
	parentOf := make(map[string]string)
	offset := 0
	for {
		body := soapEnvelope(fmt.Sprintf(`<m:FindFolder Traversal="Deep">
  <m:FolderShape>
    <t:BaseShape>IdOnly</t:BaseShape>
    <t:AdditionalProperties>
      <t:FieldURI FieldURI="folder:DisplayName"/>
      <t:FieldURI FieldURI="folder:ParentFolderId"/>
      <t:FieldURI FieldURI="folder:TotalCount"/>
      <t:FieldURI FieldURI="folder:FolderClass"/>
    </t:AdditionalProperties>
  </m:FolderShape>
  <m:IndexedPageFolderView MaxEntriesReturned="%d" Offset="%d" BasePoint="Beginning"/>
  <m:ParentFolderIds><t:DistinguishedFolderId Id="msgfolderroot"/></m:ParentFolderIds>
</m:FindFolder>`, FindFolderPageSize, offset))

		raw, err := c.doSOAP(ctx, body)
		if err != nil {
			return nil, err
		}
		var env calFindFolderEnvelope
		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("parse FindFolder: %w", err)
		}
		if len(env.Body.Response.Messages.Items) == 0 {
			break
		}
		msg := env.Body.Response.Messages.Items[0]
		if msg.ResponseClass != "Success" {
			return nil, fmt.Errorf("FindFolder failed: %s %s", msg.ResponseCode, msg.MessageText)
		}
		for _, f := range msg.RootFolder.Folders.Folders {
			if f.FolderID.ID != "" {
				parentOf[f.FolderID.ID] = f.ParentFolderID.ID
			}
			allRaw = append(allRaw, rawCalFolder{folder: f, isCalElem: false})
		}
		for _, f := range msg.RootFolder.Folders.CalendarFolders {
			if f.FolderID.ID != "" {
				parentOf[f.FolderID.ID] = f.ParentFolderID.ID
			}
			allRaw = append(allRaw, rawCalFolder{folder: f, isCalElem: true})
		}
		if strings.EqualFold(msg.RootFolder.IncludesLastItemInRange, "true") || msg.RootFolder.IndexedPagingOffset <= offset {
			break
		}
		offset = msg.RootFolder.IndexedPagingOffset
	}

	isUnderDeleted := func(id string) bool {
		if deletedID == "" {
			return false
		}
		cur := id
		for depth := 0; depth < 32 && cur != ""; depth++ {
			if cur == deletedID {
				return true
			}
			if cur == rootID {
				return false
			}
			cur = parentOf[cur]
		}
		return false
	}

	var candidates []CalendarFolder
	byID := make(map[string]CalendarFolder)
	for _, entry := range allRaw {
		f := entry.folder
		if f.FolderID.ID == "" {
			continue
		}
		fc := strings.TrimSpace(f.FolderClass)
		upperFC := strings.ToUpper(fc)
		isAppointment := upperFC == "IPF.APPOINTMENT" || strings.HasPrefix(upperFC, "IPF.APPOINTMENT.")
		if fc != "" && !isAppointment {
			continue
		}
		if fc == "" && !entry.isCalElem && f.FolderID.ID != primaryCalID {
			continue
		}
		if isUnderDeleted(f.FolderID.ID) {
			continue
		}
		name := strings.TrimSpace(f.DisplayName)
		if isExcludedCalendarFolder(fc, name) && f.FolderID.ID != primaryCalID {
			continue
		}
		cf := CalendarFolder{
			ID:          f.FolderID.ID,
			ParentID:    f.ParentFolderID.ID,
			DisplayName: name,
			TotalCount:  f.TotalCount,
			IsDefault:   primaryCalID != "" && f.FolderID.ID == primaryCalID,
		}
		candidates = append(candidates, cf)
		byID[cf.ID] = cf
	}

	var resolvePath func(id string, depth int) string
	resolvePath = func(id string, depth int) string {
		if depth > 20 || id == "" || id == rootID || id == primaryCalID {
			return ""
		}
		cf, ok := byID[id]
		if !ok {
			return ""
		}
		seg := sanitizeFolderSegment(cf.DisplayName)
		if seg == "" {
			return ""
		}
		parentPath := resolvePath(cf.ParentID, depth+1)
		if parentPath == "" {
			return seg
		}
		return parentPath + "/" + seg
	}

	// Process default calendar first so sub-calendars cannot claim the "Calendar" path.
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].IsDefault && !candidates[j].IsDefault
	})

	out := make([]CalendarFolder, 0, len(candidates))
	seenPaths := make(map[string]bool, len(candidates))
	for _, cf := range candidates {
		var p string
		if cf.IsDefault {
			p = "Calendar"
		} else {
			p = resolvePath(cf.ID, 0)
		}
		if p == "" {
			continue
		}
		basePath := p
		for suffix := 2; seenPaths[strings.ToLower(p)]; suffix++ {
			p = fmt.Sprintf("%s (%d)", basePath, suffix)
		}
		seenPaths[strings.ToLower(p)] = true
		cf.Path = p
		out = append(out, cf)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDefault != out[j].IsDefault {
			return out[i].IsDefault
		}
		return out[i].Path < out[j].Path
	})

	return out, nil
}

func (c *Client) resolveCalendarDistinguishedFolders(ctx context.Context) (primaryCalID, deletedID, rootID string, err error) {
	dist := []string{"calendar", "deleteditems", "msgfolderroot"}
	var idXML strings.Builder
	for _, d := range dist {
		idXML.WriteString(`<t:DistinguishedFolderId Id="`)
		idXML.WriteString(d)
		idXML.WriteString(`"/>`)
	}
	body := soapEnvelope(`<m:GetFolder>
  <m:FolderShape><t:BaseShape>IdOnly</t:BaseShape></m:FolderShape>
  <m:FolderIds>` + idXML.String() + `</m:FolderIds>
</m:GetFolder>`)

	raw, err := c.doSOAP(ctx, body)
	if err != nil {
		return "", "", "", err
	}
	var env calGetFolderEnvelope
	if err := xml.Unmarshal(raw, &env); err != nil {
		return "", "", "", fmt.Errorf("parse GetFolder: %w", err)
	}

	for i, msg := range env.Body.Response.Messages.Items {
		if i >= len(dist) || msg.ResponseClass != "Success" {
			continue
		}
		folders := msg.Folders.AllFolders()
		if len(folders) == 0 {
			continue
		}
		fid := folders[0].FolderID.ID
		switch dist[i] {
		case "calendar":
			primaryCalID = fid
		case "deleteditems":
			deletedID = fid
		case "msgfolderroot":
			rootID = fid
		}
	}
	return primaryCalID, deletedID, rootID, nil
}

func isExcludedCalendarFolder(folderClass, displayName string) bool {
	upperFC := strings.ToUpper(strings.TrimSpace(folderClass))
	if upperFC == "IPF.APPOINTMENT.BIRTHDAY" || strings.HasPrefix(upperFC, "IPF.APPOINTMENT.BIRTHDAY.") {
		return true
	}
	lowerName := strings.ToLower(strings.TrimSpace(displayName))
	return lowerName == "birthdays" || lowerName == "united states holidays"
}

func (c *Client) ListCalendarItems(ctx context.Context, folderID string) ([]CalendarItemSummary, error) {
	if strings.TrimSpace(folderID) == "" {
		return nil, fmt.Errorf("%w: folder id is required", ErrInvalidInput)
	}
	escapedID := xmlEscape(folderID)
	var items []CalendarItemSummary
	offset := 0

	for {
		body := soapEnvelope(fmt.Sprintf(`<m:FindItem Traversal="Shallow">
  <m:ItemShape>
    <t:BaseShape>IdOnly</t:BaseShape>
    <t:AdditionalProperties>
      <t:FieldURI FieldURI="calendar:UID"/>
      <t:FieldURI FieldURI="item:Subject"/>
      <t:FieldURI FieldURI="item:Size"/>
      <t:FieldURI FieldURI="calendar:CalendarItemType"/>
      <t:FieldURI FieldURI="calendar:ModifiedOccurrences"/>
    </t:AdditionalProperties>
  </m:ItemShape>
  <m:IndexedPageItemView MaxEntriesReturned="%d" Offset="%d" BasePoint="Beginning"/>
  <m:ParentFolderIds><t:FolderId Id="%s"/></m:ParentFolderIds>
</m:FindItem>`, FindItemPageSize, offset, escapedID))

		raw, err := c.doSOAP(ctx, body)
		if err != nil {
			return nil, err
		}
		var env calFindItemEnvelope
		if err := xml.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("parse FindItem: %w", err)
		}
		if len(env.Body.Response.Messages.Items) == 0 {
			break
		}
		msg := env.Body.Response.Messages.Items[0]
		if msg.ResponseClass != "Success" {
			return nil, fmt.Errorf("FindItem failed: %s %s", msg.ResponseCode, msg.MessageText)
		}

		for _, it := range msg.RootFolder.Items.AllItems() {
			if it.ItemID.ID == "" {
				continue
			}
			items = append(items, CalendarItemSummary{
				ID:                    it.ItemID.ID,
				UID:                   strings.TrimSpace(it.UID),
				Subject:               strings.TrimSpace(it.Subject),
				CalendarItemType:      strings.TrimSpace(it.CalendarItemType),
				Size:                  it.Size,
				ModifiedOccurrenceIDs: collectModifiedOccurrenceIDs(nil, it.ModifiedOccurrences),
			})
		}

		if strings.EqualFold(msg.RootFolder.IncludesLastItemInRange, "true") || msg.RootFolder.IndexedPagingOffset <= offset {
			break
		}
		offset = msg.RootFolder.IndexedPagingOffset
	}

	return items, nil
}

type fetchedCalendarRaw struct {
	item     xmlCalendarItem
	rawICS   []byte
	fallback bool
	err      error
}

func (c *Client) FetchCalendarICSBatch(ctx context.Context, items []CalendarItemSummary) ([]CalendarEvent, error) {
	if len(items) == 0 {
		return nil, nil
	}

	masters := make([]fetchedCalendarRaw, len(items))
	for start := 0; start < len(items); start += DefaultMIMEBatchSize {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		end := start + DefaultMIMEBatchSize
		if end > len(items) {
			end = len(items)
		}
		chunk := items[start:end]
		chunkIDs := make([]string, len(chunk))
		for i, it := range chunk {
			chunkIDs[i] = it.ID
		}
		fetched, err := c.fetchCalendarBatchWithFallback(ctx, chunkIDs, false)
		if err != nil {
			return nil, err
		}
		copy(masters[start:end], fetched)
	}

	occIDsByIndex := make([][]string, len(items))
	var uniqueOccIDs []string
	seenOcc := make(map[string]bool)
	for i, summary := range items {
		if masters[i].err != nil {
			continue
		}
		mergedIDs := collectModifiedOccurrenceIDs(summary.ModifiedOccurrenceIDs, masters[i].item.ModifiedOccurrences)
		occIDsByIndex[i] = mergedIDs
		for _, occID := range mergedIDs {
			if !seenOcc[occID] {
				seenOcc[occID] = true
				uniqueOccIDs = append(uniqueOccIDs, occID)
			}
		}
	}

	occResults := make(map[string]fetchedCalendarRaw, len(uniqueOccIDs))
	for start := 0; start < len(uniqueOccIDs); start += DefaultMIMEBatchSize {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		end := start + DefaultMIMEBatchSize
		if end > len(uniqueOccIDs) {
			end = len(uniqueOccIDs)
		}
		chunkIDs := uniqueOccIDs[start:end]
		fetched, err := c.fetchCalendarBatchWithFallback(ctx, chunkIDs, true)
		if err != nil {
			if errors.Is(err, ErrAuthFailed) || ctx.Err() != nil {
				return nil, err
			}
			for _, id := range chunkIDs {
				occResults[id] = fetchedCalendarRaw{err: err}
			}
			continue
		}
		for i, id := range chunkIDs {
			if i < len(fetched) {
				occResults[id] = fetched[i]
			} else {
				occResults[id] = fetchedCalendarRaw{err: errors.New("missing GetItem response for modified occurrence")}
			}
		}
	}

	out := make([]CalendarEvent, len(items))
	for i, summary := range items {
		evID := summary.ID
		if masters[i].item.ItemID.ID != "" {
			evID = masters[i].item.ItemID.ID
		}
		subj := strings.TrimSpace(masters[i].item.Subject)
		if subj == "" {
			subj = summary.Subject
		}
		fallbackUID := strings.TrimSpace(masters[i].item.UID)
		if fallbackUID == "" {
			fallbackUID = strings.TrimSpace(summary.UID)
		}
		if fallbackUID == "" {
			fallbackUID = deterministicCalendarUID(evID)
		}

		ev := CalendarEvent{
			ID:      evID,
			UID:     fallbackUID,
			Subject: subj,
		}
		if masters[i].err != nil {
			ev.Err = masters[i].err
			out[i] = ev
			continue
		}

		masterICS := masters[i].rawICS
		if masters[i].fallback {
			masterICS = buildFallbackICS(masters[i].item, fallbackUID)
		}

		if len(occIDsByIndex[i]) > 0 {
			exceptions := make([][]byte, 0, len(occIDsByIndex[i]))
			var excErr error
			for _, occID := range occIDsByIndex[i] {
				res, ok := occResults[occID]
				if !ok || res.err != nil {
					cause := errors.New("missing modified occurrence")
					if ok && res.err != nil {
						cause = res.err
					}
					excErr = fmt.Errorf("fetch modified occurrence %s: %w", occID, cause)
					break
				}
				excICS := res.rawICS
				if res.fallback {
					excICS = buildFallbackICS(res.item, fallbackUID)
				}
				exceptions = append(exceptions, excICS)
			}
			if excErr != nil {
				ev.Err = excErr
				out[i] = ev
				continue
			}
			merged, err := MergeModifiedOccurrencesICS(masterICS, exceptions)
			if err != nil {
				ev.Err = fmt.Errorf("merge modified occurrences: %w", err)
				out[i] = ev
				continue
			}
			masterICS = merged
		}

		normalized, finalUID, err := NormalizeICSForCalDAV(masterICS, fallbackUID)
		if err != nil {
			ev.Err = err
			out[i] = ev
			continue
		}
		ev.RawICS = normalized
		ev.UID = finalUID
		out[i] = ev
	}

	return out, nil
}

func (c *Client) fetchCalendarBatchWithFallback(ctx context.Context, itemIDs []string, includeOriginalStart bool) ([]fetchedCalendarRaw, error) {
	res, err := c.fetchCalendarBatchOnce(ctx, itemIDs, includeOriginalStart)
	if err == nil {
		return res, nil
	}
	if len(itemIDs) == 1 || ctx.Err() != nil || errors.Is(err, ErrAuthFailed) {
		return nil, err
	}

	out := make([]fetchedCalendarRaw, len(itemIDs))
	for i, id := range itemIDs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		single, sErr := c.fetchCalendarBatchOnce(ctx, []string{id}, includeOriginalStart)
		if sErr != nil {
			if ctx.Err() != nil || errors.Is(sErr, ErrAuthFailed) {
				return nil, sErr
			}
			out[i] = fetchedCalendarRaw{err: sErr}
			continue
		}
		if len(single) > 0 {
			out[i] = single[0]
		} else {
			out[i] = fetchedCalendarRaw{err: errors.New("empty GetItem response")}
		}
	}
	return out, nil
}

func (c *Client) fetchCalendarBatchOnce(ctx context.Context, itemIDs []string, includeOriginalStart bool) ([]fetchedCalendarRaw, error) {
	var idBuf strings.Builder
	for _, id := range itemIDs {
		idBuf.WriteString(`<t:ItemId Id="`)
		idBuf.WriteString(xmlEscape(id))
		idBuf.WriteString(`"/>`)
	}

	extraProp := ""
	if includeOriginalStart {
		extraProp = `<t:FieldURI FieldURI="calendar:OriginalStart"/>`
	}

	body := soapEnvelope(`<m:GetItem>
  <m:ItemShape>
    <t:BaseShape>IdOnly</t:BaseShape>
    <t:IncludeMimeContent>true</t:IncludeMimeContent>
    <t:BodyType>Text</t:BodyType>
    <t:AdditionalProperties>
      <t:FieldURI FieldURI="item:Subject"/>
      <t:FieldURI FieldURI="calendar:Start"/>
      <t:FieldURI FieldURI="calendar:End"/>
      <t:FieldURI FieldURI="calendar:IsAllDayEvent"/>
      <t:FieldURI FieldURI="calendar:Location"/>
      <t:FieldURI FieldURI="item:Body"/>
      <t:FieldURI FieldURI="calendar:UID"/>
      <t:FieldURI FieldURI="calendar:LegacyFreeBusyStatus"/>
      <t:FieldURI FieldURI="calendar:ReminderMinutesBeforeStart"/>
      <t:FieldURI FieldURI="item:Sensitivity"/>
      <t:FieldURI FieldURI="calendar:Recurrence"/>
      <t:FieldURI FieldURI="calendar:ModifiedOccurrences"/>` + extraProp + `
    </t:AdditionalProperties>
  </m:ItemShape>
  <m:ItemIds>` + idBuf.String() + `</m:ItemIds>
</m:GetItem>`)

	raw, err := c.doSOAP(ctx, body)
	if err != nil {
		return nil, err
	}
	var env calGetItemEnvelope
	if err := xml.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parse GetItem: %w", err)
	}

	out := make([]fetchedCalendarRaw, len(itemIDs))
	for i := range itemIDs {
		if i >= len(env.Body.Response.Messages.Items) {
			out[i] = fetchedCalendarRaw{err: errors.New("missing GetItem response message")}
			continue
		}
		msg := env.Body.Response.Messages.Items[i]
		if msg.ResponseClass != "Success" {
			out[i] = fetchedCalendarRaw{err: fmt.Errorf("ews GetItem %s: %s", msg.ResponseCode, msg.MessageText)}
			continue
		}
		all := msg.Items.AllItems()
		if len(all) == 0 {
			out[i] = fetchedCalendarRaw{err: errors.New("empty GetItem payload")}
			continue
		}
		it := all[0]
		mimeTrimmed := strings.TrimSpace(it.MimeContent)
		if mimeTrimmed == "" {
			out[i] = fetchedCalendarRaw{item: it, fallback: true}
			continue
		}
		decoded, decErr := base64.StdEncoding.DecodeString(mimeTrimmed)
		if decErr != nil {
			out[i] = fetchedCalendarRaw{item: it, err: fmt.Errorf("decode mime: %w", decErr)}
			continue
		}
		if !bytes.Contains(bytes.ToUpper(decoded), []byte("BEGIN:VCALENDAR")) {
			out[i] = fetchedCalendarRaw{item: it, fallback: true}
			continue
		}
		out[i] = fetchedCalendarRaw{item: it, rawICS: decoded}
	}
	return out, nil
}

func collectModifiedOccurrenceIDs(existing []string, xmlOcc xmlModifiedOccurrences) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, id := range existing {
		add(id)
	}
	for _, occ := range xmlOcc.Occurrences {
		add(occ.ItemID.ID)
	}
	return out
}

func deterministicCalendarUID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return fmt.Sprintf("ews-cal-%x@monomail-sync", sum[:12])
}

func NormalizeICSForCalDAV(raw []byte, fallbackUID string) ([]byte, string, error) {
	lines := unfoldICSLines(raw)
	if len(lines) == 0 {
		return nil, "", errors.New("empty ICS payload")
	}

	hasBeginCal := false
	hasEndCal := false
	for _, line := range lines {
		if strings.EqualFold(strings.TrimSpace(line), "BEGIN:VCALENDAR") {
			hasBeginCal = true
		} else if strings.EqualFold(strings.TrimSpace(line), "END:VCALENDAR") {
			hasEndCal = true
		}
	}
	if !hasBeginCal || !hasEndCal {
		return nil, "", errors.New("invalid ICS: missing BEGIN:VCALENDAR or END:VCALENDAR")
	}

	fallbackUID = strings.TrimSpace(fallbackUID)
	if fallbackUID == "" {
		fallbackUID = deterministicCalendarUID(string(raw))
	}

	// Find first existing non-empty UID in any VEVENT so all VEVENTs share a coherent primary UID.
	primaryUID := ""
	var scanStack []string
	for _, line := range lines {
		name, _, value, ok := splitICSLine(line)
		if !ok {
			continue
		}
		upperName := strings.ToUpper(name)
		if upperName == "BEGIN" {
			scanStack = append(scanStack, strings.ToUpper(strings.TrimSpace(value)))
			continue
		}
		if upperName == "END" {
			if len(scanStack) > 0 {
				scanStack = scanStack[:len(scanStack)-1]
			}
			continue
		}
		if len(scanStack) > 0 && scanStack[len(scanStack)-1] == "VEVENT" && upperName == "UID" {
			if v := strings.TrimSpace(value); v != "" {
				primaryUID = v
				break
			}
		}
	}
	if primaryUID == "" {
		primaryUID = fallbackUID
	}

	out := make([]string, 0, len(lines)+1)
	var stack []string
	inEventHasUID := false

	for _, line := range lines {
		name, params, value, ok := splitICSLine(line)
		if !ok {
			out = append(out, line)
			continue
		}
		upperName := strings.ToUpper(name)
		if upperName == "BEGIN" {
			comp := strings.ToUpper(strings.TrimSpace(value))
			stack = append(stack, comp)
			if comp == "VEVENT" {
				inEventHasUID = false
			}
			out = append(out, line)
			continue
		}
		if upperName == "END" {
			comp := strings.ToUpper(strings.TrimSpace(value))
			if comp == "VEVENT" && !inEventHasUID {
				out = append(out, "UID:"+primaryUID)
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			out = append(out, line)
			continue
		}

		// Strip top-level METHOD inside VCALENDAR.
		if len(stack) == 1 && stack[0] == "VCALENDAR" && upperName == "METHOD" {
			continue
		}

		if len(stack) > 0 && stack[len(stack)-1] == "VEVENT" && upperName == "UID" {
			if strings.TrimSpace(value) == "" {
				continue
			}
			inEventHasUID = true
		}

		if upperName == "ATTENDEE" || upperName == "ORGANIZER" {
			line = ensureScheduleAgentClient(name, params, value)
		}

		out = append(out, line)
	}

	return []byte(strings.Join(out, "\r\n") + "\r\n"), primaryUID, nil
}

func MergeModifiedOccurrencesICS(masterICS []byte, exceptions [][]byte) ([]byte, error) {
	masterLines := unfoldICSLines(masterICS)
	if len(masterLines) == 0 {
		return nil, errors.New("empty master ICS")
	}

	seenTZIDs := make(map[string]bool)
	firstEventIdx := -1
	endCalIdx := -1
	var stack []string
	var curTZID string

	for i, line := range masterLines {
		name, _, value, ok := splitICSLine(line)
		if !ok {
			continue
		}
		upperName := strings.ToUpper(name)
		if upperName == "BEGIN" {
			comp := strings.ToUpper(strings.TrimSpace(value))
			stack = append(stack, comp)
			if comp == "VTIMEZONE" {
				curTZID = ""
			} else if comp == "VEVENT" && firstEventIdx == -1 && len(stack) == 2 && stack[0] == "VCALENDAR" {
				firstEventIdx = i
			}
			continue
		}
		if upperName == "END" {
			comp := strings.ToUpper(strings.TrimSpace(value))
			if comp == "VTIMEZONE" && curTZID != "" {
				seenTZIDs[curTZID] = true
				curTZID = ""
			} else if comp == "VCALENDAR" && len(stack) == 1 && stack[0] == "VCALENDAR" {
				endCalIdx = i
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		if len(stack) > 0 && stack[len(stack)-1] == "VTIMEZONE" && upperName == "TZID" {
			curTZID = strings.TrimSpace(value)
		}
	}

	if endCalIdx == -1 {
		return nil, errors.New("invalid master ICS: missing END:VCALENDAR")
	}

	var extraTZLines []string
	var extraEventLines []string

	for idx, excRaw := range exceptions {
		excLines := unfoldICSLines(excRaw)
		if len(excLines) == 0 {
			return nil, fmt.Errorf("empty exception ICS at index %d", idx)
		}

		var excStack []string
		hasCal := false
		capturing := ""
		var block []string
		blockTZID := ""
		blockHasRecurrenceID := false

		for _, line := range excLines {
			name, _, value, ok := splitICSLine(line)
			if !ok {
				if capturing != "" {
					block = append(block, line)
				}
				continue
			}
			upperName := strings.ToUpper(name)
			if upperName == "BEGIN" {
				comp := strings.ToUpper(strings.TrimSpace(value))
				excStack = append(excStack, comp)
				if comp == "VCALENDAR" && len(excStack) == 1 {
					hasCal = true
				} else if capturing == "" && len(excStack) == 2 && excStack[0] == "VCALENDAR" && (comp == "VTIMEZONE" || comp == "VEVENT") {
					capturing = comp
					block = []string{line}
					blockTZID = ""
					blockHasRecurrenceID = false
					continue
				}
				if capturing != "" {
					block = append(block, line)
				}
				continue
			}
			if upperName == "END" {
				comp := strings.ToUpper(strings.TrimSpace(value))
				if capturing != "" {
					block = append(block, line)
				}
				if capturing != "" && len(excStack) == 2 && comp == capturing {
					switch capturing {
					case "VTIMEZONE":
						if blockTZID == "" || !seenTZIDs[blockTZID] {
							if blockTZID != "" {
								seenTZIDs[blockTZID] = true
							}
							extraTZLines = append(extraTZLines, block...)
						}
					case "VEVENT":
						if blockHasRecurrenceID {
							extraEventLines = append(extraEventLines, block...)
						}
					}
					capturing = ""
					block = nil
				}
				if len(excStack) > 0 {
					excStack = excStack[:len(excStack)-1]
				}
				continue
			}

			if capturing != "" {
				block = append(block, line)
				if capturing == "VTIMEZONE" && len(excStack) == 2 && upperName == "TZID" {
					blockTZID = strings.TrimSpace(value)
				}
				if capturing == "VEVENT" && len(excStack) == 2 && upperName == "RECURRENCE-ID" {
					blockHasRecurrenceID = true
				}
			}
		}

		if !hasCal {
			return nil, fmt.Errorf("invalid exception ICS at index %d: missing BEGIN:VCALENDAR", idx)
		}
	}

	tzInsertIdx := endCalIdx
	if firstEventIdx != -1 {
		tzInsertIdx = firstEventIdx
	}

	merged := make([]string, 0, len(masterLines)+len(extraTZLines)+len(extraEventLines))
	merged = append(merged, masterLines[:tzInsertIdx]...)
	merged = append(merged, extraTZLines...)
	merged = append(merged, masterLines[tzInsertIdx:endCalIdx]...)
	merged = append(merged, extraEventLines...)
	merged = append(merged, masterLines[endCalIdx:]...)

	return []byte(strings.Join(merged, "\r\n") + "\r\n"), nil
}

func unfoldICSLines(raw []byte) []string {
	s := strings.ReplaceAll(string(raw), "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	rawLines := strings.Split(s, "\n")

	lines := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			if len(lines) > 0 {
				lines[len(lines)-1] += line[1:]
				continue
			}
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// splitICSLine splits an unfolded RFC 5545 content line while respecting quoted parameter values.
func splitICSLine(line string) (name string, params []string, value string, ok bool) {
	inQuotes := false
	colonIdx := -1
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"':
			inQuotes = !inQuotes
		case ':':
			if !inQuotes {
				colonIdx = i
			}
		}
		if colonIdx != -1 {
			break
		}
	}
	if colonIdx == -1 {
		return "", nil, "", false
	}

	left := line[:colonIdx]
	value = line[colonIdx+1:]

	var parts []string
	start := 0
	inQuotes = false
	for i := 0; i < len(left); i++ {
		switch left[i] {
		case '"':
			inQuotes = !inQuotes
		case ';':
			if !inQuotes {
				parts = append(parts, left[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, left[start:])
	name = strings.TrimSpace(parts[0])
	if len(parts) > 1 {
		params = parts[1:]
	}
	return name, params, value, name != ""
}

func ensureScheduleAgentClient(name string, params []string, value string) string {
	updated := make([]string, 0, len(params)+1)
	found := false
	for _, p := range params {
		eqIdx := strings.IndexByte(p, '=')
		if eqIdx != -1 && strings.EqualFold(strings.TrimSpace(p[:eqIdx]), "SCHEDULE-AGENT") {
			if !found {
				updated = append(updated, "SCHEDULE-AGENT=CLIENT")
				found = true
			}
			continue
		}
		updated = append(updated, p)
	}
	if !found {
		updated = append(updated, "SCHEDULE-AGENT=CLIENT")
	}
	return name + ";" + strings.Join(updated, ";") + ":" + value
}

func buildFallbackICS(it xmlCalendarItem, fallbackUID string) []byte {
	uid := strings.TrimSpace(it.UID)
	if uid == "" {
		uid = strings.TrimSpace(fallbackUID)
	}
	if uid == "" {
		uid = deterministicCalendarUID(it.ItemID.ID)
	}

	startTime, hasStart := parseEWSTime(it.Start)
	endTime, hasEnd := parseEWSTime(it.End)
	dtStamp := time.Now().UTC()
	if hasStart {
		dtStamp = startTime.UTC()
	}

	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\n")
	b.WriteString("VERSION:2.0\r\n")
	b.WriteString("PRODID:-//monomail-sync//EWS Calendar//EN\r\n")
	b.WriteString("BEGIN:VEVENT\r\n")
	b.WriteString("UID:")
	b.WriteString(uid)
	b.WriteString("\r\n")
	b.WriteString("DTSTAMP:")
	b.WriteString(dtStamp.Format("20060102T150405Z"))
	b.WriteString("\r\n")

	if hasStart {
		if it.IsAllDayEvent {
			b.WriteString("DTSTART;VALUE=DATE:")
			b.WriteString(startTime.UTC().Format("20060102"))
			b.WriteString("\r\n")
			if !hasEnd || !endTime.After(startTime) {
				endTime = startTime.AddDate(0, 0, 1)
			}
			b.WriteString("DTEND;VALUE=DATE:")
			b.WriteString(endTime.UTC().Format("20060102"))
			b.WriteString("\r\n")
		} else {
			b.WriteString("DTSTART:")
			b.WriteString(startTime.UTC().Format("20060102T150405Z"))
			b.WriteString("\r\n")
			if hasEnd {
				b.WriteString("DTEND:")
				b.WriteString(endTime.UTC().Format("20060102T150405Z"))
				b.WriteString("\r\n")
			}
		}
	}

	if origTime, ok := parseEWSTime(it.OriginalStart); ok {
		if it.IsAllDayEvent {
			b.WriteString("RECURRENCE-ID;VALUE=DATE:")
			b.WriteString(origTime.UTC().Format("20060102"))
			b.WriteString("\r\n")
		} else {
			b.WriteString("RECURRENCE-ID:")
			b.WriteString(origTime.UTC().Format("20060102T150405Z"))
			b.WriteString("\r\n")
		}
	}

	if subj := strings.TrimSpace(it.Subject); subj != "" {
		b.WriteString("SUMMARY:")
		b.WriteString(escapeICSText(subj))
		b.WriteString("\r\n")
	}
	if loc := strings.TrimSpace(it.Location); loc != "" {
		b.WriteString("LOCATION:")
		b.WriteString(escapeICSText(loc))
		b.WriteString("\r\n")
	}
	if body := strings.TrimSpace(it.Body); body != "" {
		b.WriteString("DESCRIPTION:")
		b.WriteString(escapeICSText(body))
		b.WriteString("\r\n")
	}

	switch strings.ToLower(strings.TrimSpace(it.LegacyFreeBusyStatus)) {
	case "free", "workingelsewhere":
		b.WriteString("TRANSP:TRANSPARENT\r\n")
	case "tentative":
		b.WriteString("STATUS:TENTATIVE\r\n")
		b.WriteString("TRANSP:OPAQUE\r\n")
	case "busy", "oof":
		b.WriteString("STATUS:CONFIRMED\r\n")
		b.WriteString("TRANSP:OPAQUE\r\n")
	}

	switch strings.ToLower(strings.TrimSpace(it.Sensitivity)) {
	case "normal":
		b.WriteString("CLASS:PUBLIC\r\n")
	case "personal", "private":
		b.WriteString("CLASS:PRIVATE\r\n")
	case "confidential":
		b.WriteString("CLASS:CONFIDENTIAL\r\n")
	}

	if rrule := buildRRULE(it.Recurrence); rrule != "" {
		b.WriteString("RRULE:")
		b.WriteString(rrule)
		b.WriteString("\r\n")
	}

	if it.ReminderMinutesBeforeStart != nil && *it.ReminderMinutesBeforeStart > 0 {
		b.WriteString("BEGIN:VALARM\r\n")
		b.WriteString("ACTION:DISPLAY\r\n")
		b.WriteString("DESCRIPTION:Reminder\r\n")
		b.WriteString(fmt.Sprintf("TRIGGER:-PT%dM\r\n", *it.ReminderMinutesBeforeStart))
		b.WriteString("END:VALARM\r\n")
	}

	b.WriteString("END:VEVENT\r\n")
	b.WriteString("END:VCALENDAR\r\n")
	return []byte(b.String())
}

func parseEWSTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02Z", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func escapeICSText(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "\r\n", `\n`)
	s = strings.ReplaceAll(s, "\r", `\n`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, ";", `\;`)
	s = strings.ReplaceAll(s, ",", `\,`)
	return s
}

func buildRRULE(rec *xmlCalRecurrence) string {
	if rec == nil {
		return ""
	}
	var parts []string
	switch {
	case rec.DailyRecurrence != nil:
		parts = append(parts, "FREQ=DAILY")
		if rec.DailyRecurrence.Interval > 1 {
			parts = append(parts, "INTERVAL="+strconv.Itoa(rec.DailyRecurrence.Interval))
		}
	case rec.WeeklyRecurrence != nil:
		parts = append(parts, "FREQ=WEEKLY")
		if rec.WeeklyRecurrence.Interval > 1 {
			parts = append(parts, "INTERVAL="+strconv.Itoa(rec.WeeklyRecurrence.Interval))
		}
		if byDay := mapEWSDaysOfWeek(rec.WeeklyRecurrence.DaysOfWeek); byDay != "" {
			parts = append(parts, "BYDAY="+byDay)
		}
	case rec.AbsoluteMonthlyRecurrence != nil:
		parts = append(parts, "FREQ=MONTHLY")
		if rec.AbsoluteMonthlyRecurrence.Interval > 1 {
			parts = append(parts, "INTERVAL="+strconv.Itoa(rec.AbsoluteMonthlyRecurrence.Interval))
		}
		if rec.AbsoluteMonthlyRecurrence.DayOfMonth > 0 {
			parts = append(parts, "BYMONTHDAY="+strconv.Itoa(rec.AbsoluteMonthlyRecurrence.DayOfMonth))
		}
	case rec.RelativeMonthlyRecurrence != nil:
		parts = append(parts, "FREQ=MONTHLY")
		if rec.RelativeMonthlyRecurrence.Interval > 1 {
			parts = append(parts, "INTERVAL="+strconv.Itoa(rec.RelativeMonthlyRecurrence.Interval))
		}
		if byDay := mapRelativeDay(rec.RelativeMonthlyRecurrence.DayOfWeekIndex, rec.RelativeMonthlyRecurrence.DaysOfWeek); byDay != "" {
			parts = append(parts, "BYDAY="+byDay)
		}
	case rec.AbsoluteYearlyRecurrence != nil:
		parts = append(parts, "FREQ=YEARLY")
		if m := mapEWSMonth(rec.AbsoluteYearlyRecurrence.Month); m > 0 {
			parts = append(parts, "BYMONTH="+strconv.Itoa(m))
		}
		if rec.AbsoluteYearlyRecurrence.DayOfMonth > 0 {
			parts = append(parts, "BYMONTHDAY="+strconv.Itoa(rec.AbsoluteYearlyRecurrence.DayOfMonth))
		}
	case rec.RelativeYearlyRecurrence != nil:
		parts = append(parts, "FREQ=YEARLY")
		if m := mapEWSMonth(rec.RelativeYearlyRecurrence.Month); m > 0 {
			parts = append(parts, "BYMONTH="+strconv.Itoa(m))
		}
		if byDay := mapRelativeDay(rec.RelativeYearlyRecurrence.DayOfWeekIndex, rec.RelativeYearlyRecurrence.DaysOfWeek); byDay != "" {
			parts = append(parts, "BYDAY="+byDay)
		}
	default:
		return ""
	}

	if rec.NumberedRecurrence != nil && rec.NumberedRecurrence.NumberOfOccurrences > 0 {
		parts = append(parts, "COUNT="+strconv.Itoa(rec.NumberedRecurrence.NumberOfOccurrences))
	} else if rec.EndDateRecurrence != nil {
		if t, ok := parseEWSTime(rec.EndDateRecurrence.EndDate); ok {
			parts = append(parts, "UNTIL="+t.UTC().Format("20060102T235959Z"))
		}
	}

	return strings.Join(parts, ";")
}

func mapEWSDaysOfWeek(raw string) string {
	dayMap := map[string]string{
		"sunday":    "SU",
		"monday":    "MO",
		"tuesday":   "TU",
		"wednesday": "WE",
		"thursday":  "TH",
		"friday":    "FR",
		"saturday":  "SA",
	}
	var out []string
	for _, tok := range strings.Fields(raw) {
		if code, ok := dayMap[strings.ToLower(tok)]; ok {
			out = append(out, code)
		}
	}
	return strings.Join(out, ",")
}

func mapRelativeDay(idxStr, daysRaw string) string {
	posMap := map[string]string{
		"first":  "1",
		"second": "2",
		"third":  "3",
		"fourth": "4",
		"last":   "-1",
	}
	pos := posMap[strings.ToLower(strings.TrimSpace(idxStr))]
	day := mapEWSDaysOfWeek(daysRaw)
	if day == "" {
		return ""
	}
	if idx := strings.IndexByte(day, ','); idx != -1 {
		day = day[:idx]
	}
	return pos + day
}

func mapEWSMonth(raw string) int {
	months := map[string]int{
		"january": 1, "february": 2, "march": 3, "april": 4,
		"may": 5, "june": 6, "july": 7, "august": 8,
		"september": 9, "october": 10, "november": 11, "december": 12,
	}
	return months[strings.ToLower(strings.TrimSpace(raw))]
}

type xmlCalFoldersContainer struct {
	Folders         []xmlMailFolder `xml:"Folder"`
	CalendarFolders []xmlMailFolder `xml:"CalendarFolder"`
}

func (c xmlCalFoldersContainer) AllFolders() []xmlMailFolder {
	out := make([]xmlMailFolder, 0, len(c.Folders)+len(c.CalendarFolders))
	out = append(out, c.Folders...)
	out = append(out, c.CalendarFolders...)
	return out
}

type calGetFolderEnvelope struct {
	Body struct {
		Response struct {
			Messages struct {
				Items []struct {
					ResponseClass string                 `xml:"ResponseClass,attr"`
					ResponseCode  string                 `xml:"ResponseCode"`
					MessageText   string                 `xml:"MessageText"`
					Folders       xmlCalFoldersContainer `xml:"Folders"`
				} `xml:"GetFolderResponseMessage"`
			} `xml:"ResponseMessages"`
		} `xml:"GetFolderResponse"`
	} `xml:"Body"`
}

type calFindFolderEnvelope struct {
	Body struct {
		Response struct {
			Messages struct {
				Items []struct {
					ResponseClass string `xml:"ResponseClass,attr"`
					ResponseCode  string `xml:"ResponseCode"`
					MessageText   string `xml:"MessageText"`
					RootFolder    struct {
						IndexedPagingOffset     int                    `xml:"IndexedPagingOffset,attr"`
						IncludesLastItemInRange string                 `xml:"IncludesLastItemInRange,attr"`
						Folders                 xmlCalFoldersContainer `xml:"Folders"`
					} `xml:"RootFolder"`
				} `xml:"FindFolderResponseMessage"`
			} `xml:"ResponseMessages"`
		} `xml:"FindFolderResponse"`
	} `xml:"Body"`
}

type xmlModifiedOccurrences struct {
	Occurrences []struct {
		ItemID xmlID `xml:"ItemId"`
	} `xml:"Occurrence"`
}

type xmlCalRecurrence struct {
	DailyRecurrence *struct {
		Interval int `xml:"Interval"`
	} `xml:"DailyRecurrence"`
	WeeklyRecurrence *struct {
		Interval   int    `xml:"Interval"`
		DaysOfWeek string `xml:"DaysOfWeek"`
	} `xml:"WeeklyRecurrence"`
	AbsoluteMonthlyRecurrence *struct {
		Interval   int `xml:"Interval"`
		DayOfMonth int `xml:"DayOfMonth"`
	} `xml:"AbsoluteMonthlyRecurrence"`
	RelativeMonthlyRecurrence *struct {
		Interval       int    `xml:"Interval"`
		DaysOfWeek     string `xml:"DaysOfWeek"`
		DayOfWeekIndex string `xml:"DayOfWeekIndex"`
	} `xml:"RelativeMonthlyRecurrence"`
	AbsoluteYearlyRecurrence *struct {
		DayOfMonth int    `xml:"DayOfMonth"`
		Month      string `xml:"Month"`
	} `xml:"AbsoluteYearlyRecurrence"`
	RelativeYearlyRecurrence *struct {
		DaysOfWeek     string `xml:"DaysOfWeek"`
		DayOfWeekIndex string `xml:"DayOfWeekIndex"`
		Month          string `xml:"Month"`
	} `xml:"RelativeYearlyRecurrence"`
	EndDateRecurrence *struct {
		EndDate string `xml:"EndDate"`
	} `xml:"EndDateRecurrence"`
	NumberedRecurrence *struct {
		NumberOfOccurrences int `xml:"NumberOfOccurrences"`
	} `xml:"NumberedRecurrence"`
}

type xmlCalendarItem struct {
	ItemID                     xmlID                  `xml:"ItemId"`
	Subject                    string                 `xml:"Subject"`
	Size                       int64                  `xml:"Size"`
	UID                        string                 `xml:"UID"`
	CalendarItemType           string                 `xml:"CalendarItemType"`
	Start                      string                 `xml:"Start"`
	End                        string                 `xml:"End"`
	OriginalStart              string                 `xml:"OriginalStart"`
	IsAllDayEvent              bool                   `xml:"IsAllDayEvent"`
	Location                   string                 `xml:"Location"`
	Body                       string                 `xml:"Body"`
	LegacyFreeBusyStatus       string                 `xml:"LegacyFreeBusyStatus"`
	ReminderMinutesBeforeStart *int                   `xml:"ReminderMinutesBeforeStart"`
	Sensitivity                string                 `xml:"Sensitivity"`
	MimeContent                string                 `xml:"MimeContent"`
	Recurrence                 *xmlCalRecurrence      `xml:"Recurrence"`
	ModifiedOccurrences        xmlModifiedOccurrences `xml:"ModifiedOccurrences"`
}

type xmlCalItemsContainer struct {
	CalendarItems []xmlCalendarItem `xml:"CalendarItem"`
	Items         []xmlCalendarItem `xml:"Item"`
}

func (c xmlCalItemsContainer) AllItems() []xmlCalendarItem {
	out := make([]xmlCalendarItem, 0, len(c.CalendarItems)+len(c.Items))
	out = append(out, c.CalendarItems...)
	out = append(out, c.Items...)
	return out
}

type calFindItemEnvelope struct {
	Body struct {
		Response struct {
			Messages struct {
				Items []struct {
					ResponseClass string `xml:"ResponseClass,attr"`
					ResponseCode  string `xml:"ResponseCode"`
					MessageText   string `xml:"MessageText"`
					RootFolder    struct {
						IndexedPagingOffset     int                  `xml:"IndexedPagingOffset,attr"`
						IncludesLastItemInRange string               `xml:"IncludesLastItemInRange,attr"`
						Items                   xmlCalItemsContainer `xml:"Items"`
					} `xml:"RootFolder"`
				} `xml:"FindItemResponseMessage"`
			} `xml:"ResponseMessages"`
		} `xml:"FindItemResponse"`
	} `xml:"Body"`
}

type calGetItemEnvelope struct {
	Body struct {
		Response struct {
			Messages struct {
				Items []struct {
					ResponseClass string               `xml:"ResponseClass,attr"`
					ResponseCode  string               `xml:"ResponseCode"`
					MessageText   string               `xml:"MessageText"`
					Items         xmlCalItemsContainer `xml:"Items"`
				} `xml:"GetItemResponseMessage"`
			} `xml:"ResponseMessages"`
		} `xml:"GetItemResponse"`
	} `xml:"Body"`
}
