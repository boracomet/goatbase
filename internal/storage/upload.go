package storage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"strings"

	"github.com/google/uuid"
)

// incoming is a file on its way in, with what its request said about it.
type incoming struct {
	fileMeta
	body     io.Reader
	userMeta json.RawMessage
	robots   string
	expires  string
	declared int64 // Content-Length, -1 when unknown
	minimum  int64 // lower bound of the file size inside a form, or -1
}

// sizeCap fails once more than the limit has been read, so that nothing
// larger is ever stored.
type sizeCap struct {
	r    io.Reader
	left int64
}

func (l *sizeCap) Read(p []byte) (int, error) {
	if int64(len(p)) > l.left+1 {
		p = p[:l.left+1]
	}
	n, err := l.r.Read(p)
	if l.left -= int64(n); l.left < 0 {
		return 0, errTooLarge("object")
	}
	return n, err
}

// limitFor is the largest object the bucket and the server accept.
func (s *Server) limitFor(b *bucket) int64 {
	if b.SizeLimit != nil {
		return min(*b.SizeLimit, s.cfg.FileSizeLimit)
	}
	return s.cfg.FileSizeLimit
}

const formOverhead = 8 << 10 // boundaries, part headers and small fields

func (q *request) readUpload(b *bucket, key string) (*incoming, error) {
	h := q.r.Header
	in := &incoming{robots: h.Get("X-Robots-Tag"), declared: q.r.ContentLength, minimum: -1}
	if in.robots != "" {
		if err := validRobots(in.robots); err != nil {
			return nil, err
		}
	}
	limit, folder := q.s.limitFor(b), strings.HasSuffix(key, emptyFolder)
	if folder {
		limit = 0
	}
	allowed := func() error {
		if len(b.Mimes) == 0 || folder {
			return nil
		}
		return checkMime(in.mime, b.Mimes)
	}
	ct := h.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := q.readForm(in, ct); err != nil {
			return nil, err
		}
		if err := allowed(); err != nil {
			return nil, err
		}
		in.body = &sizeCap{in.body, limit}
		return in, nil
	}
	if in.mime = ct; ct == "" {
		in.mime = "application/octet-stream"
	}
	if in.cacheControl = h.Get("Cache-Control"); in.cacheControl == "" {
		in.cacheControl = "no-cache"
	}
	enc, err := contentEncoding(strings.Join(h.Values("Content-Encoding"), ", "))
	if err != nil {
		return nil, err
	}
	in.encoding = enc
	if err := allowed(); err != nil {
		return nil, err
	}
	if v := h.Get("X-Metadata"); v != "" {
		in.userMeta = parseUserMeta(v)
	}
	if in.declared > limit {
		return nil, errTooLarge("object")
	}
	in.size = max(in.declared, 0)
	in.body = &sizeCap{q.r.Body, limit}
	return in, nil
}

// readForm reads the fields up to the file, which must come last.
func (q *request) readForm(in *incoming, ct string) error {
	_, params, err := mime.ParseMediaType(ct)
	if err != nil || params["boundary"] == "" {
		return errNoContent("Multipart: Boundary not found")
	}
	mr := multipart.NewReader(q.r.Body, params["boundary"])
	fields := map[string][]string{}
	for {
		p, err := mr.NextRawPart()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errNoContent("")
			}
			return errNoContent("Unexpected end of form")
		}
		name := p.FormName()
		_, isFile := formFileName(p)
		if isFile || p.Header.Get("Content-Type") == "application/octet-stream" {
			if name == "contentEncoding" || len(fields["contentEncoding"]) > 1 {
				return errInvalidParam("contentEncoding", "")
			}
			if in.mime = p.Header.Get("Content-Type"); in.mime == "" {
				in.mime = "application/octet-stream"
			}
			in.body = p
			break
		}
		if len(fields) >= 10 {
			return errNoContent("reach fields limit")
		}
		b, err := io.ReadAll(io.LimitReader(p, maxUserMeta+1))
		if err != nil {
			return errNoContent("Unexpected end of form")
		}
		fields[name] = append(fields[name], string(b))
	}
	first := func(k string) string {
		if len(fields[k]) > 0 {
			return fields[k][0]
		}
		return ""
	}
	if in.encoding, err = contentEncoding(first("contentEncoding")); err != nil {
		return err
	}
	if v := first("contentType"); v != "" {
		in.mime = v
	}
	in.cacheControl = "no-cache"
	if v := first("cacheControl"); v != "" {
		in.cacheControl = "max-age=" + v
	}
	overhead := int64(formOverhead)
	md, ok := fields["metadata"]
	if !ok {
		md, ok = fields["userMetadata"]
	}
	if ok {
		if len(md[0]) > maxUserMeta {
			return errTooLarge("user_metadata")
		}
		overhead += int64(len(md[0]))
		if json.Valid([]byte(md[0])) {
			in.userMeta = json.RawMessage(md[0])
		}
	}
	if in.declared >= 0 {
		in.minimum = max(1, in.declared-overhead)
	}
	return nil
}

func formFileName(p *multipart.Part) (string, bool) {
	_, params, err := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
	if err != nil {
		return "", false
	}
	name, ok := params["filename"]
	return name, ok
}

// authorize asks RLS whether the caller may write the object. The probe uses
// a random version so that parallel ones do not wait for each other.
func (t *dbtx) authorize(caller identity, w write) error {
	w.version = uuid.NewString()
	return t.test(caller, func(t *dbtx) error { _, err := t.writeObject(w); return err })
}

func (q *request) mayUpload(caller identity, w write) error {
	if q.s.lite != nil {
		return q.liteMayUpload(caller, w)
	}
	return q.tx(caller, func(t *dbtx) error { return t.authorize(caller, w) })
}

func probeMeta(in fileMeta, expires string, size int64) map[string]any {
	m := map[string]any{"mimetype": in.mime}
	if size >= 0 {
		m["contentLength"] = size
	}
	if in.encoding != "" {
		m["contentEncoding"] = in.encoding
	}
	if expires != "" {
		m["expires"] = expires
	}
	return m
}

// store authorizes, writes the bytes under a new version and then makes the
// object visible.
func (q *request) store(caller identity, w write, in *incoming) (*object, error) {
	if err := validKey(w.name); err != nil {
		return nil, err
	}
	if w.userMeta = in.userMeta; len(w.userMeta) == 0 {
		w.userMeta = json.RawMessage("{}")
	}
	w.meta = probeMeta(in.fileMeta, in.expires, in.declared)
	err := q.mayUpload(caller, w)
	if isCode(err, "AccessDenied") && in.minimum >= 0 {
		// The length of a form includes its framing, which a policy on the
		// size may refuse although the file itself fits.
		w.meta["contentLength"] = in.minimum
		err = q.mayUpload(caller, w)
	}
	if err != nil {
		return nil, err
	}
	w.version = uuid.NewString()
	c := q.s.contentOf(w.bucket, w.name, w.version)
	m, err := q.s.files.put(q.r.Context(), c, in.body, in.fileMeta)
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			err = errNoContent("Unexpected end of form")
		}
		return nil, err
	}
	w.meta = m.stored()
	if in.expires != "" {
		w.meta["expires"] = in.expires
	}
	if in.robots != "" {
		w.meta["xRobotsTag"] = in.robots
	}
	return q.finish(caller, w, m.size)
}

// finish makes uploaded bytes the current version of the object. The caller's
// rights are checked again under the lock, now with the real metadata.
func (q *request) finish(caller identity, w write, size int64) (*object, error) {
	// The file is complete: a client that hangs up must not undo it.
	ctx := context.WithoutCancel(q.r.Context())
	if q.s.lite != nil {
		done, old, err := q.liteFinish(ctx, caller, w, size)
		return q.settle(ctx, w, done, old, err)
	}
	var done, old *object
	err := q.txCtx(ctx, q.s.super, func(t *dbtx) error {
		if err := t.lockKeys(w.bucket + "/" + w.name); err != nil {
			return err
		}
		b, err := t.bucket(w.bucket, "FOR SHARE")
		if err != nil {
			return err
		}
		if old, err = maybe(t.object(w.bucket, w.name, nil, "FOR UPDATE")); err != nil {
			return err
		}
		if old != nil && old.version() == w.version {
			done, old = old, nil // a repeated completion
			return nil
		}
		if size > q.s.limitFor(b) {
			return errTooLarge("object")
		}
		if old != nil && !w.upsert {
			return errKeyExists(w.name)
		}
		if err := t.authorize(caller, w); err != nil {
			return err
		}
		w.upsert = true
		done, err = t.writeObject(w)
		return err
	})
	return q.settle(ctx, w, done, old, err)
}

// settle removes the bytes that lost: the new ones after an error, otherwise
// those of the replaced object.
func (q *request) settle(ctx context.Context, w write, done, old *object, err error) (*object, error) {
	if err != nil {
		q.discard(ctx, w.bucket, w.name, w.version)
		return nil, err
	}
	if old != nil {
		q.dropContent(ctx, old)
	}
	return done, nil
}

// discard deletes bytes that never became an object. A commit whose answer
// got lost still counts, so the table decides.
func (q *request) discard(ctx context.Context, bucket, name, version string) {
	ctx = context.WithoutCancel(ctx)
	used := true
	check := func(t *dbtx) error {
		return t.QueryRow(t.ctx, "SELECT EXISTS (SELECT 1 FROM storage.objects WHERE"+currentRow+"AND version=$3)", bucket, name, version).Scan(&used)
	}
	var err error
	if q.s.lite != nil {
		used, err = q.liteUsed(ctx, bucket, name, version)
	} else {
		err = q.txCtx(ctx, q.s.super, check)
	}
	if err == nil && !used {
		err = q.s.files.remove(ctx, []content{q.s.contentOf(bucket, name, version)})
	}
	if err != nil {
		slog.Warn("storage: unused content left behind", "bucket", bucket, "version", version, "err", err)
	}
}

// dropContent deletes the bytes of rows that are gone. Failing only leaves
// unused files, so the request still succeeds.
func (q *request) dropContent(ctx context.Context, gone ...*object) {
	if len(gone) == 0 {
		return
	}
	if err := q.s.files.remove(context.WithoutCancel(ctx), q.s.contents(gone)); err != nil {
		slog.Warn("storage: unused content left behind", "err", err)
	}
}

func (q *request) superBucket(id string) (*bucket, error) { return q.bucketAs(q.s.super, id) }

func (q *request) bucketAs(who identity, id string) (b *bucket, err error) {
	if q.s.lite != nil {
		return q.liteBucket(who, id)
	}
	err = q.tx(who, func(t *dbtx) (err error) { b, err = t.bucket(id, ""); return })
	return b, err
}

func (q *request) uploadFrom(caller identity, owner *string, upsert bool) (*object, error) {
	b, err := q.superBucket(q.bucket)
	if err != nil {
		return nil, err
	}
	in, err := q.readUpload(b, q.key)
	if err != nil {
		return nil, err
	}
	return q.store(caller, write{bucket: q.bucket, name: q.key, owner: owner, upsert: upsert}, in)
}

type uploaded struct {
	Key     string  `json:"Key"`
	ID      *string `json:"Id,omitempty"`
	Version string  `json:"version"`
}

func (q *request) createObject() error {
	return q.putObject(q.r.Header.Get("X-Upsert") == "true")
}
func (q *request) updateObject() error { return q.putObject(true) }

func (q *request) putObject(upsert bool) error {
	o, err := q.uploadFrom(q.id, q.id.owner, upsert)
	if err != nil {
		return err
	}
	return q.json(uploaded{q.bucket + "/" + q.key, o.ID, o.version()})
}

func (q *request) uploadSigned() error {
	t, err := q.s.verifyURL(q.query.str("token"), q.bucket+"/"+q.key, scopeUpload)
	if err != nil {
		return err
	}
	o, err := q.uploadFrom(q.s.super, t.owner, t.upsert)
	if err != nil {
		return err
	}
	return q.json(uploaded{q.bucket + "/" + q.key, nil, o.version()})
}
