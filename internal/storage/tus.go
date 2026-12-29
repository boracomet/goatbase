package storage

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Resumable uploads: tus 1.0.0 with creation, creation-with-upload, deferred
// length, termination and expiration. Like in the original the data grows in
// the file that later becomes the object, next to <version>.json that says
// what is expected. No row points to it until it is complete.

const (
	tusHeaders = "Authorization, Content-Type, Location, Tus-Extension, Tus-Max-Size, Tus-Resumable, Tus-Version, " +
		"Upload-Concat, Upload-Defer-Length, Upload-Length, Upload-Metadata, Upload-Offset, X-HTTP-Method-Override, " +
		"X-Requested-With, X-Forwarded-Host, X-Forwarded-Proto, Forwarded"
	tusExpiry  = 24 * time.Hour
	tusIdle    = time.Minute
	tusLockFor = 15 * time.Second
)

type tusError struct {
	status int
	body   string
}

func (e *tusError) Error() string { return strings.TrimSpace(e.body) }

var (
	tusNotFound    = &tusError{404, "The file for this url was not found\n"}
	tusGone        = &tusError{410, "The file for this url no longer exists\n"}
	tusTooLong     = &tusError{413, "upload's size exceeded\n"}
	tusTooLarge    = &tusError{413, "Maximum size exceeded\n"}
	tusBadLength   = &tusError{400, "Upload-Length or Upload-Defer-Length header required\n"}
	tusBadOffset   = &tusError{409, "Upload-Offset conflict\n"}
	tusNoOffset    = &tusError{403, "Upload-Offset header required\n"}
	tusNoType      = &tusError{403, "Content-Type header required\n"}
	tusNoConcat    = &tusError{501, "Concatenation extension is not (yet) supported. Disable parallel uploads in the tus client.\n"}
	tusCompleted   = &tusError{400, "Cannot terminate an already completed upload"}
	tusWriteFailed = &tusError{500, "Something went wrong receiving the file\n"}
)

// tusMeta is Upload-Metadata in the order the client sent it.
type tusMeta []tusPair

type tusPair struct {
	key   string
	value *string
}

var (
	tusKeyRe   = regexp.MustCompile(`^[\x00-\x1f!-+\--\x7f]+$`)
	tusValueRe = regexp.MustCompile(`^[A-Za-z0-9+/]*={0,2}$`)
)

func parseTusMeta(s string) (tusMeta, bool) {
	var m tusMeta
	for _, pair := range strings.Split(s, ",") {
		k, v, has := strings.Cut(pair, " ")
		if !tusKeyRe.MatchString(k) || m.has(k) || (has && (len(v)%4 != 0 || !tusValueRe.MatchString(v))) {
			return nil, false
		}
		p := tusPair{key: k}
		if v != "" {
			b, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return nil, false
			}
			d := strings.ToValidUTF8(string(b), "\ufffd")
			p.value = &d
		}
		m = append(m, p)
	}
	return m, true
}

func (m tusMeta) index(k string) int {
	return slices.IndexFunc(m, func(p tusPair) bool { return p.key == k })
}
func (m tusMeta) has(k string) bool { return m.index(k) >= 0 }
func (m tusMeta) str(k string) string {
	if i := m.index(k); i >= 0 {
		return deref(m[i].value)
	}
	return ""
}

func (m *tusMeta) set(k, v string) {
	if i := m.index(k); i >= 0 {
		(*m)[i].value = &v
		return
	}
	*m = append(*m, tusPair{k, &v})
}

func (m tusMeta) String() string {
	out := make([]string, len(m))
	for i, p := range m {
		if out[i] = p.key; p.value != nil {
			out[i] += " " + base64.StdEncoding.EncodeToString([]byte(*p.value))
		}
	}
	return strings.Join(out, ",")
}

func (m tusMeta) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, p := range m {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(encodeJSON(p.key))
		b.WriteByte(':')
		b.Write(encodeJSON(p.value))
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func (m *tusMeta) UnmarshalJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return err
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		p := tusPair{}
		p.key, _ = t.(string)
		if err := dec.Decode(&p.value); err != nil {
			return err
		}
		*m = append(*m, p)
	}
	return nil
}

// tusInfo is <version>.json, as @tus/file-store writes it.
type tusInfo struct {
	ID        string     `json:"id"`
	Metadata  tusMeta    `json:"metadata"`
	Size      *int64     `json:"size,omitempty"`
	Offset    int64      `json:"offset"`
	Created   *time.Time `json:"creation_date"`
	Completed *bool      `json:"completed,omitempty"`
}

func (i *tusInfo) done() bool { return i.Size != nil && i.Offset == *i.Size }

func (i *tusInfo) expired() bool { return i.Created != nil && time.Since(*i.Created) > tusExpiry }

// tusUpload is one tus request about one upload.
type tusUpload struct {
	*request
	signed                bool
	caller                identity
	owner                 *string
	upsert                bool
	bucket, name, version string
	verified              bool
	limits                *bucket
}

func (u *tusUpload) content() content { return u.s.contentOf(u.bucket, u.name, u.version) }

func (u *tusUpload) file() (string, error) {
	file, err := u.s.staging.path(u.content())
	var e *Error
	if errors.As(err, &e) {
		e.Message = strings.Replace(e.Message, u.s.staging.bucket+"/", "", 1)
	}
	return file, err
}

func (u *tusUpload) load() (*tusInfo, error) {
	file, err := u.file()
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(file + ".json")
	if err != nil {
		if errors.Is(notStored(err), fs.ErrNotExist) || isCode(notStored(err), "NoSuchKey") {
			return nil, tusNotFound
		}
		return nil, err
	}
	info := &tusInfo{}
	if err := json.Unmarshal(raw, info); err != nil {
		return nil, err
	}
	fi, err := os.Stat(file)
	if err != nil {
		if isCode(notStored(err), "NoSuchKey") {
			if info.Completed != nil && *info.Completed && info.Size != nil {
				info.Offset = *info.Size // moved to the real backend
				return info, nil
			}
			return nil, tusGone
		}
		return nil, err
	}
	if fi.IsDir() {
		return nil, tusNotFound
	}
	info.Offset = fi.Size()
	if info.Completed == nil {
		done := info.done()
		info.Completed = &done
	}
	return info, nil
}

func (u *tusUpload) save(info *tusInfo) error {
	file, err := u.file()
	if err != nil {
		return err
	}
	rec := *info
	rec.Offset = 0 // the size of the data file counts
	return atomically(file+".json", func(f *os.File) error { _, err := f.Write(encodeJSON(rec)); return err })
}

func (u *tusUpload) drop() error {
	return u.s.staging.remove(context.WithoutCancel(u.r.Context()), []content{u.content()})
}

func (q *request) serveTUS(rest string) {
	u := &tusUpload{request: q}
	if rest == "/sign" || strings.HasPrefix(rest, "/sign/") {
		u.signed, rest = true, rest[5:]
	}
	op, ok := map[string]string{"POST": "upload.create", "PUT": "upload.part", "PATCH": "upload.part", "HEAD": "upload.get", "DELETE": "upload.delete", "OPTIONS": "options"}[q.r.Method]
	if !ok || (rest == "" && q.r.Method != "POST" && q.r.Method != "OPTIONS") {
		notFound(q.w, q.r, q.r.URL.EscapedPath())
		return
	}
	q.op = "storage.tus." + op
	if u.signed {
		q.op += "_signed"
	}
	if q.r.Method != "OPTIONS" {
		mode := authUser
		if u.signed {
			mode = authNone
		}
		if err := q.login(mode); err != nil {
			e := asError(err)
			writeJSON(q.w, e.restStatus(), struct {
				StatusCode string `json:"statusCode"`
				Code       string `json:"code"`
				Error      string `json:"error"`
				Message    string `json:"message"`
			}{strconv.Itoa(e.Status), e.Code, e.Name, e.Message})
			return
		}
		u.caller, u.owner = q.id, q.id.owner
		u.upsert = q.r.Header.Get("X-Upsert") == "true"
	}
	h := q.w.Header()
	h.Set("Tus-Resumable", "1.0.0")
	h.Set("Content-Type", "text/plain;charset=UTF-8")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Expose-Headers", tusHeaders+", Supabase-Object-Id,Supabase-Object-Version-Id")
	if err := u.serve(rest); err != nil {
		u.fail(err)
	}
}

func (u *tusUpload) fail(err error) {
	var t *tusError
	if !errors.As(err, &t) {
		if e := asError(err); e.Code != "InternalError" {
			t = &tusError{e.Status, e.Message}
		} else {
			if u.r.Context().Err() == nil {
				slog.Error("storage", "op", u.op, "err", err)
			}
			t = &tusError{500, "Something went wrong with that request\n"}
		}
	}
	h := u.w.Header()
	h.Set("Connection", "close") // the rest of the body is not wanted
	h.Set("Content-Length", strconv.Itoa(len(t.body)))
	u.w.WriteHeader(t.status)
	if u.r.Method != http.MethodHead {
		_, _ = io.WriteString(u.w, t.body)
	}
}

func canonicalInt(v string) (int64, bool) {
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil && n >= 0 && n < 1<<53 && strconv.FormatInt(n, 10) == v
}

func (u *tusUpload) serve(rest string) error {
	h, out := u.r.Header, u.w.Header()
	if u.r.Method == "OPTIONS" {
		out.Set("Tus-Version", "1.0.0")
		out.Set("Tus-Extension", "creation,creation-with-upload,creation-defer-length,termination,expiration")
		out.Set("Tus-Max-Size", strconv.FormatInt(u.s.cfg.FileSizeLimit, 10))
		out.Set("Access-Control-Allow-Methods", "POST, HEAD, PATCH, OPTIONS, DELETE")
		out.Set("Access-Control-Allow-Headers", tusHeaders+", Authorization, X-Upsert, Upload-Expires, ApiKey, x-signature")
		out.Set("Access-Control-Max-Age", "86400")
		u.noContent()
		return nil
	}
	if h.Get("Tus-Resumable") == "" {
		return &tusError{412, "Tus-Resumable Required\n"}
	}
	var bad []string
	check := func(name string, ok func(string) bool) {
		if v, has := h[http.CanonicalHeaderKey(name)]; has && !ok(strings.Join(v, ", ")) {
			bad = append(bad, name)
		}
	}
	count := func(v string) bool { _, ok := canonicalInt(v); return ok }
	if u.r.Method == "PATCH" {
		check("content-type", func(v string) bool { return v == "application/offset+octet-stream" })
	}
	check("tus-resumable", func(v string) bool { return v == "1.0.0" })
	check("tus-version", func(v string) bool { return v == "1.0.0" })
	check("upload-concat", func(v string) bool { return v == "partial" || strings.HasPrefix(v, "final;") })
	check("upload-defer-length", func(v string) bool { return v == "1" })
	check("upload-length", count)
	check("upload-metadata", func(v string) bool { _, ok := parseTusMeta(v); return ok })
	check("upload-offset", count)
	check("x-forwarded-proto", func(v string) bool { return v == "http" || v == "https" })
	if len(bad) > 0 {
		return &tusError{400, "Invalid " + strings.Join(bad, " ") + "\n"}
	}
	if u.r.Method == "POST" {
		return u.create()
	}
	if u.r.Method == "PUT" {
		return &tusError{404, "Not found\n"}
	}
	if u.r.Method == "HEAD" {
		out.Set("Cache-Control", "no-store")
	}
	if err := u.locate(rest); err != nil {
		return err
	}
	switch u.r.Method {
	case "PATCH":
		return u.patch()
	case "HEAD":
		return u.status()
	}
	return u.terminate()
}

func (u *tusUpload) locate(rest string) error {
	rest = strings.TrimSuffix(rest, "/")
	id := rest[strings.LastIndexByte(rest, '/')+1:]
	if id == "" {
		return tusNotFound
	}
	raw, err := b64.DecodeString(strings.TrimRight(id, "="))
	parts := strings.Split(string(raw), "/")
	if err != nil || len(parts) < 2 {
		return newErr(400, "InvalidUploadId", "", "Invalid upload id")
	}
	u.bucket, u.name, u.version = parts[0], strings.Join(parts[1:len(parts)-1], "/"), parts[len(parts)-1]
	if u.version == "" {
		return newErr(400, "InvalidUploadId", "", "Version not provided")
	}
	if err := u.validName(); err != nil {
		return err
	}
	if _, err := u.file(); err != nil {
		return err
	}
	if uuid.Validate(u.version) != nil {
		return tusNotFound
	}
	return nil
}

func (u *tusUpload) validName() error {
	if !bucketNameRe.MatchString(u.bucket) {
		return errBucketName(u.bucket)
	}
	return validKey(u.name)
}

func (u *tusUpload) verify() error {
	if !u.signed || u.verified {
		return nil
	}
	sig := u.r.Header.Get("X-Signature")
	if sig == "" {
		return errInvalidSignature("Missing x-signature header")
	}
	t, err := u.s.verifyURL(sig, u.bucket+"/"+u.name, scopeUpload)
	if err != nil {
		return err
	}
	u.owner, u.upsert, u.verified = t.owner, t.upsert, true
	return nil
}

func (u *tusUpload) maxSize() (int64, error) {
	if err := u.verify(); err != nil {
		return 0, err
	}
	if u.limits == nil {
		b, err := u.superBucket(u.bucket)
		if err != nil {
			return 0, err
		}
		u.limits = b
	}
	n := u.s.limitFor(u.limits)
	if n == 0 && u.r.Header.Get("Upload-Length") != "0" {
		return 0, tusTooLarge
	}
	return n, nil
}

func userMetaOf(m tusMeta) json.RawMessage {
	if v := m.str("metadata"); json.Valid([]byte(v)) {
		return json.RawMessage(v)
	}
	return nil
}

func (u *tusUpload) mayWrite(m tusMeta, size *int64) error {
	if u.signed {
		return u.verify()
	}
	f := fileMeta{mime: m.str("contentType"), encoding: m.str("contentEncoding")}
	n := int64(-1)
	if size != nil {
		n = *size
	}
	meta := probeMeta(f, "", n)
	if f.mime == "" {
		delete(meta, "mimetype")
	}
	return u.mayUpload(u.caller, write{bucket: u.bucket, name: u.name, owner: u.owner, upsert: u.upsert, meta: meta, userMeta: userMetaOf(m)})
}

var cacheSecondsRe = regexp.MustCompile(`^-?\d+$`)

func (u *tusUpload) create() error {
	h := u.r.Header
	if h.Get("Upload-Concat") != "" {
		return tusNoConcat
	}
	length, deferred := h.Get("Upload-Length"), h.Get("Upload-Defer-Length")
	if (length == "") == (deferred == "") {
		return tusBadLength
	}
	if h.Get("Upload-Metadata") == "" {
		return errInvalidRequest("Metadata header is required")
	}
	meta, _ := parseTusMeta(h.Get("Upload-Metadata"))
	u.bucket, u.name, u.version = meta.str("bucketName"), meta.str("objectName"), uuid.NewString()
	if err := u.validName(); err != nil {
		return err
	}
	limit, err := u.maxSize()
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	open := false
	info := &tusInfo{ID: u.content().path(), Created: &now, Completed: &open}
	if length != "" {
		n, _ := canonicalInt(length)
		if n > limit {
			return tusTooLarge
		}
		info.Size = &n
	}
	enc, err := contentEncoding(meta.str("contentEncoding"))
	if err != nil {
		return err
	}
	if err := u.mayWrite(meta, info.Size); err != nil {
		return err
	}
	if v := meta.str("cacheControl"); cacheSecondsRe.MatchString(v) {
		meta.set("cacheControl", "max-age="+v)
	} else {
		meta.set("cacheControl", "no-cache")
	}
	if m := meta.str("contentType"); m != "" && len(u.limits.Mimes) > 0 {
		if err := checkMime(m, u.limits.Mimes); err != nil {
			return err
		}
	}
	if enc != "" {
		meta.set("contentEncoding", enc)
	} else if i := meta.index("contentEncoding"); i >= 0 {
		meta = slices.Delete(meta, i, i+1)
	}
	info.Metadata = meta
	file, err := u.file()
	if err != nil {
		return err
	}
	unlock, err := u.lock()
	if err != nil {
		return err
	}
	err = func() error {
		defer unlock()
		if err := atomically(file, func(f *os.File) error {
			setMeta(f.Name(), fileMeta{mime: meta.str("contentType"), cacheControl: meta.str("cacheControl"), encoding: enc})
			return nil
		}); err != nil {
			return err
		}
		if err := u.save(info); err != nil {
			return err
		}
		if h.Get("Content-Type") == "application/offset+octet-stream" {
			return u.append(info, limit)
		}
		return nil
	}()
	if err != nil {
		return err
	}
	out := u.w.Header()
	if h.Get("Content-Type") == "application/offset+octet-stream" {
		out.Set("Upload-Offset", strconv.FormatInt(info.Offset, 10))
	}
	if info.done() {
		if err := u.complete(info); err != nil {
			return err
		}
	}
	out.Set("Location", u.location())
	u.w.WriteHeader(201)
	return nil
}

// location is the address of the upload as the client sees it.
func (u *tusUpload) location() string {
	h := u.r.Header
	base := strings.TrimRight(u.s.cfg.PublicURL, "/")
	if base == "" {
		proto, host := orDefault(h.Get("X-Forwarded-Proto"), "http"), orDefault(h.Get("X-Forwarded-Host"), u.r.Host)
		base = proto + "://" + host
	}
	path := strings.TrimRight(h.Get("X-Forwarded-Prefix"), "/") + "/upload/resumable"
	if u.signed {
		path += "/sign"
	}
	return base + path + "/" + b64.EncodeToString([]byte(u.bucket+"/"+u.name+"/"+u.version))
}

// append adds the body to the data file. What arrived before a failure stays
// and can be resumed.
func (u *tusUpload) append(info *tusInfo, limit int64) error {
	room := limit - info.Offset
	if info.Size != nil {
		room = *info.Size - info.Offset
	}
	if u.r.ContentLength > room {
		return tusTooLong
	}
	file, err := u.file()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(info.Offset, io.SeekStart); err != nil {
		return err
	}
	rc := http.NewResponseController(u.w)
	body := io.LimitReader(&idleReader{u.r.Body, rc}, room)
	n, err := io.CopyBuffer(struct{ io.Writer }{f}, struct{ io.Reader }{body}, make([]byte, 64<<10))
	info.Offset += n
	if err != nil {
		return tusWriteFailed
	}
	if u.r.ContentLength < 0 && n == room {
		var one [1]byte
		if k, _ := u.r.Body.Read(one[:]); k > 0 {
			return tusTooLong
		}
	}
	_ = rc.SetReadDeadline(time.Time{})
	if info.done() {
		done := true
		info.Completed = &done
		return u.save(info)
	}
	return nil
}

// idleReader gives up on clients that stop sending.
type idleReader struct {
	r  io.Reader
	rc *http.ResponseController
}

func (i *idleReader) Read(p []byte) (int, error) {
	_ = i.rc.SetReadDeadline(time.Now().Add(tusIdle))
	return i.r.Read(p)
}

func (u *tusUpload) patch() error {
	h := u.r.Header
	if h.Get("Upload-Offset") == "" {
		return tusNoOffset
	}
	if h.Get("Content-Type") == "" {
		return tusNoType
	}
	info, err := u.load()
	if err != nil {
		return err
	}
	if err := u.mayWrite(info.Metadata, info.Size); err != nil {
		return err
	}
	limit, err := u.maxSize()
	if err != nil {
		return err
	}
	unlock, err := u.lock()
	if err != nil {
		return err
	}
	was := false
	err = func() error {
		defer unlock()
		if info, err = u.load(); err != nil {
			return err
		}
		if info.expired() {
			return tusGone
		}
		if at, _ := canonicalInt(h.Get("Upload-Offset")); at != info.Offset {
			return tusBadOffset
		}
		if v := h.Get("Upload-Length"); v != "" {
			n, _ := canonicalInt(v)
			switch {
			case info.Size != nil || n < info.Offset:
				return tusBadLength
			case n > limit:
				return tusTooLarge
			}
			open := false
			info.Size, info.Completed = &n, &open
			if err := u.save(info); err != nil {
				return err
			}
		}
		was = *info.Completed
		return u.append(info, limit)
	}()
	if err != nil {
		return err
	}
	u.w.Header().Set("Upload-Offset", strconv.FormatInt(info.Offset, 10))
	switch {
	case was:
		// A repeated last request: only report what became of it.
		o, err := maybe(u.find(u.s.super, u.bucket, u.name, &u.version))
		if err != nil {
			return err
		}
		if o == nil {
			return errLocked()
		}
		u.completed(o)
	case info.done():
		if err := u.complete(info); err != nil {
			return err
		}
	}
	u.noContent()
	return nil
}

func (u *tusUpload) completed(o *object) {
	h := u.w.Header()
	h.Set("Tus-Complete", "1")
	h.Set("Supabase-Object-Version-Id", u.version)
	if o.ID != nil {
		h.Set("Supabase-Object-Id", *o.ID)
	}
}

// complete turns the finished upload into an object.
func (u *tusUpload) complete(info *tusInfo) error {
	// The client may be gone by now; its upload still counts.
	ctx := context.WithoutCancel(u.r.Context())
	m, err := u.s.staging.head(ctx, u.content())
	if err != nil {
		return err
	}
	m.mime = orDefault(m.mime, orDefault(info.Metadata.str("contentType"), "application/octet-stream"))
	m.cacheControl = orDefault(m.cacheControl, info.Metadata.str("cacheControl"))
	m.encoding = orDefault(m.encoding, info.Metadata.str("contentEncoding"))
	if u.s.files != backend(u.s.staging) {
		if m, err = u.push(ctx, info, m); err != nil {
			return err
		}
	}
	caller := u.caller
	if u.signed {
		caller = u.s.super
	}
	o, err := u.finish(caller, write{bucket: u.bucket, name: u.name, version: u.version, owner: u.owner, meta: m.stored(),
		userMeta: userMetaOf(info.Metadata), upsert: u.upsert}, m.size)
	if err != nil {
		return err
	}
	u.completed(o)
	return nil
}

// push moves a finished upload from the local disk to the real backend.
func (u *tusUpload) push(ctx context.Context, info *tusInfo, m fileMeta) (fileMeta, error) {
	file, err := u.file()
	if err != nil {
		return m, err
	}
	f, err := os.Open(file)
	if err != nil {
		return m, err
	}
	defer f.Close()
	if m, err = u.s.files.put(ctx, u.content(), f, m); err != nil {
		return m, err
	}
	done := true
	info.Completed = &done
	if err := u.save(info); err != nil {
		return m, err
	}
	return m, os.Remove(file)
}

func (u *tusUpload) status() error {
	u.w.Header().Set("Cache-Control", "no-store")
	if err := u.verify(); err != nil {
		return err
	}
	unlock, err := u.lock()
	if err != nil {
		return err
	}
	info, err := u.load()
	unlock()
	if err != nil {
		return err
	}
	if !info.done() && info.expired() {
		return tusGone
	}
	h := u.w.Header()
	h.Set("Upload-Offset", strconv.FormatInt(info.Offset, 10))
	if info.Size != nil {
		h.Set("Upload-Length", strconv.FormatInt(*info.Size, 10))
	} else {
		h.Set("Upload-Defer-Length", "1")
	}
	h.Set("Upload-Metadata", info.Metadata.String())
	if info.done() {
		if err := u.committed(info); err != nil {
			h.Del("Upload-Offset")
			h.Del("Upload-Length")
			h.Del("Upload-Metadata")
			return err
		}
	}
	u.w.WriteHeader(200)
	return nil
}

// committed tells a complete upload that became an object from one that is
// still being finished.
func (u *tusUpload) committed(info *tusInfo) error {
	o, err := maybe(u.find(u.caller, u.bucket, u.name, &u.version))
	if err != nil && !isCode(err, "AccessDenied") {
		return err
	}
	if err == nil && o != nil {
		u.w.Header().Set("Supabase-Object-Version-Id", u.version)
		u.w.Header().Set("Supabase-Object-Id", deref(o.ID))
		return nil
	}
	if o, err = maybe(u.find(u.s.super, u.bucket, u.name, &u.version)); err != nil {
		return errLocked()
	}
	if o != nil {
		return nil // it exists, but this caller may not see it
	}
	if !*info.Completed {
		return tusNotFound
	}
	return errLocked()
}

func (u *tusUpload) terminate() error {
	info, err := u.load()
	if err != nil {
		return err
	}
	if err := u.mayWrite(info.Metadata, info.Size); err != nil {
		return err
	}
	unlock, err := u.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if info, err = u.load(); err != nil {
		return err
	}
	if info.done() {
		return tusCompleted
	}
	if err := u.drop(); err != nil {
		return err
	}
	u.noContent()
	return nil
}

// tusLocks allow one request per upload. A newcomer, usually a client that
// lost its connection, makes the holder stop reading.
var tusLocks = struct {
	sync.Mutex
	m map[string]*tusLock
}{m: map[string]*tusLock{}}

type tusLock struct {
	free    chan struct{}
	release func()
}

func (u *tusUpload) lock() (func(), error) {
	id := u.content().path()
	rc := http.NewResponseController(u.w)
	mine := &tusLock{free: make(chan struct{}), release: func() { _ = rc.SetReadDeadline(time.Now()) }}
	timeout := time.NewTimer(tusLockFor)
	defer timeout.Stop()
	for {
		tusLocks.Lock()
		held := tusLocks.m[id]
		if held == nil {
			tusLocks.m[id] = mine
			tusLocks.Unlock()
			return func() {
				tusLocks.Lock()
				delete(tusLocks.m, id)
				tusLocks.Unlock()
				close(mine.free)
			}, nil
		}
		tusLocks.Unlock()
		held.release()
		// The holder may set its deadline again, so keep asking.
		select {
		case <-held.free:
		case <-time.After(200 * time.Millisecond):
		case <-u.r.Context().Done():
			return nil, u.r.Context().Err()
		case <-timeout.C:
			return nil, newErr(503, "LockTimeout", "acquiring_lock_timeout", "acquiring lock timeout")
		}
	}
}

// sweepUploads deletes abandoned resumable uploads and leftovers of crashes.
func (s *Server) sweepUploads(ctx context.Context) {
	wait := 10 * time.Minute
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = 6 * time.Hour
		s.sweep(ctx)
	}
}

func (s *Server) sweep(ctx context.Context) {
	b := s.staging
	old := time.Now().Add(-tusExpiry)
	_ = filepath.WalkDir(filepath.Join(b.root, b.bucket), func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		name := ""
		if err == nil && d.Type().IsRegular() {
			name = d.Name()
		}
		switch filepath.Ext(name) {
		case ".tmp":
			if fi, err := d.Info(); err == nil && name[0] == '.' && fi.ModTime().Before(old) {
				_ = os.Remove(p)
			}
		case ".json":
			var info tusInfo
			raw, err := os.ReadFile(p)
			if err != nil || json.Unmarshal(raw, &info) != nil || !info.expired() {
				return nil
			}
			data := strings.TrimSuffix(p, ".json")
			fi, err := os.Stat(data)
			if errors.Is(err, fs.ErrNotExist) || (err == nil && !fi.IsDir() && (info.Size == nil || *info.Size != fi.Size())) {
				_ = os.Remove(data)
				_ = os.Remove(p)
				b.prune(filepath.Dir(p))
			}
		}
		return nil
	})
}

func (u *tusUpload) noContent() {
	u.w.Header().Del("Content-Type")
	u.w.WriteHeader(204)
}
