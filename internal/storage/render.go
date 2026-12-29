package storage

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// openDownload finds the content of an object and applies the conditional
// and range headers of the request.
func (q *request) openAsset(o *object) (*asset, error) {
	h := q.r.Header
	c := conditions{ifMatch: headerPtr(h, "If-Match"), ifNoneMatch: headerPtr(h, "If-None-Match"),
		ifModified: headerPtr(h, "If-Modified-Since"), ifUnmodified: headerPtr(h, "If-Unmodified-Since"), rng: h.Get("Range")}
	a, err := q.s.files.get(q.r.Context(), q.s.contentOf(o.BucketID, o.Name, o.version()), c)
	if err != nil {
		return nil, err
	}
	a.orStored(o.meta())
	return a, nil
}

// send copies the body; once headers are out, a failure can only cut the
// connection.
func (q *request) send(status int, length int64, body io.ReadCloser) error {
	if length >= 0 && status != 304 {
		q.w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	}
	q.w.WriteHeader(status)
	if body == nil {
		return nil
	}
	defer body.Close()
	if q.r.Method == http.MethodHead {
		return nil
	}
	if _, err := io.CopyBuffer(struct{ io.Writer }{q.w}, body, make([]byte, 32<<10)); err != nil {
		panic(http.ErrAbortHandler)
	}
	return nil
}

func (q *request) renderAsset(o *object, expires string) error {
	a, err := q.openAsset(o)
	if isCode(err, "NoSuchKey") {
		q.w.Header().Set("Cache-Control", "no-store")
	}
	if err != nil {
		return err
	}
	q.assetHeaders(o, a.fileMeta, a.status, expires, "", nil)
	q.disposition()
	if a.contentRange != "" {
		q.w.Header().Set("Content-Range", a.contentRange)
	}
	return q.send(a.status, a.length, a.body)
}

func safeType(ct string) string {
	// Pages must not run on the API's origin.
	if strings.Contains(strings.ToLower(ct), "text/html") {
		return "text/plain"
	}
	return ct
}

func (q *request) assetHeaders(o *object, m fileMeta, status int, expires, vary string, transformations []string) {
	h := q.w.Header()
	h.Set("Accept-Ranges", "bytes")
	if ct := safeType(m.mime); ct != "" {
		setSafe(h, "Content-Type", ct)
	}
	if m.etag != "" {
		h.Set("ETag", m.etag)
	}
	robots := metaString(o.meta(), "xRobotsTag")
	if robots == "" || validRobots(robots) != nil {
		robots = "none"
	}
	h.Set("X-Robots-Tag", robots)
	q.encodingHeaders(m.encoding, vary)
	if !m.modified.IsZero() {
		h.Set("Last-Modified", httpDate(m.modified))
	}
	if expires != "" {
		h.Set("Expires", expires)
		if hasDirective(m.cacheControl, "no-transform") {
			h.Set("Cache-Control", "no-transform")
		}
	} else {
		cc := m.cacheControl
		if e := q.r.Header.Get("If-None-Match"); e != "" && status != 304 && (m.etag == "" || !matchesETag(e, m.etag, false, false)) {
			cc = addDirective(cc, "stale-while-revalidate=30")
		}
		setSafe(h, "Cache-Control", cc)
	}
	if len(transformations) > 0 {
		h.Set("X-Transformations", strings.Join(transformations, ","))
	}
}

// setSafe drops values that cannot be sent as a header.
func setSafe(h http.Header, k, v string) {
	if v != "" && validHeaderValue(v) {
		h.Set(k, v)
	}
}

// encodingHeaders lets a gateway that would decode the body ask for the
// encoding under another name.
func (q *request) encodingHeaders(encoding, vary string) {
	h := q.w.Header()
	if encoding != "" {
		name := "Content-Encoding"
		if q.r.Header.Get("Sb-Encoding-Protocol") == "opaque-v1" {
			name = "Sb-Content-Encoding"
		}
		setSafe(h, name, encoding)
		if vary != "" {
			vary += ", "
		}
		vary += "sb-encoding-protocol"
	}
	if vary != "" {
		h.Add("Vary", vary)
	}
}

func directives(v string) []string {
	var out []string
	in, start := false, 0
	for i := 0; i <= len(v); i++ {
		if i == len(v) || (v[i] == ',' && !in) {
			if d := strings.TrimSpace(v[start:i]); d != "" {
				name, _, _ := strings.Cut(d, "=")
				out = append(out, strings.ToLower(strings.TrimSpace(name)))
			}
			start = i + 1
			continue
		}
		switch {
		case v[i] == '\\' && in:
			i++
		case v[i] == '"':
			in = !in
		}
	}
	return out
}

func hasDirective(v, name string) bool { return slices.Contains(directives(v), name) }

func addDirective(v, d string) string {
	name, _, _ := strings.Cut(d, "=")
	if hasDirective(v, name) {
		return v
	}
	if v == "" {
		return d
	}
	return v + ", " + d
}

var headerToken = regexp.MustCompile("^[!#$%&'*+\\-.^_`|~0-9A-Za-z]+$")

func (q *request) disposition() {
	name := q.query.opt("download")
	if name == nil {
		return
	}
	if *name == "" {
		q.w.Header().Set("Content-Disposition", "attachment;")
		return
	}
	plain := strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' {
			return '_'
		}
		return r
	}, *name)
	if !headerToken.MatchString(plain) {
		plain = `"` + plain + `"`
	}
	q.w.Header().Set("Content-Disposition", "attachment; filename="+plain+"; filename*=UTF-8''"+encodeComponent(*name, ""))
}

// encodeComponent percent-encodes like encodeURIComponent, keeping only
// unreserved characters and those in also.
func encodeComponent(s, also string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("-_.~!", c) >= 0 || strings.IndexByte(also, c) >= 0 {
			b.WriteByte(c)
		} else {
			b.WriteString("%" + strings.ToUpper(strconv.FormatUint(uint64(c)|0x100, 16)[1:]))
		}
	}
	return b.String()
}

// storedMeta is the file metadata of a row, as HEAD and info report it.
func storedMeta(row map[string]any) (m fileMeta, length int64, status int) {
	m = fileMeta{mime: metaString(row, "mimetype"), cacheControl: metaString(row, "cacheControl"), encoding: metaString(row, "contentEncoding"),
		etag: metaString(row, "eTag"), size: -1}
	if n, ok := metaInt(row, "size"); ok {
		m.size = n
	}
	if t, err := time.Parse(time.RFC3339Nano, metaString(row, "lastModified")); err == nil {
		m.modified = t
	}
	length, status = -1, 200
	if n, ok := metaInt(row, "contentLength"); ok {
		length = n
	}
	if n, ok := metaInt(row, "httpStatusCode"); ok && n >= 200 && n < 600 {
		status = int(n)
	}
	return m, length, status
}

func (q *request) renderHead(o *object) error {
	segs, err := transformFrom(q.numericQuery()).segments(false)
	if err != nil {
		return err
	}
	m, length, status := storedMeta(o.meta())
	q.assetHeaders(o, m, 304, "", "", segs) // 304: the GET-only directive stays out
	if e := q.r.Header.Get("If-None-Match"); e != "" && (m.etag == "" || !matchesETag(e, m.etag, false, false)) {
		setSafe(q.w.Header(), "Cache-Control", addDirective(m.cacheControl, "must-revalidate"))
	}
	return q.send(status, length, nil)
}

type infoBody struct {
	ID             *string         `json:"id"`
	Name           string          `json:"name"`
	Version        *string         `json:"version"`
	BucketID       string          `json:"bucket_id"`
	Size           *int64          `json:"size"`
	ContentType    *string         `json:"content_type"`
	CacheControl   *string         `json:"cache_control"`
	Encoding       *string         `json:"content_encoding"`
	ETag           *string         `json:"etag"`
	Metadata       json.RawMessage `json:"metadata"`
	LastModified   *jsTime         `json:"last_modified"`
	Created        *jsTime         `json:"created_at"`
	ArchivedAt     *jsTime         `json:"archived_at"`
	IsDeleteMarker *bool           `json:"is_delete_marker"`
	IsVersioned    *bool           `json:"is_versioned"`
}

func (q *request) renderInfo(o *object) error {
	segs, err := transformFrom(q.numericQuery()).segments(false)
	if err != nil {
		return err
	}
	m, _, _ := storedMeta(o.meta())
	opt := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	b := infoBody{ID: o.ID, Name: o.Name, Version: o.Version, BucketID: o.BucketID, ContentType: opt(m.mime), CacheControl: opt(m.cacheControl),
		Encoding: opt(m.encoding), ETag: opt(m.etag), Metadata: o.UserMetadata, LastModified: o.Updated, Created: o.Created,
		ArchivedAt: o.ArchivedAt, IsDeleteMarker: o.IsDeleteMarker, IsVersioned: o.IsVersioned}
	if m.size >= 0 {
		b.Size = &m.size
	}
	h := q.w.Header()
	if m.etag != "" {
		h.Set("ETag", m.etag)
	}
	if !m.modified.IsZero() {
		h.Set("Last-Modified", httpDate(m.modified))
	}
	setSafe(h, "Cache-Control", m.cacheControl)
	if len(segs) > 0 {
		h.Set("X-Transformations", strings.Join(segs, ","))
	}
	return q.json(b)
}

// numericQuery applies the transformation schema to a query that was not
// validated against it, ignoring what does not fit.
func (q *request) numericQuery() values {
	out := values{}
	for _, p := range transformProps {
		if v, ok := q.query[p.name]; ok {
			if c, msg := p.s.check("querystring", v); msg == "" {
				out[p.name] = c
			}
		}
	}
	return out
}
