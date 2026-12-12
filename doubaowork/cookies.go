package main

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// cookieRecord is one persisted Doubao session cookie.
type cookieRecord struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	Domain  string `json:"domain"`
	Path    string `json:"path"`
	Expires int64  `json:"expires,omitempty"`
	Secure  bool   `json:"secure,omitempty"`
}

func normalizeCookieDomain(domain, fallbackHost string) string {
	d := strings.ToLower(strings.TrimSpace(domain))
	if d == "" {
		return strings.ToLower(strings.TrimSpace(fallbackHost))
	}
	if !strings.HasPrefix(d, ".") {
		return "." + d
	}
	return d
}

func normalizeCookiePath(path string) string {
	p := strings.TrimSpace(path)
	if p == "" || !strings.HasPrefix(p, "/") {
		return "/"
	}
	return p
}

// parseSetCookieHeaders reads Set-Cookie lines from a host HTTP response.
func parseSetCookieHeaders(headers http.Header, requestURL string, now time.Time) []cookieRecord {
	var values []string
	for k, v := range headers {
		if strings.EqualFold(k, "Set-Cookie") {
			values = append(values, v...)
		}
	}
	if len(values) == 0 {
		return nil
	}
	var host string
	if u, err := url.Parse(requestURL); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	out := make([]cookieRecord, 0, len(values))
	for _, raw := range values {
		rec, ok := parseOneSetCookie(raw, host, now)
		if ok {
			out = append(out, rec)
		}
	}
	return out
}

func parseOneSetCookie(raw, fallbackHost string, now time.Time) (cookieRecord, bool) {
	parts := strings.Split(raw, ";")
	if len(parts) == 0 {
		return cookieRecord{}, false
	}
	name, value, found := strings.Cut(parts[0], "=")
	name = strings.TrimSpace(name)
	value = strings.TrimSpace(value)
	if !found || name == "" {
		return cookieRecord{}, false
	}
	rec := cookieRecord{
		Name:   name,
		Value:  value,
		Domain: strings.ToLower(strings.TrimSpace(fallbackHost)),
		Path:   "/",
	}
	hasMaxAge := false
	for _, attr := range parts[1:] {
		attr = strings.TrimSpace(attr)
		if attr == "" {
			continue
		}
		k, v, hasVal := strings.Cut(attr, "=")
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch k {
		case "domain":
			if hasVal && v != "" {
				rec.Domain = normalizeCookieDomain(v, fallbackHost)
			}
		case "path":
			if hasVal && v != "" {
				rec.Path = normalizeCookiePath(v)
			}
		case "secure":
			rec.Secure = true
		case "max-age":
			if hasVal {
				if sec, err := strconv.ParseInt(v, 10, 64); err == nil {
					hasMaxAge = true
					if sec <= 0 {
						rec.Expires = 1
					} else {
						rec.Expires = now.Unix() + sec
					}
				}
			}
		case "expires":
			if hasVal && !hasMaxAge {
				if t, err := parseCookieExpires(v); err == nil {
					rec.Expires = t.Unix()
				}
			}
		}
	}
	return rec, true
}

func parseCookieExpires(v string) (time.Time, error) {
	layouts := []string{
		time.RFC1123,
		time.RFC1123Z,
		"Mon, 02-Jan-2006 15:04:05 MST",
		"Mon, 2-Jan-2006 15:04:05 MST",
		"Mon, 02 Jan 2006 15:04:05 GMT",
		"Mon, 2 Jan 2006 15:04:05 GMT",
		time.RFC850,
		time.ANSIC,
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, http.ErrNoCookie
}

func cookieKey(c cookieRecord) string {
	return c.Name + "\x00" + strings.ToLower(c.Domain) + "\x00" + normalizeCookiePath(c.Path)
}

func cookieExpired(c cookieRecord, now time.Time) bool {
	return c.Expires > 0 && c.Expires <= now.Unix()
}

// mergeCookies applies Set-Cookie updates onto an existing cookie slice,
// replacing matching (name, domain, path) records and dropping expired ones.
func mergeCookies(existing, updates []cookieRecord, now time.Time) []cookieRecord {
	byKey := make(map[string]cookieRecord, len(existing)+len(updates))
	for _, c := range existing {
		if c.Name == "" || cookieExpired(c, now) {
			continue
		}
		c.Path = normalizeCookiePath(c.Path)
		c.Domain = strings.ToLower(strings.TrimSpace(c.Domain))
		byKey[cookieKey(c)] = c
	}
	for _, c := range updates {
		if c.Name == "" {
			continue
		}
		c.Path = normalizeCookiePath(c.Path)
		c.Domain = strings.ToLower(strings.TrimSpace(c.Domain))
		k := cookieKey(c)
		if cookieExpired(c, now) || (c.Value == "" && c.Expires == 1) {
			delete(byKey, k)
			continue
		}
		if c.Value == "" {
			delete(byKey, k)
			continue
		}
		byKey[k] = c
	}
	out := make([]cookieRecord, 0, len(byKey))
	for _, c := range byKey {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].Domain != out[j].Domain {
			return out[i].Domain < out[j].Domain
		}
		return out[i].Path < out[j].Path
	})
	return out
}

func cookieDomainMatches(cookieDomain, reqHost string) bool {
	cd := strings.ToLower(strings.TrimSpace(cookieDomain))
	rh := strings.ToLower(strings.TrimSpace(reqHost))
	if cd == "" || rh == "" {
		return true
	}
	if strings.HasPrefix(cd, ".") {
		bare := cd[1:]
		return rh == bare || strings.HasSuffix(rh, cd)
	}
	return rh == cd
}

func cookiePathMatches(cookiePath, reqPath string) bool {
	cp := normalizeCookiePath(cookiePath)
	rp := reqPath
	if rp == "" {
		rp = "/"
	}
	if cp == "/" || rp == cp {
		return true
	}
	if strings.HasSuffix(cp, "/") {
		return strings.HasPrefix(rp, cp)
	}
	return strings.HasPrefix(rp, cp+"/")
}

// cookieHeaderFor formats the Cookie header for an outbound request URL.
func cookieHeaderFor(cookies []cookieRecord, rawURL string, now time.Time) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	path := u.Path
	isHTTPS := strings.EqualFold(u.Scheme, "https")
	var matched []cookieRecord
	for _, c := range cookies {
		if c.Name == "" || c.Value == "" || cookieExpired(c, now) {
			continue
		}
		if c.Secure && !isHTTPS {
			continue
		}
		if !cookieDomainMatches(c.Domain, host) {
			continue
		}
		if !cookiePathMatches(c.Path, path) {
			continue
		}
		matched = append(matched, c)
	}
	// Prefer more specific path and domain first (RFC 6265 order), deduplicating
	// duplicate names so upstream never sees conflicting values for one cookie.
	sort.SliceStable(matched, func(i, j int) bool {
		if len(matched[i].Path) != len(matched[j].Path) {
			return len(matched[i].Path) > len(matched[j].Path)
		}
		if len(matched[i].Domain) != len(matched[j].Domain) {
			return len(matched[i].Domain) > len(matched[j].Domain)
		}
		return matched[i].Name < matched[j].Name
	})
	seen := make(map[string]struct{}, len(matched))
	pairs := make([]string, 0, len(matched))
	for _, c := range matched {
		if _, dup := seen[c.Name]; dup {
			continue
		}
		seen[c.Name] = struct{}{}
		pairs = append(pairs, c.Name+"="+c.Value)
	}
	return strings.Join(pairs, "; ")
}

func findCookie(cookies []cookieRecord, names ...string) string {
	for _, want := range names {
		for _, c := range cookies {
			if c.Name == want && strings.TrimSpace(c.Value) != "" {
				return c.Value
			}
		}
	}
	return ""
}

func earliestSessionExpiry(cookies []cookieRecord) int64 {
	var best int64
	for _, c := range cookies {
		switch c.Name {
		case "sessionid", "sessionid_ss", "sid_tt":
			if c.Expires > 0 && (best == 0 || c.Expires < best) {
				best = c.Expires
			}
		}
	}
	return best
}
