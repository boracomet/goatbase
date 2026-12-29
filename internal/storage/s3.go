package storage

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The S3 protocol. An operation is chosen by method, path and the names of
// the query parameters.

type s3Op struct {
	method  string
	key     bool     // the path names an object
	query   []string // parameters that must be there, name or name=value
	header  string   // header that must be there
	op      string
	guard   bool // every x-amz-* header must be signed
	params  *schema
	headers *schema
	handle  func(*s3Request) error
}

type s3Request struct {
	*request
	sig  *amzSignature
	form *multipart.Part
	hdr  values
}

func intRange(lo, hi float64) *schema { return &schema{typ: "integer", min: f64(lo), max: f64(hi)} }

var (
	bucketsParams = &schema{typ: "object", props: []prop{{"prefix", str}, {"max-buckets", intRange(1, maxBuckets)}, {"continuation-token", str}, {"bucket-region", str}}}
	partParams    = &schema{typ: "object", required: []string{"uploadId", "partNumber"}, props: []prop{{"uploadId", str}, {"partNumber", intRange(1, 10000)}}}
	keysMax       = prop{"max-keys", intMin(0)}
	urlOnly       = prop{"encoding-type", enumOf("url")}
	s3Ops         []s3Op
)

func init() {
	s3Ops = []s3Op{
		{method: "GET", query: []string{"lifecycle"}, op: "storage.s3.bucket.get_lifecycle", handle: (*s3Request).noLifecycle},
		{method: "PUT", query: []string{"lifecycle"}, op: "storage.s3.bucket.put_lifecycle", handle: (*s3Request).noLifecycle},
		{method: "DELETE", query: []string{"lifecycle"}, op: "storage.s3.bucket.delete_lifecycle", handle: (*s3Request).noLifecycle},
		{method: "GET", query: []string{"versioning"}, op: "storage.s3.bucket.get_versioning", handle: (*s3Request).getVersioning},
		{method: "PUT", query: []string{"versioning"}, op: "storage.s3.bucket.put_versioning", handle: (*s3Request).putVersioning},
		{method: "PUT", key: true, query: []string{"partNumber", "uploadId"}, header: "X-Amz-Copy-Source", op: "storage.s3.upload.part_copy", guard: true, params: partParams, handle: (*s3Request).copyPart},
		{method: "PUT", key: true, header: "X-Amz-Copy-Source", op: "storage.s3.object.copy", guard: true,
			headers: &schema{typ: "object", props: []prop{{"x-amz-metadata-directive", enumOf("COPY", "REPLACE")}}}, handle: (*s3Request).copyObject},
		{method: "DELETE", op: "storage.s3.bucket.delete", handle: (*s3Request).deleteBucket},
		{method: "HEAD", key: true, op: "storage.s3.object.info", handle: (*s3Request).headObject},
		{method: "PUT", op: "storage.s3.bucket.create", handle: (*s3Request).createBucket},
		{method: "POST", key: true, query: []string{"uploadId"}, op: "storage.s3.upload.complete_multipart", handle: (*s3Request).completeMultipart},
		{method: "POST", key: true, query: []string{"uploads"}, op: "storage.s3.upload.create_multipart", guard: true, handle: (*s3Request).createMultipart},
		{method: "PUT", key: true, query: []string{"uploadId", "partNumber"}, op: "storage.s3.upload.part", guard: true, params: partParams, handle: (*s3Request).uploadPart},
		{method: "PUT", key: true, op: "storage.s3.upload", guard: true, handle: (*s3Request).putObject},
		{method: "POST", header: "Content-Type=multipart/form-data", op: "storage.s3.upload", handle: (*s3Request).postObject},
		{method: "DELETE", key: true, query: []string{"uploadId"}, op: "storage.s3.upload.abort_multipart", handle: (*s3Request).abortMultipart},
		{method: "GET", query: []string{"uploads"}, op: "storage.s3.upload.list_multipart",
			params: &schema{typ: "object", props: []prop{{"max-uploads", intRange(1, 1000)}, urlOnly}}, handle: (*s3Request).listMultipart},
		{method: "POST", query: []string{"delete"}, op: "storage.s3.object.delete_many", handle: (*s3Request).deleteObjects},
		{method: "DELETE", key: true, op: "storage.s3.object.delete", handle: (*s3Request).deleteObject},
		{method: "GET", query: []string{"location"}, op: "storage.s3.bucket.get_location", handle: (*s3Request).location},
		{method: "HEAD", op: "storage.s3.bucket.head", handle: (*s3Request).headBucket},
		{method: "GET", key: true, query: []string{"uploadId"}, op: "storage.s3.upload.list_parts",
			params: &schema{typ: "object", props: []prop{{"max-parts", intRange(1, 1000)}, {"part-number-marker",
				&schema{typ: "string", pattern: regexp.MustCompile(`^(0|[1-9]\d{0,3}|10000)$`)}}}}, handle: (*s3Request).listParts},
		{method: "GET", key: true, query: []string{"attributes"}, op: "storage.s3.object.get_attributes", handle: (*s3Request).attributes},
		{method: "GET", key: true, query: []string{"tagging"}, op: "storage.s3.object.get_tagging", handle: (*s3Request).tagging},
		{method: "GET", key: true, op: "storage.s3.object.get", handle: (*s3Request).getObject},
		{method: "GET", query: []string{"list-type=2"}, op: "storage.s3.object.list", params: &schema{typ: "object", props: []prop{keysMax, urlOnly}}, handle: (*s3Request).listV2},
		{method: "GET", op: "storage.s3.object.list", params: &schema{typ: "object", props: []prop{keysMax, urlOnly}}, handle: (*s3Request).listV1},
	}
}

var (
	noObjectParams = []string{"acl", "annotation", "encryption", "legal-hold", "part", "renameObject", "restore", "retention", "select", "tagging", "torrent"}
	noBucketParams = []string{"abac", "accelerate", "acl", "analytics", "cors", "default-storage-class", "encryption", "intelligent-tiering",
		"inventory", "logging", "metadataAnnotationTable", "metadataConfiguration", "metadataInventoryTable", "metadataJournalTable", "metadataTable",
		"metrics", "notification", "object-lock", "ownershipControls", "policy", "policyStatus", "publicAccessBlock", "replication", "requestPayment",
		"session", "tagging", "versions", "website"}
	objectSelectors = []string{"uploadId", "partNumber", "uploads", "attributes", "tagging"}
	bucketSelectors = []string{"lifecycle", "versioning", "uploads", "delete", "location", "list-type"}
)

func (o *s3Op) matches(method string, key bool, query url.Values, h http.Header) bool {
	if o.method != method || o.key != key {
		return false
	}
	if o.header != "" {
		name, want, _ := strings.Cut(o.header, "=")
		if len(h.Values(name)) == 0 || !strings.HasPrefix(h.Get(name), want) {
			return false
		}
	}
	for _, p := range o.query {
		name, want, valued := strings.Cut(p, "=")
		if !query.Has(name) || (valued && query.Get(name) != want) {
			return false
		}
	}
	return true
}

func (q *request) serveS3(rest string) {
	r := &s3Request{request: q}
	if err := r.serve(rest); err != nil {
		r.fail(err)
	}
}

func (r *s3Request) fail(err error) {
	e := asError(err)
	if e.Status >= 500 && e.Status != 501 && r.r.Context().Err() == nil {
		slog.Error("storage", "op", r.op, "err", err)
	}
	h := r.w.Header()
	clearStaged(h)
	path := strings.TrimPrefix(r.r.URL.EscapedPath(), "/s3")
	parts := slices.DeleteFunc(strings.Split(path, "/"), func(s string) bool { return s == "" })
	body := nodes{{"Resource", strings.Join(parts, "/")}, {"Code", e.Code}, {"Message", e.Message}}
	if e.Code == "RequestTimeTooSkewed" {
		body.add("ServerTime", iso(time.Now()))
	}
	writeXML(r.w, e.Status, node{"Error", body})
}

func (r *s3Request) serve(rest string) error {
	if !slices.Contains([]string{"GET", "HEAD", "PUT", "POST", "DELETE"}, r.r.Method) {
		notFound(r.w, r.r, "/s3")
		return nil
	}
	rest = strings.TrimPrefix(rest, "/")
	b, k, hasKey := strings.Cut(rest, "/")
	r.bucket, _ = url.PathUnescape(b)
	r.key, _ = url.PathUnescape(k)
	hasKey = hasKey && k != ""
	query, h, method := r.r.URL.Query(), r.r.Header, r.r.Method
	isForm := strings.HasPrefix(h.Get("Content-Type"), "multipart/form-data")
	var form map[string]string
	if isForm && method == "POST" && !strings.HasPrefix(h.Get("Authorization"), sigAlgorithm+" ") && !query.Has("X-Amz-Credential") {
		var err error
		if form, err = r.readPostForm(); err != nil {
			return err
		}
	}
	sig, err := r.authS3(form)
	if err != nil {
		return err
	}
	r.sig = sig
	if rest == "" {
		if method != "GET" {
			r.w.WriteHeader(404)
			return nil
		}
		r.op = "storage.s3.bucket.list"
		if err := r.validate(&s3Op{params: bucketsParams}); err != nil {
			return err
		}
		return r.listBuckets()
	}
	if sig.presigned {
		// Presigners move headers into the query, where they are signed too.
		for k, v := range query {
			name := strings.ToLower(k)
			if strings.HasPrefix(name, "x-amz-") && !slices.Contains(presignParams, name) {
				if len(v) != 1 {
					return errInvalidRequest(`The "` + k + `" query parameter must have a single string value`)
				}
				h.Set(name, v[0])
				sig.signed = append(sig.signed, name)
			}
		}
	}
	write := method != "GET" && method != "HEAD"
	if hasKey && method == "PUT" {
		if err := r.mustSign("X-Amz-Copy-Source"); err != nil {
			return err
		}
	}
	unsupported, selectors := noBucketParams, bucketSelectors
	if hasKey {
		unsupported, selectors = noObjectParams, objectSelectors
	}
	if write {
		for _, p := range queryOrder(r.r.URL.RawQuery) {
			if slices.Contains(unsupported, p) {
				return newErr(501, "NotImplemented", "", "The "+p+" subresource is not implemented")
			}
		}
	}
	for i := range s3Ops {
		o := &s3Ops[i]
		if !o.matches(method, hasKey, query, h) {
			continue
		}
		if write {
			for _, p := range queryOrder(r.r.URL.RawQuery) {
				if slices.Contains(selectors, p) && !slices.ContainsFunc(o.query, func(s string) bool { return s == p }) {
					return newErr(405, "MethodNotAllowed", "", "The request contains an incompatible query parameter: "+p)
				}
			}
		}
		if isForm && !strings.HasPrefix(o.header, "Content-Type=") {
			return errInvalidRequest("Multipart form data not supported")
		}
		r.op = o.op
		if err := r.validate(o); err != nil {
			return err
		}
		if o.guard {
			for name := range h {
				if n := strings.ToLower(name); strings.HasPrefix(n, "x-amz-") && n != "x-amz-content-sha256" && n != "x-amz-cf-id" {
					if err := r.mustSign(name); err != nil {
						return err
					}
				}
			}
		}
		return o.handle(r)
	}
	r.w.WriteHeader(404)
	return nil
}

var presignParams = []string{"x-amz-algorithm", "x-amz-content-sha256", "x-amz-credential", "x-amz-date", "x-amz-expires", "x-amz-security-token",
	"x-amz-signature", "x-amz-signedheaders"}

func (r *s3Request) mustSign(header string) error {
	name := strings.ToLower(header)
	if len(r.r.Header.Values(header)) > 0 && !r.sig.signs(name) {
		return errAccessDenied(`The "` + name + `" header must be included in the request's SignedHeaders`)
	}
	return nil
}

func queryOrder(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, "&") {
		k, _, _ := strings.Cut(p, "=")
		if k, err := url.QueryUnescape(k); err == nil && k != "" {
			out = append(out, k)
		}
	}
	return out
}

func (r *s3Request) validate(o *s3Op) error {
	in := map[string]any{}
	for k, v := range r.r.URL.Query() {
		in[k] = strings.Join(v, ",")
	}
	r.query = in
	check := func(s *schema, where string, v map[string]any) error {
		if s == nil {
			return nil
		}
		if _, msg := s.check(where, v); msg != "" {
			path, rest, _ := strings.Cut(msg, " ")
			return errInvalidRequest(strings.ReplaceAll(path, "/", ", ") + " " + rest)
		}
		return nil
	}
	if err := check(o.params, "Querystring", in); err != nil {
		return err
	}
	head := map[string]any{}
	for k, v := range r.r.Header {
		head[strings.ToLower(k)] = strings.Join(v, ", ")
	}
	r.hdr = head
	return check(o.headers, "Headers", head)
}

// decodeBody replaces a streaming body by its payload and checks lengths.
func (r *s3Request) decodeBody(limit int64) error {
	alg := r.r.Header.Get("X-Amz-Content-Sha256")
	if !strings.HasPrefix(alg, "STREAMING-") {
		return nil
	}
	v := r.r.Header.Get("X-Amz-Decoded-Content-Length")
	n, ok := canonicalInt(v)
	if v == "" {
		return errNoLength()
	}
	if !ok {
		return errInvalidRequest("Headers, x-amz-decoded-content-length must be integer")
	}
	if n > limit {
		return errTooLarge("object")
	}
	c, err := newChunkReader(r.r.Body, r.sig, alg)
	if err != nil {
		return err
	}
	r.r.Body = struct {
		io.Reader
		io.Closer
	}{&exactReader{r: c, min: n, max: n}, r.r.Body}
	r.r.ContentLength = n
	return nil
}

func errNoLength() *Error {
	return newErr(400, "MissingContentLength", "", "You must provide the Content-Length HTTP header.")
}

const amzMeta = "x-amz-meta-"

// userMeta collects x-amz-meta-* from headers or form fields.
func userMeta(in map[string]any) json.RawMessage {
	out := map[string]string{}
	for k, v := range in {
		if s, ok := v.(string); ok && strings.HasPrefix(k, amzMeta) {
			out[k[len(amzMeta):]] = s
		}
	}
	if len(out) == 0 {
		return nil
	}
	return encodeJSON(out)
}

// readPostForm reads the fields before the file of a browser upload.
func (r *s3Request) readPostForm() (map[string]string, error) {
	_, params, err := mime.ParseMediaType(r.r.Header.Get("Content-Type"))
	if err != nil || params["boundary"] == "" {
		return nil, errInvalidRequest("Multipart: Boundary not found")
	}
	mr := multipart.NewReader(r.r.Body, params["boundary"])
	fields := map[string]string{}
	for {
		p, err := mr.NextRawPart()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return fields, nil
			}
			return nil, errInvalidRequest("Unexpected end of form")
		}
		if _, isFile := formFileName(p); isFile {
			r.form = p
			return fields, nil
		}
		name := strings.ToLower(p.FormName())
		b, err := io.ReadAll(io.LimitReader(p, maxUserMeta+1))
		if err != nil || len(b) > maxUserMeta || len(fields) >= 20 {
			return nil, errInvalidRequest("Unexpected end of form")
		}
		if name == "file" {
			continue
		}
		if _, dup := fields[name]; dup {
			return nil, errInvalidSignature("Duplicate form field in POST policy request")
		}
		fields[name] = string(b)
	}
}
