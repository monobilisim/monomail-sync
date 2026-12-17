package ews

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"sort"
	"strings"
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
			if errors.Is(err, ErrAuthFailed) || ctx.Err() != nil || len(items) == 1 {
				return nil, err
			}
			for i := start; i < end; i++ {
				masters[i] = fetchedCalendarRaw{err: err}
			}
			continue
		}
		for i := range chunk {
			if i < len(fetched) {
				masters[start+i] = fetched[i]
			} else {
				masters[start+i] = fetchedCalendarRaw{err: errors.New("missing GetItem response")}
			}
		}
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
      <t:FieldURI FieldURI="item:ReminderIsSet"/>
      <t:FieldURI FieldURI="item:ReminderMinutesBeforeStart"/>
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
	ReminderIsSet              bool                   `xml:"ReminderIsSet"`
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
