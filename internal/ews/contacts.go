package ews

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode"
)

const (
	DefaultContactBatchSize = 25
	MaxContactPhotoBytes    = 512 * 1024
)

type ContactFolder struct {
	ID          string
	ParentID    string
	DisplayName string
	Path        string
	TotalCount  int
	IsDefault   bool
	IsSuggested bool
}

type ContactItemSummary struct {
	ID          string
	ItemClass   string
	DisplayName string
}

func (s ContactItemSummary) IsDistList() bool {
	return isDistListClass(s.ItemClass)
}

type ContactCard struct {
	ID          string
	UID         string
	DisplayName string
	RawVCard    []byte
	PhotoWarn   string
	Skipped     bool
	SkipReason  string
	Err         error
}

type ContactPhone struct {
	Type   string
	Number string
}

type ContactAddress struct {
	Type       string
	Street     string
	City       string
	State      string
	PostalCode string
	Country    string
}

type RawContact struct {
	ID             string
	UID            string
	DisplayName    string
	GivenName      string
	MiddleName     string
	Surname        string
	NamePrefix     string
	NameSuffix     string
	Nickname       string
	CompanyName    string
	Department     string
	JobTitle       string
	Role           string
	Emails         []string
	Phones         []ContactPhone
	Addresses      []ContactAddress
	Birthday       string
	URLs           []string
	Categories     []string
	Notes          string
	NotesIsHTML    bool
	notesPlainText bool
	Photo          []byte
	PhotoType      string
}

func (c *Client) ListContactFolders(ctx context.Context) ([]ContactFolder, error) {
	primaryContactsID, deletedID, rootID, err := c.resolveContactDistinguishedFolders(ctx)
	if err != nil {
		return nil, err
	}

	type rawContactFolder struct {
		folder        xmlMailFolder
		isContactElem bool
	}

	var allRaw []rawContactFolder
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
		var env contactFindFolderEnvelope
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
			allRaw = append(allRaw, rawContactFolder{folder: f, isContactElem: false})
		}
		for _, f := range msg.RootFolder.Folders.ContactsFolders {
			if f.FolderID.ID != "" {
				parentOf[f.FolderID.ID] = f.ParentFolderID.ID
			}
			allRaw = append(allRaw, rawContactFolder{folder: f, isContactElem: true})
		}
		if strings.EqualFold(msg.RootFolder.IncludesLastItemInRange, "true") || msg.RootFolder.IndexedPagingOffset <= offset {
			break
		}
		offset = msg.RootFolder.IndexedPagingOffset
	}

	excludedRoots := make(map[string]bool)
	for _, entry := range allRaw {
		f := entry.folder
		if f.FolderID.ID == "" || f.FolderID.ID == primaryContactsID {
			continue
		}
		if isExcludedContactFolder(f.FolderClass, f.DisplayName) {
			excludedRoots[f.FolderID.ID] = true
		}
	}

	isUnderDeletedOrExcluded := func(id string) bool {
		cur := id
		for depth := 0; depth < 32 && cur != ""; depth++ {
			if deletedID != "" && cur == deletedID {
				return true
			}
			if excludedRoots[cur] {
				return true
			}
			if cur == rootID || cur == primaryContactsID {
				return false
			}
			cur = parentOf[cur]
		}
		return false
	}

	var candidates []ContactFolder
	byID := make(map[string]ContactFolder)
	for _, entry := range allRaw {
		f := entry.folder
		if f.FolderID.ID == "" {
			continue
		}
		fc := strings.TrimSpace(f.FolderClass)
		upperFC := strings.ToUpper(fc)
		isContactClass := upperFC == "IPF.CONTACT" || strings.HasPrefix(upperFC, "IPF.CONTACT.")
		if fc != "" && !isContactClass {
			continue
		}
		if fc == "" && !entry.isContactElem && f.FolderID.ID != primaryContactsID {
			continue
		}
		if isUnderDeletedOrExcluded(f.FolderID.ID) {
			continue
		}
		name := strings.TrimSpace(f.DisplayName)
		isDef := primaryContactsID != "" && f.FolderID.ID == primaryContactsID
		isSug := !isDef && isSuggestedContactFolder(name, upperFC)
		cf := ContactFolder{
			ID:          f.FolderID.ID,
			ParentID:    f.ParentFolderID.ID,
			DisplayName: name,
			TotalCount:  f.TotalCount,
			IsDefault:   isDef,
			IsSuggested: isSug,
		}
		candidates = append(candidates, cf)
		byID[cf.ID] = cf
	}

	var resolvePath func(id string, depth int) string
	resolvePath = func(id string, depth int) string {
		if depth > 20 || id == "" || id == rootID || id == primaryContactsID {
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

	// Process default contacts folder first so sub-folders cannot claim the "Contacts" path.
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].IsDefault && !candidates[j].IsDefault
	})

	out := make([]ContactFolder, 0, len(candidates))
	seenPaths := make(map[string]bool, len(candidates))
	for _, cf := range candidates {
		var p string
		if cf.IsDefault {
			p = "Contacts"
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

func (c *Client) resolveContactDistinguishedFolders(ctx context.Context) (primaryContactsID, deletedID, rootID string, err error) {
	dist := []string{"contacts", "deleteditems", "msgfolderroot"}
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
	var env contactGetFolderEnvelope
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
		case "contacts":
			primaryContactsID = fid
		case "deleteditems":
			deletedID = fid
		case "msgfolderroot":
			rootID = fid
		}
	}
	return primaryContactsID, deletedID, rootID, nil
}

func isSuggestedContactFolder(displayName, upperFolderClass string) bool {
	if upperFolderClass == "IPF.CONTACT.SUGGESTEDCONTACTS" {
		return true
	}
	if strings.EqualFold(displayName, "suggested contacts") {
		return true
	}
	normalized := strings.ReplaceAll(displayName, "İ", "i")
	return strings.EqualFold(normalized, "önerilen kişiler")
}

func isBracedGUID(s string) bool {
	if len(s) != 38 || s[0] != '{' || s[37] != '}' {
		return false
	}
	for i := 1; i < 37; i++ {
		switch i {
		case 9, 14, 19, 24:
			if s[i] != '-' {
				return false
			}
		default:
			ch := s[i]
			if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
				return false
			}
		}
	}
	return true
}

func isExcludedContactFolder(folderClass, displayName string) bool {
	upperFC := strings.ToUpper(strings.TrimSpace(folderClass))
	if upperFC == "IPF.CONTACT.RECIPIENTCACHE" || strings.HasPrefix(upperFC, "IPF.CONTACT.RECIPIENTCACHE.") {
		return true
	}
	trimmed := strings.TrimSpace(displayName)
	if isBracedGUID(trimmed) {
		return true
	}
	switch strings.ToLower(trimmed) {
	case "recipient cache",
		"gal contacts",
		"organizational contacts",
		"externalcontacts",
		"peoplecentricconversation buddies",
		"quick contacts",
		"companies":
		return true
	}
	switch strings.ToLowerSpecial(unicode.TurkishCase, trimmed) {
	case "şirketler",
		"alıcı önbelleği",
		"hızlı kişiler",
		"kuruluş kişileri",
		"dış kişiler":
		return true
	default:
		return false
	}
}

func (c *Client) ListContactItems(ctx context.Context, folderID string) ([]ContactItemSummary, error) {
	if strings.TrimSpace(folderID) == "" {
		return nil, fmt.Errorf("%w: folder id is required", ErrInvalidInput)
	}
	escapedID := xmlEscape(folderID)
	var items []ContactItemSummary
	offset := 0

	for {
		body := soapEnvelope(fmt.Sprintf(`<m:FindItem Traversal="Shallow">
  <m:ItemShape>
    <t:BaseShape>IdOnly</t:BaseShape>
    <t:AdditionalProperties>
      <t:FieldURI FieldURI="item:ItemClass"/>
      <t:FieldURI FieldURI="item:Subject"/>
      <t:FieldURI FieldURI="contacts:DisplayName"/>
    </t:AdditionalProperties>
  </m:ItemShape>
  <m:IndexedPageItemView MaxEntriesReturned="%d" Offset="%d" BasePoint="Beginning"/>
  <m:ParentFolderIds><t:FolderId Id="%s"/></m:ParentFolderIds>
</m:FindItem>`, FindItemPageSize, offset, escapedID))

		raw, err := c.doSOAP(ctx, body)
		if err != nil {
			return nil, err
		}
		var env contactFindItemEnvelope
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
			dn := strings.TrimSpace(it.DisplayName)
			if dn == "" {
				dn = strings.TrimSpace(it.Subject)
			}
			items = append(items, ContactItemSummary{
				ID:          it.ItemID.ID,
				ItemClass:   strings.TrimSpace(it.ItemClass),
				DisplayName: dn,
			})
		}

		if strings.EqualFold(msg.RootFolder.IncludesLastItemInRange, "true") || msg.RootFolder.IndexedPagingOffset <= offset {
			break
		}
		offset = msg.RootFolder.IndexedPagingOffset
	}

	return items, nil
}

type fetchedContactRaw struct {
	raw       RawContact
	photoWarn string
	skipped   bool
	reason    string
	err       error
}

func isDistListClass(itemClass string) bool {
	upper := strings.ToUpper(strings.TrimSpace(itemClass))
	return upper == "IPM.DISTLIST" || strings.HasPrefix(upper, "IPM.DISTLIST.")
}

func (c *Client) FetchContactsBatch(ctx context.Context, items []ContactItemSummary) ([]ContactCard, error) {
	if len(items) == 0 {
		return nil, nil
	}

	out := make([]ContactCard, len(items))
	var pendingIdx []int
	for i, it := range items {
		if isDistListClass(it.ItemClass) {
			out[i] = ContactCard{
				ID:          it.ID,
				DisplayName: it.DisplayName,
				Skipped:     true,
				SkipReason:  "distribution list",
			}
			continue
		}
		pendingIdx = append(pendingIdx, i)
	}

	for start := 0; start < len(pendingIdx); start += DefaultContactBatchSize {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		end := start + DefaultContactBatchSize
		if end > len(pendingIdx) {
			end = len(pendingIdx)
		}
		chunkIdx := pendingIdx[start:end]
		chunkIDs := make([]string, len(chunkIdx))
		for k, origIdx := range chunkIdx {
			chunkIDs[k] = items[origIdx].ID
		}

		fetched, err := c.fetchContactsBatchWithFallback(ctx, chunkIDs)
		if err != nil {
			if errors.Is(err, ErrAuthFailed) || ctx.Err() != nil {
				return nil, err
			}
			for _, origIdx := range chunkIdx {
				out[origIdx] = ContactCard{
					ID:          items[origIdx].ID,
					DisplayName: items[origIdx].DisplayName,
					Err:         err,
				}
			}
			continue
		}

		for k, origIdx := range chunkIdx {
			summary := items[origIdx]
			if k >= len(fetched) {
				out[origIdx] = ContactCard{
					ID:          summary.ID,
					DisplayName: summary.DisplayName,
					Err:         errors.New("missing GetItem response"),
				}
				continue
			}
			fc := fetched[k]
			if fc.skipped {
				out[origIdx] = ContactCard{
					ID:          summary.ID,
					DisplayName: summary.DisplayName,
					Skipped:     true,
					SkipReason:  fc.reason,
				}
				continue
			}
			if fc.err != nil {
				out[origIdx] = ContactCard{
					ID:          summary.ID,
					DisplayName: summary.DisplayName,
					Err:         fc.err,
				}
				continue
			}

			raw := fc.raw
			if raw.ID == "" {
				raw.ID = summary.ID
			}
			if raw.DisplayName == "" {
				raw.DisplayName = summary.DisplayName
			}

			vcardBytes, uid := ContactToVCard3(raw)
			dn := raw.DisplayName
			if dn == "" {
				dn = resolveContactFN(raw, cleanEmails(raw.Emails))
			}
			out[origIdx] = ContactCard{
				ID:          raw.ID,
				UID:         uid,
				DisplayName: dn,
				RawVCard:    vcardBytes,
				PhotoWarn:   fc.photoWarn,
			}
		}
	}

	return out, nil
}

func (c *Client) fetchContactsBatchWithFallback(ctx context.Context, itemIDs []string) ([]fetchedContactRaw, error) {
	res, err := c.fetchContactsBatchOnce(ctx, itemIDs)
	if err == nil {
		return res, nil
	}
	if len(itemIDs) == 1 || ctx.Err() != nil || errors.Is(err, ErrAuthFailed) {
		return nil, err
	}

	out := make([]fetchedContactRaw, len(itemIDs))
	for i, id := range itemIDs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		single, sErr := c.fetchContactsBatchOnce(ctx, []string{id})
		if sErr != nil {
			if ctx.Err() != nil || errors.Is(sErr, ErrAuthFailed) {
				return nil, sErr
			}
			out[i] = fetchedContactRaw{err: sErr}
			continue
		}
		if len(single) > 0 {
			out[i] = single[0]
		} else {
			out[i] = fetchedContactRaw{err: errors.New("empty GetItem response")}
		}
	}
	return out, nil
}

func (c *Client) fetchContactsBatchOnce(ctx context.Context, itemIDs []string) ([]fetchedContactRaw, error) {
	var idBuf strings.Builder
	for _, id := range itemIDs {
		idBuf.WriteString(`<t:ItemId Id="`)
		idBuf.WriteString(xmlEscape(id))
		idBuf.WriteString(`"/>`)
	}

	body := soapEnvelope(`<m:GetItem>
  <m:ItemShape>
    <t:BaseShape>AllProperties</t:BaseShape>
  </m:ItemShape>
  <m:ItemIds>` + idBuf.String() + `</m:ItemIds>
</m:GetItem>`)

	raw, err := c.doSOAP(ctx, body)
	if err != nil {
		return nil, err
	}
	var env contactGetItemEnvelope
	if err := xml.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parse GetItem: %w", err)
	}

	out := make([]fetchedContactRaw, len(itemIDs))
	for i := range itemIDs {
		if i >= len(env.Body.Response.Messages.Items) {
			out[i] = fetchedContactRaw{err: errors.New("missing GetItem response message")}
			continue
		}
		msg := env.Body.Response.Messages.Items[i]
		if msg.ResponseClass != "Success" {
			out[i] = fetchedContactRaw{err: fmt.Errorf("ews GetItem %s: %s", msg.ResponseCode, msg.MessageText)}
			continue
		}
		all := msg.Items.AllItems()
		if len(all) == 0 {
			out[i] = fetchedContactRaw{err: errors.New("empty GetItem payload")}
			continue
		}
		it := all[0]
		if isDistListClass(it.ItemClass) {
			out[i] = fetchedContactRaw{skipped: true, reason: "distribution list"}
			continue
		}

		rc := xmlContactToRaw(it)
		var photoWarn string
		if it.HasPicture {
			if att, ok := selectContactPhotoAttachment(it.Attachments.FileAttachments); ok && att.Size <= MaxContactPhotoBytes {
				photo, photoType, photoErr := c.resolveContactPhoto(ctx, att)
				if photoErr != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if errors.Is(photoErr, ErrAuthFailed) {
						return nil, photoErr
					}
					photoWarn = photoErr.Error()
				} else {
					rc.Photo = photo
					rc.PhotoType = photoType
				}
			}
		}
		out[i] = fetchedContactRaw{raw: rc, photoWarn: photoWarn}
	}
	return out, nil
}

func selectContactPhotoAttachment(atts []xmlFileAttachment) (xmlFileAttachment, bool) {
	for _, att := range atts {
		if att.IsContactPhoto {
			return att, true
		}
	}
	for _, att := range atts {
		if strings.EqualFold(strings.TrimSpace(att.Name), "ContactPicture.jpg") {
			return att, true
		}
	}
	return xmlFileAttachment{}, false
}

func (c *Client) resolveContactPhoto(ctx context.Context, att xmlFileAttachment) ([]byte, string, error) {
	photoType := detectPhotoType(att.ContentType, att.Name, nil)
	if trimmed := strings.TrimSpace(att.Content); trimmed != "" {
		decoded, err := base64.StdEncoding.DecodeString(trimmed)
		if err != nil {
			return nil, "", fmt.Errorf("decode inline contact photo: %w", err)
		}
		if len(decoded) == 0 || len(decoded) > MaxContactPhotoBytes {
			return nil, "", errors.New("inline contact photo empty or exceeds max size")
		}
		return decoded, detectPhotoType(att.ContentType, att.Name, decoded), nil
	}
	if strings.TrimSpace(att.AttachmentID.ID) == "" {
		return nil, "", errors.New("missing attachment id")
	}

	body := soapEnvelope(`<m:GetAttachment>
  <m:AttachmentIds>
    <t:AttachmentId Id="` + xmlEscape(att.AttachmentID.ID) + `"/>
  </m:AttachmentIds>
</m:GetAttachment>`)
	raw, err := c.doSOAP(ctx, body)
	if err != nil {
		return nil, "", err
	}
	var env getAttachmentEnvelope
	if err := xml.Unmarshal(raw, &env); err != nil {
		return nil, "", fmt.Errorf("parse GetAttachment: %w", err)
	}
	if len(env.Body.Response.Messages.Items) == 0 {
		return nil, "", errors.New("empty GetAttachment response")
	}
	msg := env.Body.Response.Messages.Items[0]
	if msg.ResponseClass != "Success" {
		return nil, "", fmt.Errorf("ews GetAttachment %s: %s", msg.ResponseCode, msg.MessageText)
	}
	if len(msg.Attachments.FileAttachments) == 0 {
		return nil, "", errors.New("missing attachment payload")
	}
	fa := msg.Attachments.FileAttachments[0]
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(fa.Content))
	if err != nil {
		return nil, "", fmt.Errorf("decode contact photo: %w", err)
	}
	if len(decoded) == 0 || len(decoded) > MaxContactPhotoBytes {
		return nil, "", errors.New("contact photo empty or exceeds max size")
	}
	ct := fa.ContentType
	if ct == "" {
		ct = att.ContentType
	}
	name := fa.Name
	if name == "" {
		name = att.Name
	}
	if pt := detectPhotoType(ct, name, decoded); pt != "" {
		photoType = pt
	}
	return decoded, photoType, nil
}

func detectPhotoType(contentType, name string, data []byte) string {
	lowerCT := strings.ToLower(strings.TrimSpace(contentType))
	lowerName := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.Contains(lowerCT, "png") || strings.HasSuffix(lowerName, ".png"):
		return "PNG"
	case strings.Contains(lowerCT, "gif") || strings.HasSuffix(lowerName, ".gif"):
		return "GIF"
	case strings.Contains(lowerCT, "jpeg") || strings.Contains(lowerCT, "jpg") || strings.HasSuffix(lowerName, ".jpg") || strings.HasSuffix(lowerName, ".jpeg"):
		return "JPEG"
	}
	if len(data) > 0 {
		detected := http.DetectContentType(data)
		switch detected {
		case "image/png":
			return "PNG"
		case "image/gif":
			return "GIF"
		}
	}
	return "JPEG"
}

func xmlContactToRaw(it xmlContactItem) RawContact {
	dn := strings.TrimSpace(it.DisplayName)
	if dn == "" && it.CompleteName != nil {
		dn = strings.TrimSpace(it.CompleteName.FullName)
	}
	if dn == "" {
		dn = strings.TrimSpace(it.FileAs)
	}
	if dn == "" {
		dn = strings.TrimSpace(it.Subject)
	}

	given := strings.TrimSpace(it.GivenName)
	middle := strings.TrimSpace(it.MiddleName)
	surname := strings.TrimSpace(it.Surname)
	nickname := strings.TrimSpace(it.Nickname)
	var prefix, suffix string
	if it.CompleteName != nil {
		if given == "" {
			given = strings.TrimSpace(it.CompleteName.FirstName)
		}
		if middle == "" {
			middle = strings.TrimSpace(it.CompleteName.MiddleName)
		}
		if surname == "" {
			surname = strings.TrimSpace(it.CompleteName.LastName)
		}
		if nickname == "" {
			nickname = strings.TrimSpace(it.CompleteName.Nickname)
		}
		prefix = strings.TrimSpace(it.CompleteName.Title)
		suffix = strings.TrimSpace(it.CompleteName.Suffix)
	}

	emails := make([]string, 0, len(it.EmailAddresses.Entries))
	for _, e := range it.EmailAddresses.Entries {
		rt := strings.TrimSpace(e.RoutingType)
		if rt != "" && !strings.EqualFold(rt, "SMTP") {
			continue
		}
		if v := strings.TrimSpace(e.Value); v != "" {
			emails = append(emails, v)
		}
	}

	phones := make([]ContactPhone, 0, len(it.PhoneNumbers.Entries))
	for _, p := range it.PhoneNumbers.Entries {
		if num := strings.TrimSpace(p.Value); num != "" {
			phones = append(phones, ContactPhone{Type: strings.TrimSpace(p.Key), Number: num})
		}
	}

	addrs := make([]ContactAddress, 0, len(it.PhysicalAddresses.Entries))
	for _, a := range it.PhysicalAddresses.Entries {
		addrs = append(addrs, ContactAddress{
			Type:       strings.TrimSpace(a.Key),
			Street:     strings.TrimSpace(a.Street),
			City:       strings.TrimSpace(a.City),
			State:      strings.TrimSpace(a.State),
			PostalCode: strings.TrimSpace(a.PostalCode),
			Country:    strings.TrimSpace(a.CountryOrRegion),
		})
	}

	var urls []string
	if u := strings.TrimSpace(it.BusinessHomePage); u != "" {
		urls = append(urls, u)
	}

	cats := make([]string, 0, len(it.Categories.Strings))
	for _, c := range it.Categories.Strings {
		if s := strings.TrimSpace(c); s != "" {
			cats = append(cats, s)
		}
	}

	bodyType := strings.TrimSpace(it.Body.BodyType)
	notesIsHTML := strings.EqualFold(bodyType, "HTML")
	notesPlainText := bodyType != "" && !notesIsHTML

	return RawContact{
		ID:             it.ItemID.ID,
		DisplayName:    dn,
		GivenName:      given,
		MiddleName:     middle,
		Surname:        surname,
		NamePrefix:     prefix,
		NameSuffix:     suffix,
		Nickname:       nickname,
		CompanyName:    strings.TrimSpace(it.CompanyName),
		Department:     strings.TrimSpace(it.Department),
		JobTitle:       strings.TrimSpace(it.JobTitle),
		Role:           strings.TrimSpace(it.Profession),
		Emails:         emails,
		Phones:         phones,
		Addresses:      addrs,
		Birthday:       strings.TrimSpace(it.Birthday),
		URLs:           urls,
		Categories:     cats,
		Notes:          it.Body.Text,
		NotesIsHTML:    notesIsHTML,
		notesPlainText: notesPlainText,
	}
}

type xmlContactFoldersContainer struct {
	Folders         []xmlMailFolder `xml:"Folder"`
	ContactsFolders []xmlMailFolder `xml:"ContactsFolder"`
}

func (c xmlContactFoldersContainer) AllFolders() []xmlMailFolder {
	out := make([]xmlMailFolder, 0, len(c.Folders)+len(c.ContactsFolders))
	out = append(out, c.Folders...)
	out = append(out, c.ContactsFolders...)
	return out
}

type contactGetFolderEnvelope struct {
	Body struct {
		Response struct {
			Messages struct {
				Items []struct {
					ResponseClass string                     `xml:"ResponseClass,attr"`
					ResponseCode  string                     `xml:"ResponseCode"`
					MessageText   string                     `xml:"MessageText"`
					Folders       xmlContactFoldersContainer `xml:"Folders"`
				} `xml:"GetFolderResponseMessage"`
			} `xml:"ResponseMessages"`
		} `xml:"GetFolderResponse"`
	} `xml:"Body"`
}

type contactFindFolderEnvelope struct {
	Body struct {
		Response struct {
			Messages struct {
				Items []struct {
					ResponseClass string `xml:"ResponseClass,attr"`
					ResponseCode  string `xml:"ResponseCode"`
					MessageText   string `xml:"MessageText"`
					RootFolder    struct {
						IndexedPagingOffset     int                        `xml:"IndexedPagingOffset,attr"`
						IncludesLastItemInRange string                     `xml:"IncludesLastItemInRange,attr"`
						Folders                 xmlContactFoldersContainer `xml:"Folders"`
					} `xml:"RootFolder"`
				} `xml:"FindFolderResponseMessage"`
			} `xml:"ResponseMessages"`
		} `xml:"FindFolderResponse"`
	} `xml:"Body"`
}

type xmlEmailEntry struct {
	Key         string `xml:"Key,attr"`
	RoutingType string `xml:"RoutingType,attr"`
	Value       string `xml:",chardata"`
}

type xmlContactEntry struct {
	Key   string `xml:"Key,attr"`
	Value string `xml:",chardata"`
}

type xmlContactAddressEntry struct {
	Key             string `xml:"Key,attr"`
	Street          string `xml:"Street"`
	City            string `xml:"City"`
	State           string `xml:"State"`
	CountryOrRegion string `xml:"CountryOrRegion"`
	PostalCode      string `xml:"PostalCode"`
}

type xmlCompleteName struct {
	Title      string `xml:"Title"`
	FirstName  string `xml:"FirstName"`
	MiddleName string `xml:"MiddleName"`
	LastName   string `xml:"LastName"`
	Suffix     string `xml:"Suffix"`
	FullName   string `xml:"FullName"`
	Nickname   string `xml:"Nickname"`
}

type xmlContactBody struct {
	BodyType string `xml:"BodyType,attr"`
	Text     string `xml:",chardata"`
}

type xmlFileAttachment struct {
	AttachmentID   xmlID  `xml:"AttachmentId"`
	Name           string `xml:"Name"`
	ContentType    string `xml:"ContentType"`
	Size           int64  `xml:"Size"`
	IsContactPhoto bool   `xml:"IsContactPhoto"`
	Content        string `xml:"Content"`
}

type xmlContactItem struct {
	ItemID           xmlID            `xml:"ItemId"`
	ItemClass        string           `xml:"ItemClass"`
	Subject          string           `xml:"Subject"`
	DisplayName      string           `xml:"DisplayName"`
	FileAs           string           `xml:"FileAs"`
	GivenName        string           `xml:"GivenName"`
	MiddleName       string           `xml:"MiddleName"`
	Surname          string           `xml:"Surname"`
	CompleteName     *xmlCompleteName `xml:"CompleteName"`
	Nickname         string           `xml:"Nickname"`
	CompanyName      string           `xml:"CompanyName"`
	Department       string           `xml:"Department"`
	JobTitle         string           `xml:"JobTitle"`
	Profession       string           `xml:"Profession"`
	Birthday         string           `xml:"Birthday"`
	BusinessHomePage string           `xml:"BusinessHomePage"`
	Body             xmlContactBody   `xml:"Body"`
	HasPicture       bool             `xml:"HasPicture"`
	EmailAddresses   struct {
		Entries []xmlEmailEntry `xml:"Entry"`
	} `xml:"EmailAddresses"`
	PhoneNumbers struct {
		Entries []xmlContactEntry `xml:"Entry"`
	} `xml:"PhoneNumbers"`
	PhysicalAddresses struct {
		Entries []xmlContactAddressEntry `xml:"Entry"`
	} `xml:"PhysicalAddresses"`
	Categories struct {
		Strings []string `xml:"String"`
	} `xml:"Categories"`
	Attachments struct {
		FileAttachments []xmlFileAttachment `xml:"FileAttachment"`
	} `xml:"Attachments"`
}

type xmlContactItemsContainer struct {
	Contacts          []xmlContactItem `xml:"Contact"`
	DistributionLists []xmlContactItem `xml:"DistributionList"`
	Items             []xmlContactItem `xml:"Item"`
}

func (c xmlContactItemsContainer) AllItems() []xmlContactItem {
	out := make([]xmlContactItem, 0, len(c.Contacts)+len(c.DistributionLists)+len(c.Items))
	out = append(out, c.Contacts...)
	for _, dl := range c.DistributionLists {
		if strings.TrimSpace(dl.ItemClass) == "" {
			dl.ItemClass = "IPM.DistList"
		}
		out = append(out, dl)
	}
	out = append(out, c.Items...)
	return out
}

type contactFindItemEnvelope struct {
	Body struct {
		Response struct {
			Messages struct {
				Items []struct {
					ResponseClass string `xml:"ResponseClass,attr"`
					ResponseCode  string `xml:"ResponseCode"`
					MessageText   string `xml:"MessageText"`
					RootFolder    struct {
						IndexedPagingOffset     int                      `xml:"IndexedPagingOffset,attr"`
						IncludesLastItemInRange string                   `xml:"IncludesLastItemInRange,attr"`
						Items                   xmlContactItemsContainer `xml:"Items"`
					} `xml:"RootFolder"`
				} `xml:"FindItemResponseMessage"`
			} `xml:"ResponseMessages"`
		} `xml:"FindItemResponse"`
	} `xml:"Body"`
}

type contactGetItemEnvelope struct {
	Body struct {
		Response struct {
			Messages struct {
				Items []struct {
					ResponseClass string                   `xml:"ResponseClass,attr"`
					ResponseCode  string                   `xml:"ResponseCode"`
					MessageText   string                   `xml:"MessageText"`
					Items         xmlContactItemsContainer `xml:"Items"`
				} `xml:"GetItemResponseMessage"`
			} `xml:"ResponseMessages"`
		} `xml:"GetItemResponse"`
	} `xml:"Body"`
}

type getAttachmentEnvelope struct {
	Body struct {
		Response struct {
			Messages struct {
				Items []struct {
					ResponseClass string `xml:"ResponseClass,attr"`
					ResponseCode  string `xml:"ResponseCode"`
					MessageText   string `xml:"MessageText"`
					Attachments   struct {
						FileAttachments []xmlFileAttachment `xml:"FileAttachment"`
					} `xml:"Attachments"`
				} `xml:"GetAttachmentResponseMessage"`
			} `xml:"ResponseMessages"`
		} `xml:"GetAttachmentResponse"`
	} `xml:"Body"`
}
