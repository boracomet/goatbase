package storage

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const maxPaths = 1000 // objects per bulk request

var (
	transformProps = []prop{{"height", &schema{typ: "integer", min: f64(0)}}, {"width", &schema{typ: "integer", min: f64(0)}},
		{"resize", enumOf("cover", "contain", "fill")}, {"format", enumOf("origin", "avif", "webp")},
		{"quality", &schema{typ: "integer", min: f64(20), max: f64(100)}},
		{"gravity", enumOf("no", "so", "ea", "we", "noea", "nowe", "soea", "sowe", "ce", "sm", "fp")},
		{"x_offset", &schema{typ: "number"}}, {"y_offset", &schema{typ: "number"}}}
	signOne = &schema{typ: "object", required: []string{"expiresIn"}, props: []prop{{"expiresIn", intMin(1)},
		{"transform", &schema{typ: "object", props: transformProps}}, {"versionId", str}}}
	signMany = &schema{typ: "object", required: []string{"expiresIn", "paths"}, props: []prop{{"expiresIn", intMin(1)},
		{"paths", &schema{typ: "array", items: str, minItems: 1, maxItems: maxPaths}}}}
	deleteMany = &schema{typ: "object", required: []string{"prefixes"}, props: []prop{{"prefixes", &schema{typ: "array", minItems: 1,
		items: &schema{anyOf: []*schema{str, {typ: "object", required: []string{"path", "versionId"}, closed: true, props: []prop{{"path", str}, {"versionId", str}}}}}}}}}
	moveBody = &schema{typ: "object", required: []string{"bucketId", "sourceKey", "destinationKey"}, props: []prop{{"bucketId", str},
		{"sourceKey", str}, {"sourceVersionId", str}, {"destinationBucket", str}, {"destinationKey", str}}}
	copyBody = &schema{typ: "object", required: []string{"sourceKey", "bucketId", "destinationKey"}, props: []prop{{"bucketId", str},
		{"sourceKey", str}, {"sourceVersionId", str}, {"destinationBucket", str}, {"destinationKey", str},
		{"metadata", &schema{typ: "object", closed: true, props: []prop{{"cacheControl", str}, {"contentEncoding", str}, {"mimetype", str}}}},
		{"copyMetadata", boolean}}}
	tokenQuery  = &schema{typ: "object", required: []string{"token"}, props: []prop{{"download", str}, {"token", str}}}
	getQuery    = &schema{typ: "object", props: []prop{{"download", str}, {"versionId", str}}}
	renderQuery = &schema{typ: "object", props: append(slices.Clone(transformProps), prop{"download", str}, prop{"versionId", str})}
)

// find reads one object as id.
func (q *request) find(id identity, bucket, key string, version *string) (o *object, err error) {
	if err := validKey(key); err != nil {
		return nil, err
	}
	if q.s.lite != nil {
		return q.liteFind(id, bucket, key, version)
	}
	err = q.tx(id, func(t *dbtx) (err error) { o, err = t.object(bucket, key, version, ""); return })
	return o, err
}

// readable finds the object of a request on /object/<bucket>/<key>: public
// buckets are open to everyone, others need a token and pass RLS.
func (q *request) readable(public bool) (*object, error) {
	b, err := maybe(q.superBucket(q.bucket))
	if err != nil {
		return nil, err
	}
	if b == nil || (!q.authed && !b.Public) {
		return nil, errNoSuchBucket(q.bucket)
	}
	id := q.id
	if b.Public || public {
		id = q.s.super
	}
	return q.find(id, q.bucket, q.key, q.query.opt("versionId"))
}

func (q *request) publicObject() (*object, error) {
	b, err := maybe(q.superBucket(q.bucket))
	if err != nil {
		return nil, err
	}
	if b == nil || !b.Public {
		return nil, errNoSuchBucket(q.bucket)
	}
	return q.find(q.s.super, q.bucket, q.key, q.query.opt("versionId"))
}

func (q *request) getObject() error {
	o, err := q.readable(false)
	if err != nil {
		return err
	}
	return q.renderAsset(o, "")
}

func (q *request) getPublic() error {
	o, err := q.publicObject()
	if err != nil {
		return err
	}
	return q.renderAsset(o, "")
}

func (q *request) signedObject() (*object, *signedToken, error) {
	t, err := q.s.verifyURL(q.query.str("token"), q.bucket+"/"+q.key, scopeDownload)
	if err != nil {
		return nil, nil, err
	}
	o, err := q.find(q.s.super, q.bucket, q.key, t.version)
	return o, t, err
}

func (q *request) getSigned() error {
	o, t, err := q.signedObject()
	if err != nil {
		return err
	}
	return q.renderAsset(o, httpDate(t.exp))
}

func (q *request) headObject() error {
	o, err := q.readable(false)
	if err != nil {
		return err
	}
	return q.renderHead(o)
}

func (q *request) headPublic() error {
	o, err := q.publicObject()
	if err != nil {
		return err
	}
	return q.renderHead(o)
}

func (q *request) objectInfo() error {
	o, err := q.readable(false)
	if err != nil {
		return err
	}
	return q.renderInfo(o)
}

func (q *request) publicInfo() error {
	o, err := q.publicObject()
	if err != nil {
		return err
	}
	return q.renderInfo(o)
}

// Signed URLs

func escapeQuestion(p string) string { return strings.ReplaceAll(p, "?", "%3F") }

func (q *request) lifetime() (iat, exp int64, err error) {
	iat = time.Now().Unix()
	n := q.body.int("expiresIn", 0)
	if n < 1 || n > 9007199254740-iat {
		return 0, 0, errInvalidParam("expiresIn", "")
	}
	return iat, iat + n, nil
}

type signedURL struct {
	URL string `json:"signedURL"`
}

func (q *request) signObject() error {
	iat, exp, err := q.lifetime()
	if err != nil {
		return err
	}
	opt := transformFrom(q.body.sub("transform"))
	segs, err := opt.segments(true)
	if err != nil {
		return err
	}
	version := q.body.opt("versionId")
	if _, err := q.find(q.id, q.bucket, q.key, version); err != nil {
		return err
	}
	path := q.bucket + "/" + q.key
	c := downloadClaims{Transformations: strings.Join(segs, ","), Format: opt.format, URL: path, Scope: scopeDownload,
		VersionID: deref(version), Iat: iat, Exp: exp}
	base := "/object/sign/"
	if c.Transformations != "" {
		base = "/render/image/sign/"
	}
	return q.json(signedURL{base + escapeQuestion(path) + "?token=" + q.s.signURL(c)})
}

func (q *request) signObjects() error {
	iat, exp, err := q.lifetime()
	if err != nil {
		return err
	}
	var paths []string
	for _, p := range q.body["paths"].([]any) {
		paths = append(paths, p.(string))
	}
	have := map[string]bool{}
	var list []*object
	named := func(t *dbtx) (err error) {
		list, err = scanObjects(t.Query(t.ctx, "SELECT "+objectCols+` FROM storage.objects WHERE bucket_id=$1
 AND name COLLATE "C"=ANY($2::text[]) AND archived_at IS NULL AND NOT is_delete_marker`, q.bucket, paths))
		return err
	}
	if q.s.lite != nil {
		list, err = q.liteNamed(paths)
	} else {
		err = q.tx(q.id, named)
	}
	if err != nil {
		return err
	}
	for _, o := range list {
		have[o.Name] = true
	}
	type item struct {
		Error *string `json:"error"`
		Path  string  `json:"path"`
		URL   *string `json:"signedURL"`
	}
	out := make([]item, len(paths))
	for i, p := range paths {
		out[i].Path = p
		if !have[p] {
			msg := "Either the object does not exist or you do not have access to it"
			out[i].Error = &msg
			continue
		}
		path := q.bucket + "/" + p
		u := "/object/sign/" + escapeQuestion(path) + "?token=" + q.s.signURL(downloadClaims{URL: path, Scope: scopeDownload, Iat: iat, Exp: exp})
		out[i].URL = &u
	}
	return q.json(out)
}

func (q *request) signUpload() error {
	if err := validKey(q.key); err != nil {
		return err
	}
	upsert := q.r.Header.Get("X-Upsert") == "true"
	in := fileMeta{mime: q.r.Header.Get("Content-Type")}
	w := write{bucket: q.bucket, name: q.key, owner: q.id.owner, upsert: upsert, meta: probeMeta(in, "", q.r.ContentLength)}
	if in.mime == "" {
		delete(w.meta, "mimetype")
	}
	if v := q.r.Header.Get("X-Metadata"); v != "" {
		w.userMeta = parseUserMeta(v)
	}
	if err := q.mayUpload(q.id, w); err != nil {
		return err
	}
	now := time.Now().Unix()
	path := q.bucket + "/" + q.key
	tok := q.s.signURL(uploadClaims{Owner: q.id.owner, URL: path, Upsert: upsert, Scope: scopeUpload, Iat: now, Exp: now + uploadURLLife})
	return q.json(struct {
		URL   string `json:"url"`
		Token string `json:"token"`
	}{"/object/upload/sign/" + escapeQuestion(path) + "?token=" + tok, tok})
}

// Deleting

func (q *request) deleteOne(bucket, key string, version *string) error {
	if q.s.lite != nil {
		gone, err := q.liteDelete(bucket, key, version)
		if err == nil {
			q.dropContent(q.r.Context(), gone)
		}
		return err
	}
	var gone *object
	err := q.tx(q.s.super, func(t *dbtx) (err error) {
		if err := t.lockKeys(bucket + "/" + key); err != nil {
			return err
		}
		if gone, err = t.object(bucket, key, version, "FOR UPDATE"); err != nil {
			return err
		}
		err = t.test(q.id, func(t *dbtx) error {
			tag, err := t.Exec(t.ctx, "DELETE FROM storage.objects WHERE"+currentRow+"AND version IS NOT DISTINCT FROM $3 RETURNING name, version", bucket, key, gone.Version)
			if err == nil && tag.RowsAffected() == 0 {
				return errAccessDenied("Access denied")
			}
			return err
		})
		if err != nil {
			return err
		}
		tag, err := t.Exec(t.ctx, "DELETE FROM storage.objects WHERE id=$1::text::uuid", gone.ID)
		if err == nil && tag.RowsAffected() == 0 {
			return errAccessDenied("Access denied")
		}
		return err
	})
	if err != nil {
		return err
	}
	q.dropContent(q.r.Context(), gone)
	return nil
}

func (q *request) deleteObject() error {
	if err := q.deleteOne(q.bucket, q.key, q.query.opt("versionId")); err != nil {
		return err
	}
	return q.message("Successfully deleted")
}

// deleteNames removes the listed objects the caller may delete and returns
// their rows; the others are left out without an error.
func (q *request) deleteNames(bucket string, names []string) ([]*object, error) {
	all := []*object{}
	for batch := range slices.Chunk(names, 500) {
		var gone []*object
		var err error
		if q.s.lite != nil {
			if gone, err = q.liteDeleteNames(bucket, batch); err != nil {
				return all, err
			}
			q.dropContent(q.r.Context(), gone...)
			all = append(all, gone...)
			continue
		}
		err = q.tx(q.s.super, func(t *dbtx) error {
			keys := make([]string, len(batch))
			for i, n := range batch {
				keys[i] = bucket + "/" + n
			}
			if err := t.lockKeys(keys...); err != nil {
				return err
			}
			const where = ` WHERE bucket_id=$1 AND name COLLATE "C"=ANY($2::text[]) AND archived_at IS NULL`
			if _, err := t.Exec(t.ctx, "SELECT 1 FROM storage.objects"+where+` ORDER BY name COLLATE "C" FOR UPDATE`, bucket, batch); err != nil {
				return err
			}
			var may []string
			err := t.test(q.id, func(t *dbtx) error {
				rows, err := t.Query(t.ctx, "DELETE FROM storage.objects"+where+" RETURNING name", bucket, batch)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var n string
					if err := rows.Scan(&n); err != nil {
						return err
					}
					may = append(may, n)
				}
				return rows.Err()
			})
			if err != nil || len(may) == 0 {
				return err
			}
			gone, err = scanObjects(t.Query(t.ctx, "DELETE FROM storage.objects"+where+" RETURNING "+objectCols, bucket, may))
			return err
		})
		if err != nil {
			return all, err
		}
		q.dropContent(q.r.Context(), gone...)
		all = append(all, gone...)
	}
	return all, nil
}

func (q *request) deleteObjects() error {
	var names []string
	var pinned [][2]string
	for _, p := range q.body["prefixes"].([]any) {
		if s, ok := p.(string); ok {
			names = append(names, s)
		} else {
			v := values(p.(map[string]any))
			pinned = append(pinned, [2]string{v.str("path"), v.str("versionId")})
		}
	}
	if len(names)+len(pinned) > maxPaths {
		return errInvalidRequest("Bulk object requests are limited to " + strconv.Itoa(maxPaths) + " objects per request.")
	}
	gone, err := q.deleteNames(q.bucket, names)
	if err != nil {
		return err
	}
	for _, p := range pinned {
		o, err := maybe(q.find(q.s.super, q.bucket, p[0], &p[1]))
		if err != nil {
			return err
		}
		if o == nil {
			continue
		}
		if err := q.deleteOne(q.bucket, p[0], &p[1]); err == nil {
			gone = append(gone, o)
		} else if !isCode(err, "AccessDenied") && !isCode(err, "NoSuchKey") {
			return err
		}
	}
	out := make([]objectRow, len(gone))
	for i, o := range gone {
		out[i] = o.row()
	}
	return q.json(out)
}

// objectRow is a full row as the API returns it.
type objectRow struct {
	Name           string          `json:"name"`
	BucketID       string          `json:"bucket_id"`
	Owner          string          `json:"owner"`
	OwnerID        string          `json:"owner_id"`
	Version        string          `json:"version"`
	ID             string          `json:"id"`
	Updated        *jsTime         `json:"updated_at"`
	Created        *jsTime         `json:"created_at"`
	Accessed       *jsTime         `json:"last_accessed_at"`
	Metadata       json.RawMessage `json:"metadata"`
	UserMetadata   json.RawMessage `json:"user_metadata"`
	ArchivedAt     *jsTime         `json:"archived_at"`
	IsDeleteMarker *bool           `json:"is_delete_marker"`
	IsVersioned    *bool           `json:"is_versioned"`
}

func (o *object) row() objectRow {
	return objectRow{o.Name, o.BucketID, deref(o.Owner), deref(o.OwnerID), o.version(), deref(o.ID), o.Updated, o.Created, o.Accessed,
		o.Metadata, o.UserMetadata, o.ArchivedAt, o.IsDeleteMarker, o.IsVersioned}
}

// Copying and moving

type copyOptions struct {
	srcBucket, srcKey, dstBucket, dstKey string
	srcVersion                           *string
	upsert, keepMeta, partial            bool // partial: values not given keep the source's
	meta                                 fileMeta
	expires                              string
	userMeta                             json.RawMessage
	cond                                 func(fileMeta) error
}

func (q *request) copyObject(o copyOptions) (*object, fileMeta, error) {
	var m fileMeta
	if err := validKey(o.dstKey); err != nil {
		return nil, m, err
	}
	src, err := q.find(q.id, o.srcBucket, o.srcKey, o.srcVersion)
	if err != nil {
		return nil, m, err
	}
	row, userMeta := src.meta(), src.UserMetadata
	if !o.keepMeta {
		userMeta = o.userMeta
		for k, v := range map[string]string{"cacheControl": o.meta.cacheControl, "mimetype": o.meta.mime, "contentEncoding": o.meta.encoding, "expires": o.expires} {
			if v != "" {
				row[k] = v
			} else if !o.partial {
				delete(row, k)
			}
		}
	}
	w := write{bucket: o.dstBucket, name: o.dstKey, owner: q.id.owner, meta: row, userMeta: userMeta, upsert: o.upsert}
	if err := q.mayUpload(q.id, w); err != nil {
		return nil, m, err
	}
	w.version = uuid.NewString()
	from := q.s.contentOf(o.srcBucket, o.srcKey, src.version())
	if o.cond != nil {
		h, err := q.s.files.head(q.r.Context(), from)
		if err == nil {
			err = o.cond(h)
		}
		if err != nil {
			return nil, m, err
		}
	}
	var meta *fileMeta
	if !o.keepMeta {
		meta = &fileMeta{mime: metaString(row, "mimetype"), cacheControl: metaString(row, "cacheControl"), encoding: metaString(row, "contentEncoding")}
	}
	if m, err = q.s.files.copy(q.r.Context(), from, q.s.contentOf(o.dstBucket, o.dstKey, w.version), meta); err != nil {
		return nil, m, err
	}
	row["lastModified"], row["eTag"] = iso(m.modified), m.etag
	ctx := context.WithoutCancel(q.r.Context())
	if q.s.lite != nil {
		done, old, err := q.liteFinish(ctx, q.id, w, 0) // a copy may exceed the limit, as in the original
		done, err = q.settle(ctx, w, done, old, err)
		return done, m, err
	}
	var done, old *object
	err = q.txCtx(ctx, q.s.super, func(t *dbtx) (err error) {
		if err := t.lockKeys(o.dstBucket + "/" + o.dstKey); err != nil {
			return err
		}
		if _, err := t.bucket(o.dstBucket, "FOR SHARE"); err != nil {
			return err
		}
		if old, err = maybe(t.object(o.dstBucket, o.dstKey, nil, "FOR UPDATE")); err != nil {
			return err
		}
		if old != nil && !o.upsert {
			return errKeyExists(o.dstKey)
		}
		if err := t.authorize(q.id, w); err != nil {
			return err
		}
		w.upsert = true
		done, err = t.writeObject(w)
		return err
	})
	done, err = q.settle(ctx, w, done, old, err)
	return done, m, err
}

func (q *request) copy() error {
	b := q.body
	dst := b.str("destinationBucket")
	if dst == "" {
		dst = b.str("bucketId")
	}
	md := b.sub("metadata")
	enc, err := contentEncoding(md.str("contentEncoding"))
	if err != nil {
		return err
	}
	o := copyOptions{srcBucket: b.str("bucketId"), srcKey: b.str("sourceKey"), srcVersion: b.opt("sourceVersionId"), dstBucket: dst,
		dstKey: b.str("destinationKey"), upsert: q.r.Header.Get("X-Upsert") == "true", keepMeta: !b.has("copyMetadata") || b.bool("copyMetadata"),
		partial: true, meta: fileMeta{mime: md.str("mimetype"), cacheControl: md.str("cacheControl"), encoding: enc}}
	if v := q.r.Header.Get("X-Metadata"); v != "" {
		o.userMeta = parseUserMeta(v)
	}
	done, _, err := q.copyObject(o)
	if err != nil {
		return err
	}
	return q.json(struct {
		Key string `json:"Key"`
		ID  string `json:"Id"`
		objectRow
	}{dst + "/" + o.dstKey, deref(done.ID), done.row()})
}

type moved struct {
	Message string `json:"message"`
	Version string `json:"version"`
}

func (q *request) move() error {
	from, src, dst := q.body.str("bucketId"), q.body.str("sourceKey"), q.body.str("destinationKey")
	to := q.body.str("destinationBucket")
	if to == "" {
		to = from
	}
	if err := validKey(dst); err != nil {
		return err
	}
	same := from == to && src == dst
	keys := []string{from + "/" + src, to + "/" + dst}
	version := uuid.NewString()
	pinned := q.body.opt("sourceVersionId")

	// rename is what the caller must be allowed to do; meta is only written
	// for real.
	rename := func(t *dbtx, row *object, meta map[string]any) error {
		sql, args := "UPDATE storage.objects SET name=$4, bucket_id=$5, version=$6", []any{from, src, row.Version, dst, to, version}
		if q.id.owner != nil {
			args = append(args, *q.id.owner)
			sql += ", owner_id=$" + strconv.Itoa(len(args))
			if u := ownerUUID(q.id.owner); u != nil {
				sql += ", owner=$" + strconv.Itoa(len(args)) + "::text::uuid"
			}
		}
		if meta != nil {
			args = append(args, jsonArg(meta))
			sql += ", metadata=$" + strconv.Itoa(len(args)) + "::text::jsonb"
		}
		tag, err := t.Exec(t.ctx, sql+" WHERE"+currentRow+"AND version IS NOT DISTINCT FROM $3", args...)
		if err == nil && tag.RowsAffected() == 0 {
			return errNoSuchKey(src)
		}
		return mapWrite(err, dst)
	}
	free := func(t *dbtx) error {
		if same {
			return nil
		}
		return t.as(q.s.super, func(t *dbtx) error {
			if o, err := maybe(t.object(to, dst, nil, "FOR UPDATE")); err != nil || o == nil {
				return err
			}
			return errKeyExists(dst)
		})
	}

	var row *object
	var err error
	lm := renaming{from, src, to, dst, version, pinned}
	may := func(t *dbtx) error {
		return t.test(q.id, func(t *dbtx) (err error) {
			if err := t.lockKeys(keys...); err != nil {
				return err
			}
			if row, err = t.object(from, src, pinned, ""); err != nil {
				return err
			}
			if err := free(t); err != nil {
				return err
			}
			return rename(t, row, nil)
		})
	}
	if q.s.lite != nil {
		row, err = q.liteMayMove(lm)
	} else {
		err = q.tx(q.id, may)
	}
	if err != nil {
		return err
	}
	if same && pinned == nil {
		return q.json(moved{"Successfully moved", row.version()})
	}

	old := q.s.contentOf(from, src, row.version())
	m, err := q.s.files.copy(q.r.Context(), old, q.s.contentOf(to, dst, version), nil)
	if err != nil {
		return err
	}
	ctx := context.WithoutCancel(q.r.Context())
	swap := func(t *dbtx) error {
		if err := t.lockKeys(keys...); err != nil {
			return err
		}
		if _, err := t.bucket(to, "FOR SHARE"); err != nil {
			return err
		}
		cur, err := t.object(from, src, pinned, "FOR UPDATE")
		if err != nil {
			return err
		}
		if *cur.ID != *row.ID || cur.version() != row.version() {
			return errLocked()
		}
		if err := free(t); err != nil {
			return err
		}
		if err := t.test(q.id, func(t *dbtx) error { return rename(t, cur, nil) }); err != nil {
			return err
		}
		meta := cur.meta()
		m.orStored(meta)
		for k, v := range m.stored() {
			meta[k] = v
		}
		return rename(t, cur, meta)
	}
	if q.s.lite != nil {
		err = q.liteMove(ctx, lm, row, m)
	} else {
		err = q.txCtx(ctx, q.s.super, swap)
	}
	if err != nil {
		q.discard(ctx, to, dst, version)
		return err
	}
	q.dropContent(ctx, &object{BucketID: from, Name: src, Version: row.Version})
	return q.json(moved{"Successfully moved", version})
}

func headerPtr(h http.Header, k string) *string {
	if v, ok := h[k]; ok {
		s := strings.Join(v, ", ")
		return &s
	}
	return nil
}
