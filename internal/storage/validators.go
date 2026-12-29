package storage

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	objectKeyRe  = regexp.MustCompile(`^[A-Za-z0-9_/!.*'() &$=@;:+,?-]+$`)
	bucketNameRe = regexp.MustCompile(`^[A-Za-z0-9_!.*'() &$=@;:+,?-]{1,100}$`)
	sizeRe       = regexp.MustCompile(`(?i)^([0-9]+(?:\.[0-9]+)?)(gb|mb|kb|b)$`)
	codingsRe    = regexp.MustCompile("^[ \\t]*(?:[!#$%&'*+.^_`|~0-9A-Za-z-]+[ \\t]*)?(?:,[ \\t]*(?:[!#$%&'*+.^_`|~0-9A-Za-z-]+[ \\t]*)?)*$")
)

const (
	icebergSuffix = "--table-s3" // reserved for analytics buckets
	emptyFolder   = ".emptyFolderPlaceholder"
	maxUserMeta   = 1 << 20
)

func validKey(k string) error {
	if !objectKeyRe.MatchString(k) {
		return errInvalidKey(k)
	}
	return nil
}

func parseSize(s string) (int64, error) {
	m := sizeRe.FindStringSubmatch(s)
	if m == nil {
		return 0, errInvalidRequest("Invalid file size format, hint: use 20GB / 20MB / 30KB / 3B")
	}
	f, _ := strconv.ParseFloat(m[1], 64)
	unit := map[string]float64{"GB": 1e9, "MB": 1e6, "KB": 1e3, "B": 1}[strings.ToUpper(m[2])]
	return clampInt(math.Floor(f*unit + 0.5)), nil
}

const (
	token  = "[!#$%&'*+.^_`|~0-9A-Za-z-]+"
	quoted = `"(?:[\t\x20\x21\x23-\x5b\x5d-\x7e\x{80}-\x{ff}]|\\[\t\x20-\x7e\x{80}-\x{ff}])*"`
)

var (
	mediaRe = regexp.MustCompile(`^[\t ]*(` + token + `)/(` + token + `)[\t ]*`)
	paramRe = regexp.MustCompile(`^;[\t ]*(?:` + token + `=(?:` + quoted + `|` + token + `)[\t ]*)?`)
)

func mediaType(s string, wildcard bool) string {
	m := mediaRe.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	typ, sub := strings.ToLower(m[1]), strings.ToLower(m[2])
	if strings.Contains(typ, "*") || (strings.Contains(sub, "*") && (!wildcard || sub != "*")) {
		return ""
	}
	for rest := s[len(m[0]):]; rest != ""; {
		p := paramRe.FindString(rest)
		if p == "" {
			return ""
		}
		rest = rest[len(p):]
	}
	return typ + "/" + sub
}

func normalizeMimes(in []string) ([]string, error) {
	out := []string{}
	for _, m := range in {
		n := ""
		if len(m) <= 1000 {
			n = mediaType(m, true)
		}
		if n == "" {
			return nil, errInvalidMime(m)
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out, nil
}

func checkMime(mime string, allowed []string) error {
	got := mediaType(mime, false)
	if got == "" {
		return newErr(415, "InvalidMimeType", "invalid_mime_type", "Invalid Content-Type header")
	}
	any := got[:strings.IndexByte(got, '/')+1] + "*"
	for _, a := range allowed {
		if n := mediaType(a, true); n == got || n == any || a == got || a == any {
			return nil
		}
	}
	return errInvalidMime(mime)
}

func validHeaderValue(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

func contentEncoding(v string) (string, error) {
	if v == "" {
		return "", nil
	}
	if !validHeaderValue(v) || !codingsRe.MatchString(v) {
		return "", errInvalidParam("contentEncoding", "")
	}
	return normalizeEncoding(v), nil
}

// normalizeEncoding drops codings that only describe the transfer.
func normalizeEncoding(v string) string {
	var keep []string
	for _, c := range strings.Split(v, ",") {
		c = strings.TrimSpace(c)
		if c != "" && !strings.EqualFold(c, "aws-chunked") && !strings.EqualFold(c, "identity") {
			keep = append(keep, c)
		}
	}
	return strings.Join(keep, ", ")
}

// X-Robots-Tag

const (
	robotSimple = `all|noindex|nofollow|none|nosnippet|indexifembedded|notranslate|noimageindex`
	robotParam  = `max-snippet|max-image-preview|max-video-preview|unavailable_after`
	robotAgent  = `[a-zA-Z0-9_.*/-]+`
)

var (
	robotSimpleRe = regexp.MustCompile(`^(?:` + robotSimple + `)$`)
	robotParamRe  = regexp.MustCompile(`^(` + robotParam + `):\s*(.*)$`)
	robotAgentRe  = regexp.MustCompile(`^` + robotAgent + `$`)
	robotDateRe   = regexp.MustCompile(`^(?:` + robotAgent + `\s*:\s*)?unavailable_after:\s*[^,\s]`)
	robotNextRe   = regexp.MustCompile(`,\s*(?:` + robotSimple + `|` + robotParam + `|` + robotAgent + `\s*:|,|$)`)
)

func validRobots(value string) error {
	bad := func(format string, a ...any) error {
		return newErr(400, "InvalidRequest", "invalid_x_robots_tag", "Invalid X-Robots-Tag header: "+fmt.Sprintf(format, a...))
	}
	if robotSimpleRe.MatchString(value) {
		return nil
	}
	if !validHeaderValue(value) {
		return bad("X-Robots-Tag header contains invalid characters")
	}
	rest := strings.TrimSpace(value)
	if rest == "" {
		return bad("X-Robots-Tag header value must be a non-empty string")
	}
	directive := func(p string) (bool, error) {
		m := robotParamRe.FindStringSubmatch(p)
		if m == nil {
			return robotSimpleRe.MatchString(p), nil
		}
		v := strings.TrimSpace(m[2])
		if v == "" {
			return true, bad(`X-Robots-Tag rule "%s" requires a value`, m[1])
		}
		switch m[1] {
		case "max-image-preview":
			if v != "none" && v != "standard" && v != "large" {
				return true, bad(`X-Robots-Tag "max-image-preview" value must be one of: none, standard, large, got: "%s"`, v)
			}
		case "unavailable_after":
			if !looksLikeDate(v) {
				return true, bad(`X-Robots-Tag "unavailable_after" value must be a valid date, got: "%s"`, v)
			}
		default:
			if n, err := strconv.ParseInt(v, 10, 64); err != nil || n < -1 || v[0] == '+' {
				return true, bad(`X-Robots-Tag "%s" value must be an integer >= -1, got: "%s"`, m[1], v)
			}
		}
		return true, nil
	}
	for rest != "" {
		part := ""
		if m := robotDateRe.FindString(rest); m != "" {
			// Dates may contain commas: stop only before another rule.
			end := len(rest)
			if ix := robotNextRe.FindStringIndex(rest[len(m):]); ix != nil {
				end = len(m) + ix[0]
			}
			part, rest = rest[:end], strings.TrimPrefix(rest[end:], ",")
		} else {
			part, rest, _ = strings.Cut(rest, ",")
			part = strings.TrimSpace(part)
		}
		rest = strings.TrimSpace(rest)
		if part == "" {
			return bad("X-Robots-Tag header contains empty rule")
		}
		if ok, err := directive(part); err != nil || ok {
			if err != nil {
				return err
			}
			continue
		}
		agent, rule, found := strings.Cut(part, ":")
		if !found {
			return bad(`Invalid X-Robots-Tag rule: "%s"`, part)
		}
		agent, rule = strings.TrimSpace(agent), strings.TrimSpace(rule)
		if !robotAgentRe.MatchString(agent) {
			return bad(`Invalid X-Robots-Tag user agent: "%s"`, agent)
		}
		if rule == "" {
			return bad(`X-Robots-Tag user agent "%s" has no rules specified`, agent)
		}
		if ok, err := directive(rule); err != nil {
			return err
		} else if !ok {
			return bad(`Invalid X-Robots-Tag rule: "%s"`, rule)
		}
	}
	return nil
}

func looksLikeDate(s string) bool {
	if parseExpires(s) != nil {
		return true
	}
	for _, l := range []string{time.RFC3339, time.RFC850, time.RFC1123, time.RFC1123Z, time.RFC822, time.RFC822Z, time.ANSIC,
		time.UnixDate, "02 Jan 2006 15:04:05 MST", "2 Jan 2006", "Jan 2, 2006", "January 2, 2006", "2006-01-02", "2006-01-02 15:04:05",
		"2006-01-02T15:04:05", "2006", "2006-01", "01/02/2006", "Monday, 02-Jan-06 15:04:05 MST"} {
		if _, err := time.Parse(l, s); err == nil {
			return true
		}
	}
	return false
}

var expiresLayouts = []string{http.TimeFormat, "Monday, 02-Jan-06 15:04:05 GMT", time.ANSIC,
	"Mon, 2 Jan 2006 15:04:05 GMT", "Mon, 2 Jan 2006 15:04:05 UTC", "Mon, 2 Jan 2006 15:04:05 -0700",
	"2 Jan 2006 15:04:05 GMT", "2 Jan 2006 15:04:05 UTC", "2 Jan 2006 15:04:05 -0700",
	"2006-01-02", time.RFC3339Nano, "2006-01-02T15:04:05Z0700"}

// parseExpires reads an Expires header, also in the relaxed forms S3 clients send.
func parseExpires(s string) *time.Time {
	s = strings.TrimSpace(s)
	for _, l := range expiresLayouts {
		if t, err := time.Parse(l, s); err == nil {
			t = t.UTC()
			return &t
		}
	}
	return nil
}

func httpDate(t time.Time) string { return t.UTC().Format(http.TimeFormat) }

// parseUserMeta reads x-metadata: base64 of a JSON value, ignored if broken.
func parseUserMeta(h string) json.RawMessage {
	h = strings.NewReplacer("-", "+", "_", "/", "=", "", "\n", "", " ", "").Replace(h)
	b, err := b64.DecodeString(strings.NewReplacer("+", "-", "/", "_").Replace(h))
	if err != nil || !json.Valid(b) {
		return nil
	}
	return b
}
