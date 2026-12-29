package storage

import (
	"context"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// content names the bytes of one object version.
type content struct{ key, version string }

func (c content) path() string {
	if c.version == "" {
		return c.key
	}
	return c.key + "/" + c.version
}

// contentOf is the key below the global bucket: tenant/bucket/name.
func (s *Server) contentOf(bucket, name, version string) content {
	return content{s.cfg.StorageTenant + "/" + bucket + "/" + name, version}
}

func (s *Server) contents(list []*object) []content {
	out := make([]content, len(list))
	for i, o := range list {
		out[i] = s.contentOf(o.BucketID, o.Name, o.version())
	}
	return out
}

// fileMeta is what a backend knows about stored bytes. An empty etag, type or
// cache control means "not recorded" and falls back to the database.
type fileMeta struct {
	mime, cacheControl, encoding, etag string
	size                               int64
	modified                           time.Time
}

type asset struct {
	fileMeta
	status       int // 200, 206 or 304
	contentRange string
	length       int64
	body         io.ReadCloser
}

type conditions struct {
	ifMatch, ifNoneMatch, ifModified, ifUnmodified *string
	rng                                            string
}

type partRef struct {
	Number int
	ETag   string
}

type backend interface {
	put(ctx context.Context, c content, body io.Reader, m fileMeta) (fileMeta, error)
	get(ctx context.Context, c content, cond conditions) (*asset, error)
	head(ctx context.Context, c content) (fileMeta, error)
	// copy keeps the metadata of the source when m is nil.
	copy(ctx context.Context, src, dst content, m *fileMeta) (fileMeta, error)
	remove(ctx context.Context, list []content) error

	createMultipart(ctx context.Context, c content, m fileMeta) (string, error)
	putPart(ctx context.Context, c content, id string, n int, body io.Reader, size int64) (etag string, err error)
	copyPart(ctx context.Context, c content, id string, n int, src content, from, to int64) (etag string, modified time.Time, err error)
	// complete returns the version the assembled bytes were stored under.
	complete(ctx context.Context, c content, id string, parts []partRef) (version string, err error)
	abort(ctx context.Context, c content, id string) error
}

// stored is the metadata column in the order the original serializes it; the
// column is jsonb, so order does not survive anyway.
func (m fileMeta) stored() map[string]any {
	out := map[string]any{"eTag": m.etag, "size": m.size, "mimetype": m.mime, "cacheControl": m.cacheControl,
		"lastModified": iso(m.modified), "contentLength": m.size, "httpStatusCode": 200}
	if m.encoding != "" {
		out["contentEncoding"] = m.encoding
	}
	return out
}

func metaString(m map[string]any, k string) string { s, _ := m[k].(string); return s }

func metaInt(m map[string]any, k string) (int64, bool) {
	switch v := m[k].(type) {
	case float64:
		if v >= 0 && v == math.Trunc(v) {
			return int64(v), true
		}
	case string:
		n, err := strconv.ParseInt(v, 10, 64)
		return n, err == nil && n >= 0
	}
	return 0, false
}

// orStored fills what the backend did not record from the object's row.
func (m *fileMeta) orStored(row map[string]any) {
	if m.mime == "" {
		if m.mime = metaString(row, "mimetype"); m.mime == "" {
			m.mime = "application/octet-stream"
		}
	}
	if m.cacheControl == "" {
		if m.cacheControl = metaString(row, "cacheControl"); m.cacheControl == "" {
			m.cacheControl = "no-cache"
		}
	}
	if m.encoding == "" {
		m.encoding = metaString(row, "contentEncoding")
	}
}

// Conditional requests, RFC 9110 section 13.

func unquoteETag(v string) string {
	v = strings.TrimPrefix(strings.TrimSpace(v), "W/")
	if len(v) > 1 && v[0] == '"' && v[len(v)-1] == '"' {
		return v[1 : len(v)-1]
	}
	return v
}

func matchesETag(cond, etag string, wildcard, strong bool) bool {
	if wildcard && strings.TrimSpace(cond) == "*" {
		return true
	}
	if strong && strings.HasPrefix(etag, "W/") {
		return false
	}
	target := unquoteETag(etag)
	in, start := false, 0
	check := func(v string) bool {
		v = strings.TrimSpace(v)
		return v != "" && v != "*" && (!strong || !strings.HasPrefix(v, "W/")) && unquoteETag(v) == target
	}
	for i := 0; i < len(cond); i++ {
		switch {
		case cond[i] == '"':
			in = !in
		case cond[i] == ',' && !in:
			if check(cond[start:i]) {
				return true
			}
			start = i + 1
		}
	}
	return check(cond[start:])
}

func headerDate(v *string) (time.Time, bool) {
	if v == nil || *v == "" {
		return time.Time{}, false
	}
	t, err := http.ParseTime(*v)
	return t, err == nil
}

// evaluate decides between 200, 206 and 304, or fails with 412 or 416.
func (c conditions) evaluate(m fileMeta) (status int, from, to int64, err error) {
	mod := m.modified.Unix()
	if c.ifMatch != nil {
		if !matchesETag(*c.ifMatch, m.etag, true, true) {
			return 0, 0, 0, errRenderPrecondition()
		}
	} else if t, ok := headerDate(c.ifUnmodified); ok && mod > t.Unix() {
		return 0, 0, 0, errRenderPrecondition()
	}
	if c.ifNoneMatch != nil && *c.ifNoneMatch != "" {
		if matchesETag(*c.ifNoneMatch, m.etag, true, false) {
			return 304, 0, 0, nil
		}
	} else if t, ok := headerDate(c.ifModified); ok && mod <= t.Unix() {
		return 304, 0, 0, nil
	}
	if c.rng != "" {
		from, to, err := parseRange(c.rng, m.size)
		return 206, from, to, err
	}
	return 200, 0, m.size - 1, nil
}

// parseRange reads one byte range and refuses anything else with 416.
func parseRange(h string, size int64) (from, to int64, err error) {
	bad := errRange(size)
	if size <= 0 || len(h) < 6 || !strings.EqualFold(h[:6], "bytes=") {
		return 0, 0, bad
	}
	a, b, found := strings.Cut(h[6:], "-")
	digits := func(s string) (int64, bool) {
		if strings.ContainsFunc(s, func(r rune) bool { return r < '0' || r > '9' }) {
			return 0, false
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil && s != "" {
			return math.MaxInt64, true
		}
		return n, true
	}
	start, ok1 := digits(a)
	end, ok2 := digits(b)
	if !found || !ok1 || !ok2 || (a == "" && b == "") || (a != "" && b != "" && start > end) {
		return 0, 0, bad
	}
	if a == "" {
		start, end = max(0, size-end), size-1
	} else if b == "" || end >= size {
		end = size - 1
	}
	if start >= size {
		return 0, 0, bad
	}
	return start, end, nil
}
