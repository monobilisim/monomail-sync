package ews

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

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

		if (upperName == "ATTENDEE" || upperName == "ORGANIZER") && len(stack) > 0 && stack[len(stack)-1] != "VALARM" {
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
		contributedEvent := false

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
							contributedEvent = true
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
		if !contributedEvent {
			return nil, fmt.Errorf("exception ICS at index %d has no VEVENT with RECURRENCE-ID", idx)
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
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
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
			b.WriteString(startTime.Format("20060102"))
			b.WriteString("\r\n")
			if !hasEnd || !endTime.After(startTime) {
				endTime = startTime.AddDate(0, 0, 1)
			}
			b.WriteString("DTEND;VALUE=DATE:")
			b.WriteString(endTime.Format("20060102"))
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
			b.WriteString(origTime.Format("20060102"))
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

	if rrule := buildRRULE(it.Recurrence, it.IsAllDayEvent); rrule != "" {
		b.WriteString("RRULE:")
		b.WriteString(rrule)
		b.WriteString("\r\n")
	}

	if it.ReminderIsSet && it.ReminderMinutesBeforeStart != nil && *it.ReminderMinutesBeforeStart >= 0 {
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
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02Z07:00", "2006-01-02"} {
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

func buildRRULE(rec *xmlCalRecurrence, isAllDay bool) string {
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
			if isAllDay {
				parts = append(parts, "UNTIL="+t.Format("20060102"))
			} else {
				parts = append(parts, "UNTIL="+t.UTC().Format("20060102")+"T235959Z")
			}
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
