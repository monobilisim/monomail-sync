package dav

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

func (c *Client) ListAddressBooks(ctx context.Context, homeURL string) ([]Collection, error) {
	resolvedHome, err := c.resolveSameOriginHTTPS(c.baseURL, homeURL)
	if err != nil {
		return nil, err
	}

	body := []byte(`<?xml version="1.0" encoding="utf-8"?>
<D:propfind xmlns:D="DAV:">
  <D:prop>
    <D:displayname/>
    <D:resourcetype/>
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
		return nil, fmt.Errorf("%w: invalid addressbook list multistatus", ErrConnectionFailed)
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
		}
		if !isAB {
			continue
		}
		cols = append(cols, Collection{
			Href:          resolvedHref,
			DisplayName:   dn,
			IsCalendar:    isCal,
			IsAddressBook: true,
		})
	}
	return cols, nil
}

func (c *Client) EnsureAddressBook(ctx context.Context, homeURL, displayName string, isDefault, isSuggested bool) (Collection, error) {
	resolvedHome, err := c.resolveSameOriginHTTPS(c.baseURL, homeURL)
	if err != nil {
		return Collection{}, err
	}

	existing, err := c.ListAddressBooks(ctx, resolvedHome)
	if err != nil {
		return Collection{}, err
	}

	if isDefault {
		if col, ok := matchCollection(existing, "Contacts"); ok {
			return col, nil
		}
		if len(existing) > 0 {
			return existing[0], nil
		}
		displayName = "Contacts"
	} else if isSuggested {
		if col, ok := matchCollection(existing, "Emailed Contacts"); ok {
			return col, nil
		}
	}

	cleanName := sanitizeCollectionName(displayName)
	if cleanName == "" {
		return Collection{}, fmt.Errorf("%w: addressbook display name is required", ErrInvalidInput)
	}
	altName := cleanName + " (Contacts)"

	if col, ok := matchCollection(existing, cleanName, altName); ok {
		return col, nil
	}

	col, status, err := c.mkAddressBook(ctx, resolvedHome, cleanName)
	if err == nil {
		return col, nil
	}
	if status == http.StatusMethodNotAllowed || status == http.StatusConflict {
		col, retryStatus, retryErr := c.mkAddressBook(ctx, resolvedHome, altName)
		if retryErr == nil {
			return col, nil
		}
		if retryStatus == http.StatusMethodNotAllowed || retryStatus == http.StatusConflict {
			return Collection{}, fmt.Errorf("%w: addressbook collection collision", ErrConflict)
		}
		return Collection{}, retryErr
	}
	return Collection{}, err
}

func (c *Client) mkAddressBook(ctx context.Context, homeURL, name string) (Collection, int, error) {
	targetURL, err := joinCollectionURL(homeURL, name)
	if err != nil {
		return Collection{}, 0, err
	}
	body := []byte(`<?xml version="1.0" encoding="utf-8"?>
<D:mkcol xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav">
  <D:set>
    <D:prop>
      <D:resourcetype>
        <D:collection/>
        <C:addressbook/>
      </D:resourcetype>
      <D:displayname>` + xmlEscape(name) + `</D:displayname>
    </D:prop>
  </D:set>
</D:mkcol>`)

	resp, _, err := c.doRequest(ctx, "MKCOL", targetURL, body, map[string]string{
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
		return Collection{}, resp.StatusCode, fmt.Errorf("%w: mkcol http %d", ErrConnectionFailed, resp.StatusCode)
	}
	return Collection{
		Href:          targetURL,
		DisplayName:   name,
		IsAddressBook: true,
	}, resp.StatusCode, nil
}

func (c *Client) ListContactUIDs(ctx context.Context, colHref string) (map[string]struct{}, error) {
	resolvedCol, err := c.resolveSameOriginHTTPS(c.baseURL, colHref)
	if err != nil {
		return nil, err
	}

	reportBody := []byte(`<?xml version="1.0" encoding="utf-8"?>
<C:addressbook-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav">
  <D:prop>
    <D:getetag/>
    <C:address-data/>
  </D:prop>
  <C:filter test="anyof">
    <C:prop-filter name="UID"/>
    <C:prop-filter name="FN"/>
  </C:filter>
</C:addressbook-query>`)

	resp, raw, err := c.report(ctx, resolvedCol, "1", reportBody)
	if err != nil {
		if errors.Is(err, errResponseTooLarge) {
			return c.listCollectionHrefUIDs(ctx, resolvedCol, ".vcf")
		}
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("%w: http 401", ErrAuthFailed)
	}
	if isReportFallbackStatus(resp.StatusCode) {
		return c.listCollectionHrefUIDs(ctx, resolvedCol, ".vcf")
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: http 404", ErrNotFound)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusMultiStatus {
		return nil, fmt.Errorf("%w: addressbook report http %d", ErrConnectionFailed, resp.StatusCode)
	}

	ms, err := parseMultistatus(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid addressbook report multistatus", ErrConnectionFailed)
	}

	uids := make(map[string]struct{})
	for _, r := range ms.Responses {
		if href := strings.TrimSpace(r.Href); href != "" {
			if _, resErr := c.resolveSameOriginHTTPS(resolvedCol, href); resErr != nil {
				continue
			}
		}
		addHrefStemUID(uids, r.Href, ".vcf")
		for _, ps := range r.PropStats {
			if !propStatOK(ps.Status) {
				continue
			}
			if ps.Prop.AddressData != "" {
				for _, uid := range extractUIDsFromComponentData(ps.Prop.AddressData) {
					uids[uid] = struct{}{}
				}
			}
		}
	}
	return uids, nil
}

func (c *Client) PutContact(ctx context.Context, colHref, uid string, vcard []byte) (created bool, err error) {
	return c.putResource(ctx, colHref, uid, ".vcf", "text/vcard; charset=utf-8", vcard)
}
