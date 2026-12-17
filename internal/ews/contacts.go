package ews

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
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

type ContactCard struct {
	ID          string
	UID         string
	DisplayName string
	RawVCard    []byte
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
	ID          string
	UID         string
	DisplayName string
	GivenName   string
	MiddleName  string
	Surname     string
	NamePrefix  string
	NameSuffix  string
	Nickname    string
	CompanyName string
	Department  string
	JobTitle    string
	Role        string
	Emails      []string
	Phones      []ContactPhone
	Addresses   []ContactAddress
	Birthday    string
	URLs        []string
	Categories  []string
	Notes       string
	Photo       []byte
	PhotoType   string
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
		isSug := !isDef && (strings.EqualFold(name, "suggested contacts") || upperFC == "IPF.CONTACT.SUGGESTEDCONTACTS")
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

func isExcludedContactFolder(folderClass, displayName string) bool {
	upperFC := strings.ToUpper(strings.TrimSpace(folderClass))
	if upperFC == "IPF.CONTACT.RECIPIENTCACHE" || strings.HasPrefix(upperFC, "IPF.CONTACT.RECIPIENTCACHE.") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(displayName)) {
	case "recipient cache",
		"gal contacts",
		"organizational contacts",
		"externalcontacts",
		"peoplecentricconversation buddies",
		"quick contacts",
		"companies":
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
	raw     RawContact
	skipped bool
	reason  string
	err     error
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
			if errors.Is(err, ErrAuthFailed) || ctx.Err() != nil || len(pendingIdx) == 1 {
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
		if it.HasPicture {
			for _, att := range it.Attachments.FileAttachments {
				if !att.IsContactPhoto {
					continue
				}
				if att.Size > MaxContactPhotoBytes {
					break
				}
				if photo, photoType, ok := c.resolveContactPhoto(ctx, att); ok {
					rc.Photo = photo
					rc.PhotoType = photoType
				}
				break
			}
		}
		out[i] = fetchedContactRaw{raw: rc}
	}
	return out, nil
}

func (c *Client) resolveContactPhoto(ctx context.Context, att xmlFileAttachment) ([]byte, string, bool) {
	photoType := detectPhotoType(att.ContentType, att.Name, nil)
	if trimmed := strings.TrimSpace(att.Content); trimmed != "" {
		decoded, err := base64.StdEncoding.DecodeString(trimmed)
		if err == nil && len(decoded) > 0 && len(decoded) <= MaxContactPhotoBytes {
			return decoded, detectPhotoType(att.ContentType, att.Name, decoded), true
		}
		return nil, "", false
	}
	if strings.TrimSpace(att.AttachmentID.ID) == "" {
		return nil, "", false
	}

	body := soapEnvelope(`<m:GetAttachment>
  <m:AttachmentIds>
    <t:AttachmentId Id="` + xmlEscape(att.AttachmentID.ID) + `"/>
  </m:AttachmentIds>
</m:GetAttachment>`)
	raw, err := c.doSOAP(ctx, body)
	if err != nil {
		return nil, "", false
	}
	var env getAttachmentEnvelope
	if err := xml.Unmarshal(raw, &env); err != nil {
		return nil, "", false
	}
	if len(env.Body.Response.Messages.Items) == 0 {
		return nil, "", false
	}
	msg := env.Body.Response.Messages.Items[0]
	if msg.ResponseClass != "Success" || len(msg.Attachments.FileAttachments) == 0 {
		return nil, "", false
	}
	fa := msg.Attachments.FileAttachments[0]
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(fa.Content))
	if err != nil || len(decoded) == 0 || len(decoded) > MaxContactPhotoBytes {
		return nil, "", false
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
	return decoded, photoType, true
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

	return RawContact{
		ID:          it.ItemID.ID,
		DisplayName: dn,
		GivenName:   given,
		MiddleName:  middle,
		Surname:     surname,
		NamePrefix:  prefix,
		NameSuffix:  suffix,
		Nickname:    nickname,
		CompanyName: strings.TrimSpace(it.CompanyName),
		Department:  strings.TrimSpace(it.Department),
		JobTitle:    strings.TrimSpace(it.JobTitle),
		Role:        strings.TrimSpace(it.Profession),
		Emails:      emails,
		Phones:      phones,
		Addresses:   addrs,
		Birthday:    strings.TrimSpace(it.Birthday),
		URLs:        urls,
		Categories:  cats,
		Notes:       it.Body.Text,
	}
}

func ContactToVCard3(in RawContact) ([]byte, string) {
	uid := strings.TrimSpace(in.UID)
	if uid == "" {
		sum := sha256.Sum256([]byte(in.ID))
		uid = fmt.Sprintf("ews-contact-%x", sum[:12])
	}

	emails := cleanEmails(in.Emails)
	fn := resolveContactFN(in, emails)

	lines := make([]string, 0, 20)
	lines = append(lines,
		"BEGIN:VCARD",
		"VERSION:3.0",
		"UID:"+escapeVCardText(uid),
		"FN:"+escapeVCardText(fn),
		fmt.Sprintf("N:%s;%s;%s;%s;%s",
			escapeVCardText(strings.TrimSpace(in.Surname)),
			escapeVCardText(strings.TrimSpace(in.GivenName)),
			escapeVCardText(strings.TrimSpace(in.MiddleName)),
			escapeVCardText(strings.TrimSpace(in.NamePrefix)),
			escapeVCardText(strings.TrimSpace(in.NameSuffix)),
		),
	)

	if nick := strings.TrimSpace(in.Nickname); nick != "" {
		lines = append(lines, "NICKNAME:"+escapeVCardText(nick))
	}

	comp := strings.TrimSpace(in.CompanyName)
	dept := strings.TrimSpace(in.Department)
	if comp != "" || dept != "" {
		if dept != "" {
			lines = append(lines, "ORG:"+escapeVCardText(comp)+";"+escapeVCardText(dept))
		} else {
			lines = append(lines, "ORG:"+escapeVCardText(comp))
		}
	}

	if title := strings.TrimSpace(in.JobTitle); title != "" {
		lines = append(lines, "TITLE:"+escapeVCardText(title))
	}
	if role := strings.TrimSpace(in.Role); role != "" {
		lines = append(lines, "ROLE:"+escapeVCardText(role))
	}

	for _, email := range emails {
		lines = append(lines, "EMAIL;TYPE=INTERNET:"+email)
	}

	seenPhones := make(map[string]bool)
	for _, p := range in.Phones {
		num := strings.TrimSpace(p.Number)
		if num == "" {
			continue
		}
		vType := mapVCardPhoneType(p.Type)
		key := vType + "\x00" + num
		if seenPhones[key] {
			continue
		}
		seenPhones[key] = true
		lines = append(lines, "TEL;TYPE="+vType+":"+escapeVCardText(num))
	}

	for _, a := range in.Addresses {
		street := strings.TrimSpace(a.Street)
		city := strings.TrimSpace(a.City)
		state := strings.TrimSpace(a.State)
		postal := strings.TrimSpace(a.PostalCode)
		country := strings.TrimSpace(a.Country)
		if street == "" && city == "" && state == "" && postal == "" && country == "" {
			continue
		}
		aType := mapVCardAddressType(a.Type)
		lines = append(lines, fmt.Sprintf("ADR;TYPE=%s:;;%s;%s;%s;%s;%s",
			aType,
			escapeVCardText(street),
			escapeVCardText(city),
			escapeVCardText(state),
			escapeVCardText(postal),
			escapeVCardText(country),
		))
	}

	if bday := formatBirthdayDate(in.Birthday); bday != "" {
		lines = append(lines, "BDAY:"+bday)
	}

	for _, rawURL := range in.URLs {
		u := strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(rawURL))
		if u != "" {
			lines = append(lines, "URL:"+u)
		}
	}

	if len(in.Categories) > 0 {
		escapedCats := make([]string, 0, len(in.Categories))
		for _, cat := range in.Categories {
			if c := strings.TrimSpace(cat); c != "" {
				escapedCats = append(escapedCats, escapeVCardText(c))
			}
		}
		if len(escapedCats) > 0 {
			lines = append(lines, "CATEGORIES:"+strings.Join(escapedCats, ","))
		}
	}

	if note := htmlToPlainText(in.Notes); note != "" {
		lines = append(lines, "NOTE:"+escapeVCardText(note))
	}

	if len(in.Photo) > 0 && len(in.Photo) <= MaxContactPhotoBytes {
		photoType := strings.ToUpper(strings.TrimSpace(in.PhotoType))
		if photoType == "" {
			photoType = detectPhotoType("", "", in.Photo)
		}
		lines = append(lines, fmt.Sprintf("PHOTO;ENCODING=b;TYPE=%s:%s", photoType, base64.StdEncoding.EncodeToString(in.Photo)))
	}

	lines = append(lines, "END:VCARD")

	folded := make([]string, len(lines))
	for i, l := range lines {
		folded[i] = foldVCardLine(l)
	}
	return []byte(strings.Join(folded, "\r\n") + "\r\n"), uid
}

func resolveContactFN(in RawContact, validEmails []string) string {
	if dn := strings.TrimSpace(in.DisplayName); dn != "" {
		return dn
	}
	full := strings.TrimSpace(strings.TrimSpace(in.GivenName) + " " + strings.TrimSpace(in.Surname))
	if full != "" {
		return full
	}
	if len(validEmails) > 0 {
		return validEmails[0]
	}
	if comp := strings.TrimSpace(in.CompanyName); comp != "" {
		return comp
	}
	return "Unnamed Contact"
}

func cleanEmails(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, entry := range raw {
		e := strings.TrimSpace(entry)
		if len(e) >= 5 && strings.EqualFold(e[:5], "SMTP:") {
			e = strings.TrimSpace(e[5:])
		}
		if e == "" || strings.HasPrefix(e, "/") {
			continue
		}
		at := strings.IndexByte(e, '@')
		if at <= 0 || at >= len(e)-1 || strings.IndexByte(e[at+1:], '@') != -1 {
			continue
		}
		invalidChar := false
		for _, r := range e {
			if unicode.IsSpace(r) || unicode.IsControl(r) {
				invalidChar = true
				break
			}
		}
		if invalidChar {
			continue
		}
		lower := strings.ToLower(e)
		if seen[lower] {
			continue
		}
		seen[lower] = true
		out = append(out, e)
	}
	return out
}

func mapVCardPhoneType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "businessphone", "businessphone2", "companymainphone", "work", "work,voice":
		return "WORK,VOICE"
	case "homephone", "homephone2", "home", "home,voice":
		return "HOME,VOICE"
	case "mobilephone", "carphone", "cell", "cell,voice":
		return "CELL,VOICE"
	case "businessfax", "otherfax", "work,fax":
		return "WORK,FAX"
	case "homefax", "home,fax":
		return "HOME,FAX"
	case "othertelephone", "primaryphone", "callback", "telex", "ttytddphone", "voice":
		return "VOICE"
	case "pager":
		return "PAGER"
	default:
		if raw != "" && strings.Contains(raw, ",") {
			return strings.ToUpper(strings.TrimSpace(raw))
		}
		return "VOICE"
	}
}

func mapVCardAddressType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "business", "work":
		return "WORK"
	case "home":
		return "HOME"
	case "other":
		return "OTHER"
	default:
		return "OTHER"
	}
}

func formatBirthdayDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Extract calendar date directly so local timezone offsets (e.g. +03:00) never shift the day.
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		if _, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return s[:10]
		}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Format("2006-01-02")
	}
	return ""
}

func escapeVCardText(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "\r\n", `\n`)
	s = strings.ReplaceAll(s, "\r", `\n`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, ";", `\;`)
	s = strings.ReplaceAll(s, ",", `\,`)
	return s
}

func foldVCardLine(line string) string {
	if len(line) <= 75 {
		return line
	}
	var out strings.Builder
	limit := 75
	curBytes := 0
	for _, r := range line {
		rLen := utf8.RuneLen(r)
		if rLen < 0 {
			rLen = 1
		}
		if curBytes > 0 && curBytes+rLen > limit {
			out.WriteString("\r\n ")
			limit = 74
			curBytes = 0
		}
		out.WriteRune(r)
		curBytes += rLen
	}
	return out.String()
}

func htmlToPlainText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = stripHTMLBlockElement(s, "style")
	s = stripHTMLBlockElement(s, "script")
	s = stripHTMLBlockElement(s, "head")

	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '<' {
			if end := findTagClose(s, i); end != -1 {
				tag := strings.ToLower(strings.TrimSpace(s[i+1 : end]))
				tagName := tag
				if sp := strings.IndexAny(tagName, " \t\r\n/"); sp != -1 {
					tagName = tagName[:sp]
				}
				switch {
				case strings.HasPrefix(tag, "br"):
					out.WriteByte('\n')
				case strings.HasPrefix(tag, "/p"), strings.HasPrefix(tag, "/div"), strings.HasPrefix(tag, "/li"), strings.HasPrefix(tag, "/tr"),
					strings.HasPrefix(tag, "/h1"), strings.HasPrefix(tag, "/h2"), strings.HasPrefix(tag, "/h3"),
					strings.HasPrefix(tag, "/h4"), strings.HasPrefix(tag, "/h5"), strings.HasPrefix(tag, "/h6"):
					out.WriteByte('\n')
				case tagName == "li":
					out.WriteString("\n- ")
				}
				i = end + 1
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}

	plain := html.UnescapeString(out.String())
	plain = strings.ReplaceAll(plain, "\r\n", "\n")
	plain = strings.ReplaceAll(plain, "\r", "\n")
	rawLines := strings.Split(plain, "\n")
	cleanLines := make([]string, 0, len(rawLines))
	blankRun := 0
	for _, l := range rawLines {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			blankRun++
			if blankRun <= 1 && len(cleanLines) > 0 {
				cleanLines = append(cleanLines, "")
			}
			continue
		}
		blankRun = 0
		cleanLines = append(cleanLines, trimmed)
	}
	return strings.TrimSpace(strings.Join(cleanLines, "\n"))
}

func findTagClose(s string, start int) int {
	if start+1 >= len(s) {
		return -1
	}
	next := s[start+1]
	isTagStart := next == '/' || next == '!' || next == '?' || (next >= 'a' && next <= 'z') || (next >= 'A' && next <= 'Z')
	if !isTagStart {
		return -1
	}
	for i := start + 2; i < len(s); i++ {
		if s[i] == '>' {
			return i
		}
		if s[i] == '<' {
			return -1
		}
	}
	return -1
}

func stripHTMLBlockElement(s, elem string) string {
	openTag := "<" + elem
	closeTag := "</" + elem + ">"
	for {
		lower := strings.ToLower(s)
		start := strings.Index(lower, openTag)
		if start == -1 {
			return s
		}
		after := start + len(openTag)
		if after < len(lower) && lower[after] != '>' && lower[after] != ' ' && lower[after] != '\t' && lower[after] != '\r' && lower[after] != '\n' {
			// Avoid matching prefixes like <header> when looking for <head>.
			return s[:after] + stripHTMLBlockElement(s[after:], elem)
		}
		end := strings.Index(lower[after:], closeTag)
		if end == -1 {
			tagEnd := strings.IndexByte(lower[after:], '>')
			if tagEnd == -1 {
				return s
			}
			s = s[:start] + s[after+tagEnd+1:]
			continue
		}
		s = s[:start] + s[after+end+len(closeTag):]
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
		Entries []xmlContactEntry `xml:"Entry"`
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
