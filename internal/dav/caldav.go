package dav

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

func (c *Client) ListCalendars(ctx context.Context, homeURL string) ([]Collection, error) {
	resolvedHome, err := c.resolveSameOriginHTTPS(c.baseURL, homeURL)
	if err != nil {
		return nil, err
	}

	body := []byte(`<?xml version="1.0" encoding="utf-8"?>
<D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">
  <D:prop>
    <D:displayname/>
    <D:resourcetype/>
    <C:supported-calendar-component-set/>
  </D:prop>
</D:propfind>`)

	resp, raw, err := c.propfind(ctx, resolvedHome, "1", body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("%w: http 401", ErrAuthFailed)
	}
	if resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w: http 403", ErrForbidden)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: http 404", ErrNotFound)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusMultiStatus {
		return nil, fmt.Errorf("%w: http %d", ErrConnectionFailed, resp.StatusCode)
	}

	ms, err := parseMultistatus(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid calendar list multistatus", ErrConnectionFailed)
	}

	var cols []Collection
	for _, r := range ms.Responses {
		href := strings.TrimSpace(r.Href)
		if href == "" {
			continue
		}
		resolvedHref, resErr := c.resolveSameOriginHTTPS(resolvedHome, href)
		if resErr != nil {
			continue
		}
		if sameURLPath(resolvedHref, resolvedHome) {
			continue
		}
		var dn string
		var isCal, isAB bool
		var hasComponentSet, supportsVEVENT bool
		for _, ps := range r.PropStats {
			if !propStatOK(ps.Status) {
				continue
			}
			if ps.Prop.DisplayName != "" {
				dn = strings.TrimSpace(ps.Prop.DisplayName)
			}
			if ps.Prop.ResourceType.Calendar != nil {
				isCal = true
			}
			if ps.Prop.ResourceType.AddressBook != nil {
				isAB = true
			}
			if ps.Prop.SupportedCalendarComponentSet != nil && len(ps.Prop.SupportedCalendarComponentSet.Comps) > 0 {
				hasComponentSet = true
				for _, comp := range ps.Prop.SupportedCalendarComponentSet.Comps {
					if strings.EqualFold(strings.TrimSpace(comp.Name), "VEVENT") {
						supportsVEVENT = true
						break
					}
				}
			}
		}
		if !isCal {
			continue
		}
		if hasComponentSet && !supportsVEVENT {
			continue
		}
		cols = append(cols, Collection{
			Href:          resolvedHref,
			DisplayName:   dn,
			IsCalendar:    true,
			IsAddressBook: isAB,
		})
	}
	return cols, nil
}

func (c *Client) EnsureCalendar(ctx context.Context, homeURL, displayName string, isDefault bool) (Collection, error) {
	resolvedHome, err := c.resolveSameOriginHTTPS(c.baseURL, homeURL)
	if err != nil {
		return Collection{}, err
	}

	existing, err := c.ListCalendars(ctx, resolvedHome)
	if err != nil {
		return Collection{}, err
	}

	if isDefault {
		if col, ok := matchCollection(existing, "Calendar"); ok {
			return col, nil
		}
		if len(existing) > 0 {
			return existing[0], nil
		}
		displayName = "Calendar"
	}

	cleanName := sanitizeCollectionName(displayName)
	if cleanName == "" {
		return Collection{}, fmt.Errorf("%w: calendar display name is required", ErrInvalidInput)
	}
	altName := cleanName + " (Calendar)"

	if col, ok := matchCollection(existing, cleanName, altName); ok {
		return col, nil
	}

	col, status, err := c.mkCalendar(ctx, resolvedHome, cleanName)
	if err == nil {
		return col, nil
	}
	if status == http.StatusMethodNotAllowed || status == http.StatusConflict {
		col, retryStatus, retryErr := c.mkCalendar(ctx, resolvedHome, altName)
		if retryErr == nil {
			return col, nil
		}
		if retryStatus == http.StatusMethodNotAllowed || retryStatus == http.StatusConflict {
			return Collection{}, fmt.Errorf("%w: calendar collection collision", ErrConflict)
		}
		return Collection{}, retryErr
	}
	return Collection{}, err
}

func (c *Client) mkCalendar(ctx context.Context, homeURL, name string) (Collection, int, error) {
	targetURL, err := joinCollectionURL(homeURL, name)
	if err != nil {
		return Collection{}, 0, err
	}
	body := []byte(`<?xml version="1.0" encoding="utf-8"?>
<C:mkcalendar xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">
  <D:set>
    <D:prop>
      <D:displayname>` + xmlEscape(name) + `</D:displayname>
    </D:prop>
  </D:set>
</C:mkcalendar>`)

	resp, _, err := c.doRequest(ctx, "MKCALENDAR", targetURL, body, map[string]string{
		"Content-Type": "application/xml; charset=utf-8",
	}, true)
	if err != nil {
		return Collection{}, 0, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return Collection{}, resp.StatusCode, fmt.Errorf("%w: http 401", ErrAuthFailed)
	}
	if resp.StatusCode == http.StatusForbidden {
		return Collection{}, resp.StatusCode, fmt.Errorf("%w: http 403", ErrForbidden)
	}
	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusConflict {
		return Collection{}, resp.StatusCode, fmt.Errorf("%w: http %d", ErrConflict, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Collection{}, resp.StatusCode, fmt.Errorf("%w: mkcalendar http %d", ErrConnectionFailed, resp.StatusCode)
	}
	return Collection{
		Href:        targetURL,
		DisplayName: name,
		IsCalendar:  true,
	}, resp.StatusCode, nil
}

func (c *Client) ListCalendarUIDs(ctx context.Context, colHref string) (map[string]struct{}, error) {
	resolvedCol, err := c.resolveSameOriginHTTPS(c.baseURL, colHref)
	if err != nil {
		return nil, err
	}

	reportBody := []byte(`<?xml version="1.0" encoding="utf-8"?>
<C:calendar-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">
  <D:prop>
    <D:getetag/>
    <C:calendar-data/>
  </D:prop>
  <C:filter>
    <C:comp-filter name="VCALENDAR"/>
  </C:filter>
</C:calendar-query>`)

	resp, raw, err := c.report(ctx, resolvedCol, "1", reportBody)
	if err != nil {
		if errors.Is(err, errResponseTooLarge) {
			return c.listCollectionHrefUIDs(ctx, resolvedCol, ".ics")
		}
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("%w: http 401", ErrAuthFailed)
	}
	if isReportFallbackStatus(resp.StatusCode) {
		return c.listCollectionHrefUIDs(ctx, resolvedCol, ".ics")
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: http 404", ErrNotFound)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusMultiStatus {
		return nil, fmt.Errorf("%w: calendar report http %d", ErrConnectionFailed, resp.StatusCode)
	}

	ms, err := parseMultistatus(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid calendar report multistatus", ErrConnectionFailed)
	}

	uids := make(map[string]struct{})
	for _, r := range ms.Responses {
		if href := strings.TrimSpace(r.Href); href != "" {
			if _, resErr := c.resolveSameOriginHTTPS(resolvedCol, href); resErr != nil {
				continue
			}
		}
		addHrefStemUID(uids, r.Href, ".ics")
		for _, ps := range r.PropStats {
			if !propStatOK(ps.Status) {
				continue
			}
			if ps.Prop.CalendarData != "" {
				for _, uid := range extractUIDsFromComponentData(ps.Prop.CalendarData) {
					uids[uid] = struct{}{}
				}
			}
		}
	}
	return uids, nil
}

func isReportFallbackStatus(code int) bool {
	return code == http.StatusForbidden ||
		code == http.StatusMethodNotAllowed ||
		code == http.StatusRequestEntityTooLarge ||
		code == http.StatusInternalServerError ||
		code == http.StatusNotImplemented ||
		code == http.StatusInsufficientStorage
}

func (c *Client) listCollectionHrefUIDs(ctx context.Context, colURL, ext string) (map[string]struct{}, error) {
	body := []byte(`<?xml version="1.0" encoding="utf-8"?>
<D:propfind xmlns:D="DAV:">
  <D:prop>
    <D:getetag/>
    <D:resourcetype/>
  </D:prop>
</D:propfind>`)

	resp, raw, err := c.propfind(ctx, colURL, "1", body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("%w: http 401", ErrAuthFailed)
	}
	if resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w: http 403", ErrForbidden)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: http 404", ErrNotFound)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusMultiStatus {
		return nil, fmt.Errorf("%w: propfind http %d", ErrConnectionFailed, resp.StatusCode)
	}

	ms, err := parseMultistatus(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid propfind multistatus", ErrConnectionFailed)
	}

	uids := make(map[string]struct{})
	for _, r := range ms.Responses {
		href := strings.TrimSpace(r.Href)
		if href == "" {
			continue
		}
		resolvedHref, resErr := c.resolveSameOriginHTTPS(colURL, href)
		if resErr != nil {
			continue
		}
		if sameURLPath(resolvedHref, colURL) {
			continue
		}
		isCol := false
		for _, ps := range r.PropStats {
			if propStatOK(ps.Status) && ps.Prop.ResourceType.Collection != nil {
				isCol = true
				break
			}
		}
		if isCol {
			continue
		}
		addHrefStemUID(uids, href, ext)
	}
	return uids, nil
}

func (c *Client) PutCalendarEvent(ctx context.Context, colHref, uid string, ics []byte) (created bool, err error) {
	return c.putResource(ctx, colHref, uid, ".ics", "text/calendar; charset=utf-8", ics)
}

func (c *Client) putResource(ctx context.Context, colHref, uid, ext, contentType string, payload []byte) (bool, error) {
	if strings.TrimSpace(uid) == "" {
		return false, fmt.Errorf("%w: uid is required", ErrInvalidInput)
	}
	if len(payload) == 0 {
		return false, fmt.Errorf("%w: empty payload", ErrInvalidInput)
	}
	resolvedCol, err := c.resolveSameOriginHTTPS(c.baseURL, colHref)
	if err != nil {
		return false, err
	}
	targetURL, err := joinResourceURL(resolvedCol, ResourceHash(uid)+ext)
	if err != nil {
		return false, err
	}

	resp, _, err := c.doRequest(ctx, http.MethodPut, targetURL, payload, map[string]string{
		"Content-Type":  contentType,
		"If-None-Match": "*",
	}, true)
	if err != nil {
		return false, err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		return true, nil
	case http.StatusPreconditionFailed:
		return false, nil
	case http.StatusUnauthorized:
		return false, fmt.Errorf("%w: http 401", ErrAuthFailed)
	case http.StatusForbidden:
		return false, fmt.Errorf("%w: http 403", ErrForbidden)
	case http.StatusNotFound:
		return false, fmt.Errorf("%w: http 404", ErrNotFound)
	case http.StatusConflict:
		return false, fmt.Errorf("%w: http 409", ErrConflict)
	default:
		return false, fmt.Errorf("%w: put http %d", ErrConnectionFailed, resp.StatusCode)
	}
}

// ZimbraCollectionPath returns the decoded calendar path of colHref relative to homeURL,
// falling back to "Calendar" when the relative path cannot be derived.
func ZimbraCollectionPath(homeURL, colHref string) string {
	trimmedCol := strings.TrimSpace(colHref)
	if trimmedCol == "" {
		return "Calendar"
	}
	uCol, err := url.Parse(trimmedCol)
	if err != nil {
		return "Calendar"
	}
	colPath := strings.TrimRight(uCol.Path, "/")
	if colPath == "" {
		return "Calendar"
	}

	if trimmedHome := strings.TrimSpace(homeURL); trimmedHome != "" {
		if uHome, hErr := url.Parse(trimmedHome); hErr == nil {
			homePath := strings.TrimRight(uHome.Path, "/")
			if colPath == homePath {
				return "Calendar"
			}
			prefix := homePath + "/"
			if strings.HasPrefix(colPath, prefix) {
				if rel := strings.Trim(strings.TrimPrefix(colPath, prefix), "/"); rel != "" {
					return rel
				}
				return "Calendar"
			}
		}
	}

	if uCol.Scheme == "" && !strings.HasPrefix(uCol.Path, "/") {
		if rel := strings.Trim(colPath, "/"); rel != "" {
			return rel
		}
	}
	if last := decodedLastSegment(trimmedCol); last != "" {
		return last
	}
	return "Calendar"
}

func (c *Client) PutCalendarEventZimbraREST(ctx context.Context, calendarPath string, ics []byte) error {
	if c.username == "" {
		return fmt.Errorf("%w: username is required for Zimbra REST upload", ErrInvalidInput)
	}
	if len(ics) == 0 {
		return fmt.Errorf("%w: empty ICS payload", ErrInvalidInput)
	}
	if containsControlChar(calendarPath) {
		return fmt.Errorf("%w: calendar path contains control characters", ErrInvalidInput)
	}
	trimmed := strings.Trim(strings.TrimSpace(calendarPath), "/")
	if trimmed == "" {
		return fmt.Errorf("%w: calendar path is required", ErrInvalidInput)
	}
	parts := strings.Split(trimmed, "/")
	escapedParts := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || strings.Contains(p, "\\") {
			return fmt.Errorf("%w: invalid calendar path segment", ErrInvalidInput)
		}
		escapedParts = append(escapedParts, url.PathEscape(p))
	}

	targetURL := fmt.Sprintf("https://%s/home/%s/%s?fmt=ics&resolve=skip",
		c.parsedBase.Host,
		url.PathEscape(c.username),
		strings.Join(escapedParts, "/"),
	)

	resp, _, err := c.doRequest(ctx, http.MethodPost, targetURL, ics, map[string]string{
		"Content-Type": "text/calendar; charset=utf-8",
	}, true)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		return nil
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: http 401", ErrAuthFailed)
	case http.StatusForbidden:
		return fmt.Errorf("%w: http 403", ErrForbidden)
	case http.StatusNotFound:
		return fmt.Errorf("%w: http 404", ErrNotFound)
	case http.StatusConflict:
		return fmt.Errorf("%w: http 409", ErrConflict)
	default:
		return fmt.Errorf("%w: zimbra rest post http %d", ErrConnectionFailed, resp.StatusCode)
	}
}
