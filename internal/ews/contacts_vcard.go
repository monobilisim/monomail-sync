package ews

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"html"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func DeterministicContactUID(itemID string) string {
	sum := sha256.Sum256([]byte(itemID))
	return fmt.Sprintf("ews-contact-%x", sum[:12])
}

func ContactToVCard3(in RawContact) ([]byte, string) {
	uid := strings.TrimSpace(in.UID)
	if uid == "" {
		uid = DeterministicContactUID(in.ID)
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

	if note := formatContactNotes(in); note != "" {
		lines = append(lines, "NOTE:"+escapeVCardText(note))
	}

	if len(in.Photo) > 0 && len(in.Photo) <= MaxContactPhotoBytes {
		photoType := sanitizeVCardParamToken(in.PhotoType, false)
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

func formatContactNotes(in RawContact) string {
	if in.notesPlainText {
		return normalizePlainNote(in.Notes)
	}
	if in.NotesIsHTML || looksLikeHTML(in.Notes) {
		return htmlToPlainText(in.Notes)
	}
	return normalizePlainNote(in.Notes)
}

func normalizePlainNote(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.TrimSpace(s)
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
		if e == "" || strings.ContainsAny(e, "/:;,\\") {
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
		if sanitized := sanitizeVCardParamToken(raw, true); sanitized != "" && strings.Contains(raw, ",") {
			return sanitized
		}
		return "VOICE"
	}
}

func sanitizeVCardParamToken(raw string, allowComma bool) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if !allowComma {
		for i := 0; i < len(s); i++ {
			if !isVCardParamChar(s[i]) {
				return ""
			}
		}
		return s
	}
	parts := strings.Split(s, ",")
	clean := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		for i := 0; i < len(p); i++ {
			if !isVCardParamChar(p[i]) {
				return ""
			}
		}
		clean = append(clean, p)
	}
	return strings.Join(clean, ",")
}

func isVCardParamChar(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-'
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

func looksLikeHTML(s string) bool {
	if !strings.ContainsRune(s, '<') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '<' {
			continue
		}
		end := findTagClose(s, i)
		if end == -1 {
			continue
		}
		inner := strings.TrimSpace(s[i+1 : end])
		if strings.HasPrefix(inner, "!--") || strings.HasPrefix(inner, "!DOCTYPE") || strings.HasPrefix(inner, "!doctype") {
			return true
		}
		name := strings.TrimPrefix(inner, "/")
		if sp := strings.IndexAny(name, " \t\r\n/"); sp != -1 {
			name = name[:sp]
		}
		switch strings.ToLower(name) {
		case "html", "head", "style", "script", "body", "div", "p", "br", "span",
			"ul", "ol", "li", "table", "tr", "td", "th", "b", "strong", "i", "em", "u",
			"a", "h1", "h2", "h3", "h4", "h5", "h6", "font", "meta":
			return true
		}
		i = end
	}
	return false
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
				if sp := strings.IndexAny(tagName, " \t\r\n"); sp != -1 {
					tagName = tagName[:sp]
				}
				tagName = strings.TrimSuffix(tagName, "/")
				switch {
				case tagName == "br":
					out.WriteByte('\n')
				case tagName == "p" || tagName == "div":
					if s := out.String(); len(s) > 0 && s[len(s)-1] != '\n' {
						out.WriteByte('\n')
					}
				case tagName == "/p", tagName == "/div", tagName == "/li", tagName == "/tr", tagName == "/header",
					tagName == "/h1", tagName == "/h2", tagName == "/h3",
					tagName == "/h4", tagName == "/h5", tagName == "/h6":
					if s := out.String(); len(s) > 0 && s[len(s)-1] != '\n' {
						out.WriteByte('\n')
					}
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
	if start+2 >= len(s) {
		return -1
	}
	i := start + 1
	if s[i] == '!' {
		if strings.HasPrefix(s[i:], "!--") {
			if end := strings.Index(s[i+3:], "-->"); end != -1 {
				return i + 3 + end + 2
			}
			return -1
		}
		i++
	} else if s[i] == '?' || s[i] == '/' {
		i++
	}
	if i >= len(s) || !isASCIIAlpha(s[i]) {
		return -1
	}
	i++
	for i < len(s) && isTagNameChar(s[i]) {
		i++
	}
	if i >= len(s) {
		return -1
	}
	// Tag name must terminate with whitespace, '/', or '>' so emails like <ayse@mono.tr> are never treated as tags.
	switch s[i] {
	case '>':
		return i
	case '/', ' ', '\t', '\r', '\n':
	default:
		return -1
	}
	for ; i < len(s); i++ {
		if s[i] == '>' {
			return i
		}
		if s[i] == '<' {
			return -1
		}
	}
	return -1
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isTagNameChar(b byte) bool {
	return isASCIIAlpha(b) || (b >= '0' && b <= '9') || b == ':' || b == '-'
}

func stripHTMLBlockElement(s, elem string) string {
	openTag := "<" + elem
	closeTag := "</" + elem + ">"
	var out strings.Builder
	pos := 0
	for pos < len(s) {
		start := indexASCIIFold(s, openTag, pos)
		if start == -1 {
			if pos == 0 {
				return s
			}
			out.WriteString(s[pos:])
			break
		}
		after := start + len(openTag)
		if after < len(s) && s[after] != '>' && s[after] != '/' && s[after] != ' ' && s[after] != '\t' && s[after] != '\r' && s[after] != '\n' {
			// Advance iteratively past prefix mismatches like <header> when looking for <head>.
			out.WriteString(s[pos:after])
			pos = after
			continue
		}
		out.WriteString(s[pos:start])
		openEnd := strings.IndexByte(s[after:], '>')
		if openEnd == -1 {
			out.WriteByte(s[start])
			pos = start + 1
			continue
		}
		bodyStart := after + openEnd + 1
		if openEnd > 0 && s[after+openEnd-1] == '/' {
			pos = bodyStart
			continue
		}
		end := indexASCIIFold(s, closeTag, bodyStart)
		if end == -1 {
			pos = bodyStart
			continue
		}
		pos = end + len(closeTag)
	}
	return out.String()
}

func indexASCIIFold(s, needle string, from int) int {
	n := len(needle)
	if n == 0 {
		return from
	}
	for i := from; i+n <= len(s); i++ {
		if equalASCIIFold(s[i:i+n], needle) {
			return i
		}
	}
	return -1
}

func equalASCIIFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca := a[i]
		cb := b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
