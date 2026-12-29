package storage

import (
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const maxBuckets = 10000

func (r *s3Request) xml(name string, v any) error {
	writeXML(r.w, 200, node{name, v})
	return nil
}

func (r *s3Request) noVersion() error {
	if r.query.str("versionId") != "" {
		return errNotSupported("S3 object versioning (versionId)")
	}
	return nil
}

// Buckets

func (r *s3Request) listBuckets() error {
	region := r.s.cfg.Region
	if v := r.query.opt("bucket-region"); v != nil && !strings.EqualFold(*v, region) {
		return newErr(400, "InvalidArgument", "", "Requests with bucket-region specified must be made to the corresponding regional endpoint")
	}
	paged := r.query.has("prefix") || r.query.has("continuation-token") || r.query.has("max-buckets") || r.query.has("bucket-region")
	o := bucketQuery{prefix: r.query.str("prefix"), sort: "name", order: "asc"}
	limit := r.query.int("max-buckets", 0)
	if paged {
		if limit == 0 {
			limit = maxBuckets
		}
		o.limit = limit + 1
	}
	if t := r.query.str("continuation-token"); t != "" {
		b, err := base64.StdEncoding.DecodeString(t)
		if err != nil || strings.Contains(string(b), "\x00") {
			return errInvalidParam("continuation token", "")
		}
		o.startAfter = string(b)
	}
	var list []*bucket
	if err := r.tx(r.id, func(t *dbtx) (err error) { list, err = t.buckets(o); return }); err != nil {
		return err
	}
	more := paged && int64(len(list)) > limit
	if more {
		list = list[:limit]
	}
	var buckets, out nodes
	for _, b := range list {
		n := nodes{{"Name", b.Name}}
		n.add("CreationDate", b.Created)
		if paged && region != "" {
			n.add("BucketRegion", region)
		}
		buckets.add("Bucket", n)
	}
	out.add("Buckets", buckets)
	if more {
		out.add("ContinuationToken", base64.StdEncoding.EncodeToString([]byte(list[len(list)-1].Name)))
	}
	out.add("Prefix", r.query.opt("prefix"))
	return r.xml("ListAllMyBucketsResult", out)
}

func (r *s3Request) createBucket() error {
	if err := r.mustSign("X-Amz-Acl"); err != nil {
		return err
	}
	err := r.newBucket(r.bucket, r.bucket, r.hdr.str("x-amz-acl") == "public-read")
	if isCode(err, "BucketAlreadyExists") {
		return newErr(409, "BucketAlreadyOwnedByYou", "", "The bucket you tried to create already exists, and you own it").at(r.bucket)
	}
	if err != nil {
		return err
	}
	r.w.Header().Set("Location", "/"+r.bucket)
	r.w.WriteHeader(200)
	return nil
}

func (r *s3Request) deleteBucket() error {
	err := r.dropBucket(r.bucket)
	if isCode(err, "ResourceNotEmpty") {
		return newErr(409, "BucketNotEmpty", "", "The bucket you tried to delete is not empty").at(r.bucket)
	}
	return r.done(204, err)
}

func (r *s3Request) done(status int, err error) error {
	if err == nil {
		r.w.WriteHeader(status)
	}
	return err
}

func (r *s3Request) headBucket() error {
	err := r.tx(r.id, func(t *dbtx) error { _, err := t.bucket(r.bucket, ""); return err })
	if err == nil && r.s.cfg.Region != "" {
		r.w.Header().Set("X-Amz-Bucket-Region", r.s.cfg.Region)
	}
	return r.done(200, err)
}

func (r *s3Request) location() error {
	region := r.s.cfg.Region
	if region == "us-east-1" {
		region = ""
	}
	return r.xml("LocationConstraint", region)
}

func (r *s3Request) getVersioning() error {
	b, err := r.superBucket(r.bucket)
	if err != nil {
		return err
	}
	var out nodes
	switch b.Versions {
	case "ENABLED":
		out.add("Status", "Enabled")
	case "SUSPENDED":
		out.add("Status", "Suspended")
	}
	return r.xml("VersioningConfiguration", out)
}

func (r *s3Request) putVersioning() error {
	var in struct {
		Status *string `xml:"Status"`
		MFA    *string `xml:"MfaDelete"`
		Other  []struct {
			XMLName xml.Name
		} `xml:",any"`
	}
	if err := readXML(r.r.Body, &in); err != nil {
		return err
	}
	malformed := newErr(400, "MalformedXML", "", "The XML you provided was not well-formed or did not validate against our published schema")
	switch {
	case len(in.Other) > 0, in.MFA != nil && *in.MFA != "Enabled" && *in.MFA != "Disabled":
		return malformed
	case in.MFA != nil && *in.MFA == "Enabled":
		return errNotSupported("MFA delete")
	case in.Status == nil:
		return newErr(400, "IllegalVersioningConfigurationException", "", "The Versioning element must be specified")
	case *in.Status != "Enabled" && *in.Status != "Suspended":
		return malformed
	}
	return errFeature(r.bucket, "object versioning")
}

func (r *s3Request) noLifecycle() error { return r.request.noLifecycle() }

// Listing

// urlEncoded returns the encoder encoding-type asks for.
func (r *s3Request) urlEncoded() func(*string) *string {
	if r.query.str("encoding-type") != "url" {
		return func(s *string) *string { return s }
	}
	return func(s *string) *string {
		if s == nil {
			return nil
		}
		v := rfc3986(*s)
		return &v
	}
}

type s3List struct {
	*listResult
	contents, prefixes nodes
	limit              int64
}

func (r *s3Request) list(token, startAfter string) (*s3List, error) {
	if _, err := r.superBucket(r.bucket); err != nil {
		return nil, err
	}
	l := &s3List{limit: min(r.query.int("max-keys", 1000), 1000), listResult: &listResult{}}
	if l.limit > 0 {
		var err error
		l.listResult, err = r.request.list(listOptions{bucket: r.bucket, prefix: r.query.str("prefix"), delimiter: r.query.str("delimiter"),
			token: token, startAfter: startAfter, limit: l.limit, s3: true})
		if err != nil {
			return nil, err
		}
	}
	enc := r.urlEncoded()
	for _, f := range l.folders {
		l.prefixes.add("CommonPrefixes", nodes{{"Prefix", *enc(&f.name)}})
	}
	for _, o := range l.objects {
		meta := (&object{Metadata: o.meta}).meta()
		n := nodes{{"Key", *enc(&o.name)}}
		n.add("LastModified", o.updated)
		if etag := metaString(meta, "eTag"); etag != "" {
			n.add("ETag", etag)
		}
		size, _ := metaInt(meta, "size")
		n.add("Size", size)
		n.add("StorageClass", "STANDARD")
		l.contents.add("Contents", n)
	}
	return l, nil
}

func (r *s3Request) listV2() error {
	token, after := r.query.opt("continuation-token"), r.query.opt("start-after")
	l, err := r.list(deref(token), deref(after))
	if err != nil {
		return err
	}
	enc, prefix := r.urlEncoded(), r.query.str("prefix")
	out := nodes{{"Name", r.bucket}}
	out.add("Prefix", enc(&prefix))
	out.add("ContinuationToken", token)
	out.add("StartAfter", enc(after))
	out = append(out, l.contents...)
	out.add("IsTruncated", l.truncated)
	out.add("MaxKeys", l.limit)
	out.add("Delimiter", enc(r.query.opt("delimiter")))
	out.add("EncodingType", r.query.opt("encoding-type"))
	out.add("KeyCount", len(l.objects)+len(l.folders))
	out = append(out, l.prefixes...)
	if l.next != "" {
		out.add("NextContinuationToken", l.next)
	}
	return r.xml("ListBucketResult", out)
}

func (r *s3Request) listV1() error {
	marker := r.query.opt("marker")
	l, err := r.list("", deref(marker))
	if err != nil {
		return err
	}
	enc, prefix := r.urlEncoded(), r.query.str("prefix")
	out := nodes{{"Name", r.bucket}}
	out.add("Prefix", enc(&prefix))
	out.add("Delimiter", enc(r.query.opt("delimiter")))
	out.add("Marker", enc(marker))
	if l.truncated && l.nextKey != "" && r.query.str("delimiter") != "" {
		out.add("NextMarker", enc(&l.nextKey))
	}
	out.add("MaxKeys", l.limit)
	out.add("IsTruncated", l.truncated)
	out = append(out, l.contents...)
	out = append(out, l.prefixes...)
	out.add("EncodingType", r.query.opt("encoding-type"))
	return r.xml("ListBucketResult", out)
}

func (r *s3Request) listMultipart() error {
	if _, err := r.superBucket(r.bucket); err != nil {
		return err
	}
	limit := r.query.int("max-uploads", 1000)
	prefix, delimiter := r.query.str("prefix"), r.query.str("delimiter")
	keyMarker, idMarker := r.query.opt("key-marker"), r.query.opt("upload-id-marker")
	var sql string
	var args []any
	if delimiter != "" {
		sql = "SELECT id,key,created_at FROM storage.list_multipart_uploads_with_delimiter($1,$2,$3,$4,$5,$6,$7)"
		args = []any{r.bucket, escapeLike(prefix), delimiter, limit + 1, deref(keyMarker), deref(idMarker), prefix}
	} else {
		sql = "SELECT id,key,created_at FROM storage.s3_multipart_uploads WHERE bucket_id=$1"
		args = []any{r.bucket}
		if prefix != "" {
			args = append(args, escapeLike(prefix)+"%")
			sql += ` AND key COLLATE "C" LIKE $` + strconv.Itoa(len(args))
		}
		if deref(keyMarker) != "" {
			args = append(args, *keyMarker)
			k := "$" + strconv.Itoa(len(args))
			if deref(idMarker) == "" {
				sql += ` AND key COLLATE "C" > ` + k
			} else {
				args = append(args, *idMarker)
				sql += ` AND (key COLLATE "C" > ` + k + ` OR (key COLLATE "C" = ` + k + ` AND COALESCE((created_at, id COLLATE "C") > (
 SELECT m.created_at, m.id COLLATE "C" FROM storage.s3_multipart_uploads m WHERE m.bucket_id=$1 AND m.key COLLATE "C" = ` + k +
					` AND m.id=$` + strconv.Itoa(len(args)) + `), TRUE)))`
			}
		}
		args = append(args, limit+1)
		sql += ` ORDER BY key COLLATE "C", created_at, id COLLATE "C" LIMIT $` + strconv.Itoa(len(args))
	}
	type entry struct {
		id, key string
		created *jsTime
		folder  bool
	}
	var list []entry
	err := r.tx(r.id, func(t *dbtx) error {
		rows, err := t.Query(t.ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		prev := ""
		for rows.Next() {
			var e entry
			if err := rows.Scan(&e.id, &e.key, &e.created); err != nil {
				return err
			}
			if delimiter != "" {
				if i := strings.Index(e.key[min(len(prefix), len(e.key)):], delimiter); i >= 0 {
					e.key, e.folder = e.key[:len(prefix)+i+len(delimiter)], true
					if e.key == prev {
						continue
					}
					prev = e.key
				}
			}
			list = append(list, e)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	more := int64(len(list)) > limit
	if more {
		list = list[:limit]
	}
	enc := r.urlEncoded()
	out := nodes{{"Bucket", r.bucket}}
	out.add("Prefix", enc(&prefix))
	out.add("KeyMarker", enc(keyMarker))
	out.add("UploadIdMarker", idMarker)
	if more {
		last := list[len(list)-1]
		out.add("NextKeyMarker", enc(&last.key))
		out.add("NextUploadIdMarker", last.id)
	}
	var folders nodes
	for _, e := range list {
		if e.folder {
			folders.add("CommonPrefixes", nodes{{"Prefix", *enc(&e.key)}})
			continue
		}
		n := nodes{{"Key", *enc(&e.key)}}
		n.add("Initiated", e.created)
		n.add("UploadId", e.id)
		n.add("StorageClass", "STANDARD")
		out.add("Upload", n)
	}
	out.add("IsTruncated", more)
	out.add("MaxUploads", limit)
	out.add("Delimiter", enc(r.query.opt("delimiter")))
	out.add("EncodingType", r.query.opt("encoding-type"))
	return r.xml("ListMultipartUploadsResult", append(out, folders...))
}

// Reading objects

func isASCII(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r > 127 })
}

// metaHeaders sends user metadata; what does not fit a header is counted.
func (r *s3Request) metaHeaders(raw json.RawMessage) {
	m := map[string]any{}
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	h, missing := r.w.Header(), 0
	for k, v := range m {
		s, ok := v.(string)
		name := amzMeta + strings.ToLower(k)
		if k == "" || !ok || !isASCII(s) || !validHeaderValue(s) || !headerNameRe.MatchString(name) {
			missing++
			continue
		}
		if old, dup := h[http.CanonicalHeaderKey(name)]; dup {
			s = old[0] + "," + s
		}
		h.Set(name, s)
	}
	if missing > 0 {
		h.Set("X-Amz-Missing-Meta", strconv.Itoa(missing))
	}
}

var headerNameRe = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")

func (r *s3Request) headObject() error {
	if err := r.noVersion(); err != nil {
		return err
	}
	o, err := r.find(r.id, r.bucket, r.key, nil)
	if err != nil {
		return err
	}
	h, m := r.w.Header(), o.meta()
	if o.Created != nil {
		h.Set("Created-At", iso(o.Created.Time))
	}
	setSafe(h, "Cache-Control", metaString(m, "cacheControl"))
	setSafe(h, "Expires", metaString(m, "expires"))
	if size, ok := metaInt(m, "size"); ok {
		h.Set("Content-Length", strconv.FormatInt(size, 10))
	}
	if ct := metaString(m, "mimetype"); ct != "" {
		setSafe(h, "Content-Type", ct)
	} else {
		h["Content-Type"] = nil
	}
	setSafe(h, "Etag", metaString(m, "eTag"))
	if o.Updated != nil {
		h.Set("Last-Modified", httpDate(o.Updated.Time))
	}
	r.metaHeaders(o.UserMetadata)
	r.encodingHeaders(metaString(m, "contentEncoding"), "")
	r.alwaysVary()
	return r.done(200, nil)
}

func (r *s3Request) alwaysVary() {
	if !slices.Contains(r.w.Header().Values("Vary"), "sb-encoding-protocol") {
		r.w.Header().Add("Vary", "sb-encoding-protocol")
	}
}

func (r *s3Request) getObject() error {
	var expires *time.Time
	if v := r.query.str("response-expires"); v != "" {
		if expires = parseExpires(v); expires == nil {
			return errInvalidParam("response-expires", "")
		}
	}
	if err := r.noVersion(); err != nil {
		return err
	}
	o, err := r.find(r.id, r.bucket, r.key, nil)
	if err != nil {
		return err
	}
	a, err := r.openAsset(o)
	if err != nil {
		return err
	}
	h := r.w.Header()
	setSafe(h, "Cache-Control", a.cacheControl)
	setSafe(h, "Content-Range", a.contentRange)
	setSafe(h, "Content-Type", a.mime)
	setSafe(h, "Etag", a.etag)
	h.Set("Last-Modified", httpDate(a.modified))
	r.metaHeaders(o.UserMetadata)
	for _, k := range []string{"Content-Disposition", "Content-Type", "Cache-Control", "Content-Language"} {
		setSafe(h, k, r.query.str("response-"+strings.ToLower(k)))
	}
	enc := a.encoding
	if v := r.query.str("response-content-encoding"); v != "" && validHeaderValue(v) {
		enc = v
	}
	if expires != nil {
		h.Set("Expires", httpDate(*expires))
	}
	r.encodingHeaders(enc, "")
	r.alwaysVary()
	return r.send(a.status, a.length, a.body)
}

func (r *s3Request) attributes() error {
	if err := r.mustSign("X-Amz-Object-Attributes"); err != nil {
		return err
	}
	if !r.hdr.has("x-amz-object-attributes") {
		return errMissingParam("x-amz-object-attributes")
	}
	if r.query.has("versionId") {
		return errNotSupported("S3 object versioning (versionId)")
	}
	want := map[string]bool{}
	for _, a := range strings.Split(r.hdr.str("x-amz-object-attributes"), ",") {
		a = strings.TrimSpace(a)
		if !slices.Contains([]string{"ETag", "ObjectSize", "StorageClass", "Checksum", "ObjectParts"}, a) {
			return newErr(400, "InvalidArgument", "", "Invalid object attribute")
		}
		want[a] = true
	}
	o, err := r.find(r.id, r.bucket, r.key, nil)
	if err != nil {
		return err
	}
	if o.Updated != nil {
		r.w.Header().Set("Last-Modified", httpDate(o.Updated.Time))
	}
	m := o.meta()
	var out nodes
	if etag, ok := m["eTag"].(string); ok && want["ETag"] {
		out.add("ETag", strings.TrimSuffix(strings.TrimPrefix(etag, `"`), `"`))
	}
	if want["StorageClass"] {
		out.add("StorageClass", "STANDARD")
	}
	if size, ok := metaInt(m, "size"); ok && want["ObjectSize"] {
		out.add("ObjectSize", size)
	}
	return r.xml("GetObjectAttributesResponse", out)
}

func (r *s3Request) tagging() error {
	if _, err := r.find(r.id, r.bucket, r.key, nil); err != nil {
		return err
	}
	return r.xml("Tagging", nodes{{"TagSet", nil}})
}

// Writing objects

func createOnly(v *string) (bool, error) {
	if v == nil {
		return false, nil
	}
	if *v != "*" {
		return false, newErr(400, "InvalidArgument", "", "If-None-Match only accepts * on writes")
	}
	return true, nil
}

func asPrecondition(err error, only bool) error {
	if only && isCode(err, "KeyAlreadyExists") {
		return errPrecondition()
	}
	return err
}

func (r *s3Request) putObject() error {
	b, err := r.superBucket(r.bucket)
	if err != nil {
		return err
	}
	if err := r.decodeBody(r.s.limitFor(b)); err != nil {
		return err
	}
	if strings.HasSuffix(r.key, "/") && r.r.ContentLength == 0 && len(r.r.TransferEncoding) == 0 {
		r.key += emptyFolder
	}
	in, err := r.readUpload(b, r.key)
	if err != nil {
		return err
	}
	in.robots, in.userMeta = "", userMeta(r.hdr)
	only, err := createOnly(headerPtr(r.r.Header, "If-None-Match"))
	if err != nil {
		return err
	}
	o, err := r.store(r.id, write{bucket: r.bucket, name: r.key, owner: r.id.owner, upsert: !only}, in)
	if err != nil {
		return asPrecondition(err, only)
	}
	r.w.Header().Set("Etag", metaString(o.meta(), "eTag"))
	return r.done(200, nil)
}

func (r *s3Request) postObject() error {
	if r.form == nil {
		return errInvalidParam("Missing file", "")
	}
	b, err := r.superBucket(r.bucket)
	if err != nil {
		return err
	}
	f := r.sig.fields
	r.key = f["key"]
	lo, hi := r.sig.sizeRange()
	in := &incoming{declared: -1, minimum: -1, body: &exactReader{r: r.form, min: lo, max: min(hi, r.s.limitFor(b))}}
	in.mime, in.cacheControl = f["content-type"], f["cache-control"]
	if in.encoding, err = contentEncoding(f["content-encoding"]); err != nil {
		return err
	}
	if len(b.Mimes) > 0 && in.mime != "" {
		if err := checkMime(in.mime, b.Mimes); err != nil {
			return err
		}
	}
	fields := map[string]any{}
	for k, v := range f {
		fields[k] = v
	}
	in.userMeta = userMeta(fields)
	o, err := r.store(r.id, write{bucket: r.bucket, name: r.key, owner: r.id.owner, upsert: true}, in)
	if err != nil {
		return err
	}
	r.w.Header().Set("Etag", metaString(o.meta(), "eTag"))
	return r.done(200, nil)
}

func (r *s3Request) deleteObject() error {
	if err := r.noVersion(); err != nil {
		return err
	}
	err := r.deleteOne(r.bucket, r.key, nil)
	if isCode(err, "NoSuchKey") {
		_, err = r.superBucket(r.bucket)
	}
	return r.done(204, err)
}

func (r *s3Request) deleteObjects() error {
	var in struct {
		XMLName xml.Name
		Object  []struct {
			Key     *string `xml:"Key"`
			Version string  `xml:"VersionId"`
		} `xml:"Object"`
		Quiet string `xml:"Quiet"`
		Inner string `xml:",innerxml"`
	}
	if err := readXML(r.r.Body, &in); err != nil {
		return err
	}
	if in.XMLName.Local != "Delete" {
		return errInvalidRequest("Body must have required property 'Delete'")
	}
	if in.Inner == "" {
		return errInvalidRequest("Body, Delete must be object")
	}
	if in.Object == nil {
		return errInvalidRequest("Body, Delete must have required property 'Object'")
	}
	var keys []string
	for i, o := range in.Object {
		if o.Key == nil {
			return errInvalidRequest("Body, Delete, Object, " + strconv.Itoa(i) + " must have required property 'Key'")
		}
		if o.Version != "" {
			return errNotSupported("S3 object versioning (versionId)")
		}
		keys = append(keys, *o.Key)
	}
	gone, err := r.deleteNames(r.bucket, keys)
	if err != nil {
		return err
	}
	deleted := map[string]bool{}
	for _, o := range gone {
		deleted[o.Name] = true
	}
	open := slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return deleted[k] })
	left := map[string]bool{}
	err = r.tx(r.s.super, func(t *dbtx) error {
		if len(open) > 0 {
			rows, err := t.Query(t.ctx, `SELECT name FROM storage.objects WHERE bucket_id=$1 AND name COLLATE "C"=ANY($2::text[]) AND archived_at IS NULL`, r.bucket, open)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var n string
				if err := rows.Scan(&n); err != nil {
					return err
				}
				left[n] = true
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
		if len(gone)+len(left) == 0 {
			_, err := t.bucket(r.bucket, "")
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	var ok, bad nodes
	for _, k := range keys {
		if left[k] {
			bad.add("Error", nodes{{"Key", k}, {"Code", "AccessDenied"}, {"Message", "Access Denied"}})
		} else if in.Quiet != "true" {
			ok.add("Deleted", nodes{{"Key", k}})
		}
	}
	return r.xml("DeleteResult", append(ok, bad...))
}

// copySource splits x-amz-copy-source, whose segments may be encoded.
func (r *s3Request) copySource() (bucket, key string, err error) {
	src := r.r.Header.Get("X-Amz-Copy-Source")
	if strings.Contains(src, "?versionId=") {
		return "", "", errNotSupported("S3 object versioning (versionId)")
	}
	parts := strings.Split(src, "/")
	for i, p := range parts {
		if d, err := url.PathUnescape(p); err == nil {
			parts[i] = d
		}
	}
	bucket, key, _ = strings.Cut(strings.TrimPrefix(strings.Join(parts, "/"), "/"), "/")
	return bucket, key, nil
}

func (r *s3Request) copyObject() error {
	src, key, err := r.copySource()
	if err != nil {
		return err
	}
	if src == "" {
		return errBucketName("")
	}
	if key == "" {
		return errMissingParam("CopySource")
	}
	h := r.r.Header
	enc, err := contentEncoding(h.Get("Content-Encoding"))
	if err != nil {
		return err
	}
	const pre = "X-Amz-Copy-Source-"
	c := conditions{ifMatch: headerPtr(h, pre+"If-Match"), ifNoneMatch: headerPtr(h, pre+"If-None-Match"),
		ifModified: headerPtr(h, pre+"If-Modified-Since"), ifUnmodified: headerPtr(h, pre+"If-Unmodified-Since")}
	o := copyOptions{srcBucket: src, srcKey: key, dstBucket: r.bucket, dstKey: r.key, upsert: true,
		keepMeta: h.Get("X-Amz-Metadata-Directive") != "REPLACE",
		meta:     fileMeta{mime: h.Get("Content-Type"), cacheControl: h.Get("Cache-Control"), encoding: enc}, userMeta: userMeta(r.hdr)}
	if c.ifMatch != nil || c.ifNoneMatch != nil || c.ifModified != nil || c.ifUnmodified != nil {
		o.cond = func(m fileMeta) error {
			if status, _, _, err := c.evaluate(m); err != nil || status == 304 {
				return errRenderPrecondition()
			}
			return nil
		}
	}
	_, m, err := r.request.copyObject(o)
	if err != nil {
		return err
	}
	return r.xml("CopyObjectResult", nodes{{"ETag", m.etag}, {"LastModified", iso(m.modified)}})
}

// Multipart uploads

type multipartUpload struct {
	bucket, key, version, signature string
	userMeta, meta                  json.RawMessage
	progress                        int64
}

func (t *dbtx) multipart(id, lock string) (*multipartUpload, error) {
	u := &multipartUpload{}
	rows, err := t.Query(t.ctx, `SELECT bucket_id,key,version,upload_signature,user_metadata,metadata,in_progress_size
 FROM storage.s3_multipart_uploads WHERE id=$1 `+lock, id)
	if err != nil {
		return nil, mapPG(err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, mapPG(err)
		}
		return nil, errNoSuchUpload(id)
	}
	return u, rows.Scan(&u.bucket, &u.key, &u.version, &u.signature, &u.userMeta, &u.meta, &u.progress)
}

// upload finds the multipart upload of this request, which must belong to
// the same key.
func (r *s3Request) upload() (id string, u *multipartUpload, err error) {
	id = r.query.str("uploadId")
	err = r.tx(r.s.super, func(t *dbtx) (err error) { u, err = t.multipart(id, ""); return })
	if err == nil && (u.bucket != r.bucket || u.key != r.key) {
		err = errNoSuchUpload(id)
	}
	return id, u, err
}

func (r *s3Request) mayWritePart(u *multipartUpload, upsert bool) error {
	var meta map[string]any
	_ = json.Unmarshal(u.meta, &meta)
	return r.mayUpload(r.id, write{bucket: r.bucket, name: r.key, owner: r.id.owner, meta: meta, userMeta: u.userMeta, upsert: upsert})
}

func (r *s3Request) createMultipart() error {
	h := r.r.Header
	enc, err := contentEncoding(h.Get("Content-Encoding"))
	if err != nil {
		return err
	}
	if !bucketNameRe.MatchString(r.bucket) {
		return errBucketName(r.bucket)
	}
	if err := validKey(r.key); err != nil {
		return err
	}
	b, err := r.superBucket(r.bucket)
	if err != nil {
		return err
	}
	m := fileMeta{mime: h.Get("Content-Type"), cacheControl: h.Get("Cache-Control"), encoding: enc}
	if m.mime != "" && len(b.Mimes) > 0 {
		if err := checkMime(m.mime, b.Mimes); err != nil {
			return err
		}
	}
	u := &multipartUpload{bucket: r.bucket, key: r.key, version: uuid.NewString(), userMeta: userMeta(r.hdr)}
	meta := map[string]any{}
	if m.mime != "" {
		meta["mimetype"] = m.mime
	}
	if enc != "" {
		meta["contentEncoding"] = enc
	}
	u.meta = encodeJSON(meta)
	if err := r.mayWritePart(u, true); err != nil {
		return err
	}
	c := r.s.contentOf(r.bucket, r.key, u.version)
	id, err := r.s.files.createMultipart(r.r.Context(), c, m)
	if err != nil {
		return err
	}
	sig, err := signProgress(0)
	if err != nil {
		return err
	}
	err = r.tx(r.s.super, func(t *dbtx) error {
		_, err := t.Exec(t.ctx, `INSERT INTO storage.s3_multipart_uploads (id,bucket_id,key,version,upload_signature,owner_id,user_metadata,metadata)
 VALUES ($1,$2,$3,$4,$5,$6,$7::text::jsonb,$8::text::jsonb)`, id, r.bucket, r.key, u.version, sig, r.id.owner, jsonArg(u.userMeta), jsonArg(u.meta))
		return err
	})
	if err != nil {
		_ = r.s.files.abort(r.r.Context(), c, id)
		return err
	}
	return r.xml("InitiateMultipartUploadResult", nodes{{"Bucket", r.bucket}, {"Key", r.key}, {"UploadId", id}})
}

// reserve counts size towards the upload, or gives it back when negative.
func (r *s3Request) reserve(id string, size, limit int64) error {
	fn := func(t *dbtx) error {
		u, err := t.multipart(id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if size >= 0 {
			if n, ok := readProgress(u.signature); !ok || n != u.progress {
				return newErr(400, "InvalidUploadSignature", "", "Invalid upload Signature")
			}
			if u.progress+size > limit {
				return errTooLarge("object")
			}
		}
		sig, err := signProgress(u.progress + size)
		if err != nil {
			return err
		}
		_, err = t.Exec(t.ctx, "UPDATE storage.s3_multipart_uploads SET in_progress_size=$2, upload_signature=$3 WHERE id=$1", id, u.progress+size, sig)
		return err
	}
	if size < 0 {
		return r.txDetached(fn)
	}
	return r.tx(r.s.super, fn)
}

func (r *s3Request) addPart(id string, u *multipartUpload, n int, size int64, etag string) error {
	return r.txDetached(func(t *dbtx) error {
		_, err := t.Exec(t.ctx, `INSERT INTO storage.s3_multipart_uploads_parts (upload_id,version,part_number,size,etag,key,bucket_id,owner_id)
 VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, id, u.version, n, size, etag, r.key, r.bucket, r.id.owner)
		return err
	})
}

func (r *s3Request) uploadPart() error {
	b, err := r.superBucket(r.bucket)
	if err != nil {
		// The upload is looked up first, and cannot exist without a bucket.
		b = &bucket{}
	}
	limit := r.s.limitFor(b)
	if err := r.decodeBody(maxPart); err != nil {
		return err
	}
	size := r.r.ContentLength
	if size < 0 || len(r.r.TransferEncoding) > 0 && !strings.HasPrefix(r.hdr.str("x-amz-content-sha256"), "STREAMING-") {
		return errNoLength()
	}
	id, u, err := r.upload()
	if err != nil {
		return err
	}
	if err := r.mayWritePart(u, true); err != nil {
		return err
	}
	if err := r.reserve(id, size, limit); err != nil {
		return err
	}
	n := int(r.query.int("partNumber", 0))
	body := &exactReader{r: r.r.Body, min: size, max: size}
	etag, err := r.s.files.putPart(r.r.Context(), r.s.contentOf(r.bucket, r.key, u.version), id, n, body, size)
	if err == nil {
		err = r.addPart(id, u, n, size, etag)
	}
	if err != nil {
		_ = r.reserve(id, -size, 0)
		return err
	}
	r.w.Header().Set("Etag", etag)
	r.w.Header().Set("Access-Control-Expose-Headers", "etag")
	return r.done(200, nil)
}

var copyRangeRe = regexp.MustCompile(`^bytes=(\d{1,16})-(\d{1,16})$`)

func (r *s3Request) copyPart() error {
	srcBucket, srcKey, err := r.copySource()
	if err != nil {
		return err
	}
	if srcBucket == "" {
		return errNoSuchBucket("")
	}
	if srcKey == "" {
		return errNoSuchKey("")
	}
	id, u, err := r.upload()
	if err != nil {
		return err
	}
	src, err := r.find(r.id, srcBucket, srcKey, nil)
	if err != nil {
		return err
	}
	size, _ := metaInt(src.meta(), "size")
	from, to := int64(0), size-1
	if v := r.r.Header.Get("X-Amz-Copy-Source-Range"); v != "" {
		badRange := newErr(400, "InvalidRange", "", "invalid range provided")
		m := copyRangeRe.FindStringSubmatch(v)
		if m == nil {
			return badRange
		}
		from, _ = strconv.ParseInt(m[1], 10, 64)
		to, _ = strconv.ParseInt(m[2], 10, 64)
		if from > to || to >= size {
			return badRange
		}
	}
	b, err := r.superBucket(r.bucket)
	if err != nil {
		return err
	}
	if err := r.mayWritePart(u, true); err != nil {
		return err
	}
	size = to - from + 1
	if err := r.reserve(id, size, r.s.limitFor(b)); err != nil {
		return err
	}
	n := int(r.query.int("partNumber", 0))
	etag, modified, err := r.s.files.copyPart(r.r.Context(), r.s.contentOf(r.bucket, r.key, u.version), id, n,
		r.s.contentOf(srcBucket, srcKey, src.version()), from, to)
	if err == nil {
		err = r.addPart(id, u, n, size, etag)
	}
	if err != nil {
		_ = r.reserve(id, -size, 0)
		return err
	}
	return r.xml("CopyPartResult", nodes{{"ETag", etag}, {"LastModified", iso(modified)}})
}

type partRow struct {
	number  int
	size    int64
	etag    string
	created *jsTime
}

func (r *s3Request) parts(as identity, id string, after, limit int64) (out []partRow, err error) {
	err = r.tx(as, func(t *dbtx) error {
		rows, err := t.Query(t.ctx, `SELECT DISTINCT ON (part_number) part_number,size,etag,created_at FROM storage.s3_multipart_uploads_parts
 WHERE upload_id=$1 AND part_number>$2 ORDER BY part_number, created_at DESC LIMIT $3`, id, after, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p partRow
			if err := rows.Scan(&p.number, &p.size, &p.etag, &p.created); err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

func (r *s3Request) listParts() error {
	id, _, err := r.upload()
	if err != nil {
		return err
	}
	limit, marker := r.query.int("max-parts", 1000), r.query.opt("part-number-marker")
	after, _ := strconv.ParseInt(deref(marker), 10, 64)
	list, err := r.parts(r.id, id, after, limit+1)
	if err != nil {
		return err
	}
	more := int64(len(list)) > limit
	if more {
		list = list[:limit]
	}
	out := nodes{{"Bucket", r.bucket}, {"Key", r.key}, {"UploadId", id}}
	out.add("PartNumberMarker", marker)
	if more {
		out.add("NextPartNumberMarker", list[len(list)-1].number)
	}
	out.add("MaxParts", limit)
	out.add("IsTruncated", more)
	for _, p := range list {
		n := nodes{{"PartNumber", p.number}, {"Size", p.size}}
		n.add("LastModified", p.created)
		n.add("ETag", p.etag)
		out.add("Part", n)
	}
	return r.xml("ListPartsResult", out)
}

func (r *s3Request) completeMultipart() error {
	var in struct {
		XMLName xml.Name
		Part    []struct {
			Number *int    `xml:"PartNumber"`
			ETag   *string `xml:"ETag"`
		} `xml:"Part"`
		Inner string `xml:",innerxml"`
	}
	if err := readXML(r.r.Body, &in); err != nil {
		return err
	}
	if in.XMLName.Local != "" && in.Inner == "" {
		return errInvalidRequest("Body, CompleteMultipartUpload must be object")
	}
	parts := make([]partRef, len(in.Part))
	for i, p := range in.Part {
		at := "Body, CompleteMultipartUpload, Part, " + strconv.Itoa(i)
		switch {
		case p.Number == nil:
			return errInvalidRequest(at + " must have required property 'PartNumber'")
		case p.ETag == nil:
			return errInvalidRequest(at + " must have required property 'ETag'")
		case *p.Number < 1:
			return errInvalidRequest(at + ", PartNumber must be >= 1")
		case *p.Number > 10000:
			return errInvalidRequest(at + ", PartNumber must be <= 10000")
		}
		parts[i] = partRef{*p.Number, *p.ETag}
	}
	only, err := createOnly(headerPtr(r.r.Header, "If-None-Match"))
	if err != nil {
		return err
	}
	id, u, err := r.upload()
	if err != nil {
		return err
	}
	if err := r.mayWritePart(u, !only); err != nil {
		return asPrecondition(err, only)
	}
	for i := 1; i < len(parts); i++ {
		if parts[i].Number <= parts[i-1].Number {
			return newErr(400, "InvalidPartOrder", "", "The list of parts was not in ascending order. Parts must be ordered by part number.")
		}
	}
	if len(parts) == 0 {
		rows, err := r.parts(r.s.super, id, 0, 10000)
		if err != nil {
			return err
		}
		for _, p := range rows {
			parts = append(parts, partRef{p.number, p.etag})
		}
	}
	version, err := r.s.files.complete(r.r.Context(), r.s.contentOf(r.bucket, r.key, u.version), id, parts)
	if err != nil {
		return err
	}
	m, err := r.s.files.head(r.r.Context(), r.s.contentOf(r.bucket, r.key, version))
	if err != nil {
		return err
	}
	w := write{bucket: r.bucket, name: r.key, version: version, owner: r.id.owner, meta: m.stored(), userMeta: u.userMeta, upsert: !only}
	_, err = r.finish(r.id, w, m.size)
	if err == nil || (only && isCode(err, "KeyAlreadyExists")) {
		if e := r.forget(id); err == nil {
			err = e
		}
	}
	if err != nil {
		return asPrecondition(err, only)
	}
	return r.xml("CompleteMultipartUploadResult", nodes{{"Location", r.bucket + "/" + r.key}, {"Bucket", r.bucket}, {"Key", r.key}, {"ETag", m.etag}})
}

func (r *s3Request) forget(id string) error {
	return r.txDetached(func(t *dbtx) error {
		_, err := t.Exec(t.ctx, "DELETE FROM storage.s3_multipart_uploads WHERE id=$1", id)
		return err
	})
}

func (r *s3Request) abortMultipart() error {
	id, u, err := r.upload()
	if err != nil {
		return err
	}
	if err := r.mayWritePart(u, true); err != nil {
		return err
	}
	if err := r.s.files.abort(r.r.Context(), r.s.contentOf(r.bucket, r.key, u.version), id); err != nil && !isCode(err, "NoSuchUpload") {
		return err
	}
	return r.done(204, r.forget(id))
}

var _ io.Reader = (*exactReader)(nil)
