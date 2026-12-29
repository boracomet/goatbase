package storage

import (
	"context"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	sizeLimit = &schema{nullable: true, anyOf: []*schema{
		intMin(0), {typ: "string", pattern: regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?(?:[gG][bB]|[mM][bB]|[kK][bB]|[bB])$`)}}}
	mimeList     = &schema{typ: "array", nullable: true, items: str}
	createBucket = &schema{typ: "object", required: []string{"name"}, props: []prop{
		{"name", str}, {"id", str}, {"public", boolean}, {"type", enumOf("STANDARD", "ANALYTICS")},
		{"versioning_status", enumOf("DISABLED", "ENABLED")}, {"file_size_limit", sizeLimit}, {"allowed_mime_types", mimeList}}}
	updateBucket = &schema{typ: "object", props: []prop{{"public", boolean}, {"file_size_limit", sizeLimit},
		{"allowed_mime_types", mimeList}, {"versioning_status", enumOf("ENABLED", "SUSPENDED")}}}
	listBuckets = &schema{typ: "object", props: []prop{{"limit", intMin(1)}, {"offset", intMin(0)},
		{"sortColumn", enumOf("id", "name", "created_at", "updated_at")}, {"sortOrder", enumOf("asc", "desc")}, {"search", str}}}
)

func (q *request) bucketLimits() (limit *int64, mimes []string, err error) {
	switch v := q.body["file_size_limit"].(type) {
	case float64:
		n := clampInt(v)
		limit = &n
	case string:
		n, err := parseSize(v)
		if err != nil {
			return nil, nil, err
		}
		limit = &n
	}
	if limit != nil && *limit > q.s.cfg.FileSizeLimit {
		return nil, nil, errTooLarge("object")
	}
	if list, ok := q.body["allowed_mime_types"].([]any); ok {
		in := []string{}
		for _, m := range list {
			if s, _ := m.(string); s != "" {
				in = append(in, s)
			}
		}
		if mimes, err = normalizeMimes(in); err != nil {
			return nil, nil, err
		}
	}
	return limit, mimes, nil
}

func (q *request) createBucket() error {
	name := q.body.str("name")
	id := q.body.str("id")
	if id == "" {
		id = name
	}
	if err := q.newBucket(id, name, q.body.bool("public")); err != nil {
		return err
	}
	return q.json(struct {
		Name string `json:"name"`
	}{name})
}

func (q *request) newBucket(id, name string, public bool) error {
	if strings.TrimSpace(name) != name || !bucketNameRe.MatchString(name) || strings.HasSuffix(name, icebergSuffix) {
		return errBucketName(name)
	}
	if q.body.str("versioning_status") == "ENABLED" {
		return errFeature(id, "object versioning")
	}
	if q.body.str("type") == "ANALYTICS" {
		return errFeature("iceberg_catalog", "Iceberg buckets are not enabled for this tenant")
	}
	limit, mimes, err := q.bucketLimits()
	if err != nil {
		return err
	}
	if q.s.lite != nil {
		return q.liteNewBucket(id, name, public, mimes, limit)
	}
	return q.tx(q.id, func(t *dbtx) error {
		_, err := t.Exec(t.ctx, `INSERT INTO storage.buckets (id,name,owner,owner_id,public,allowed_mime_types,file_size_limit,type,versioning_status)
 VALUES ($1,$2,$3::text::uuid,$4,$5,$6,$7,'STANDARD','DISABLED')`, id, name, ownerUUID(q.id.owner), q.id.owner, public, mimes, limit)
		if err = mapPG(err); isCode(err, "ResourceAlreadyExists") {
			return newErr(409, "BucketAlreadyExists", "Duplicate", "The resource already exists").at(id)
		}
		return err
	})
}

type bucketJSON struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Owner    string   `json:"owner"`
	Public   bool     `json:"public"`
	Type     *string  `json:"type,omitempty"`
	Versions *string  `json:"versioning_status,omitempty"`
	Limit    *int64   `json:"file_size_limit"`
	Mimes    []string `json:"allowed_mime_types"`
	Created  *jsTime  `json:"created_at"`
	Updated  *jsTime  `json:"updated_at"`
}

func (b *bucket) json(typ, versions bool) bucketJSON {
	j := bucketJSON{ID: b.ID, Name: b.Name, Owner: deref(b.Owner), Public: b.Public, Limit: b.SizeLimit, Mimes: b.Mimes, Created: b.Created, Updated: b.Updated}
	if typ {
		j.Type = &b.Type
	}
	if versions {
		j.Versions = &b.Versions
	}
	return j
}

func (q *request) getBucket() error {
	b, err := q.bucketAs(q.id, q.bucket)
	if err != nil {
		return err
	}
	return q.json(b.json(false, true))
}

var (
	oldStorage3 = regexp.MustCompile(`(?i)supabase-py/storage3 v(\d+)\.(\d+)\.(\d+)`)
	oldPython   = regexp.MustCompile(`(?i)supabase-py/(\d+)\.(\d+)\.(\d+)`)
)

func olderThan(re *regexp.Regexp, agent string, want ...int) bool {
	m := re.FindStringSubmatch(agent)
	if m == nil {
		return false
	}
	for i, w := range want {
		if n, _ := strconv.Atoi(m[i+1]); n != w {
			return n < w
		}
	}
	return false
}

type bucketQuery struct {
	limit, offset       int64
	sort, order, search string
	prefix, startAfter  string
}

func (t *dbtx) buckets(o bucketQuery) ([]*bucket, error) {
	sql, args := "SELECT "+bucketCols+" FROM storage.buckets WHERE true", []any{}
	arg := func(v any) string { args = append(args, v); return "$" + strconv.Itoa(len(args)) }
	if o.search != "" {
		sql += " AND name ILIKE " + arg("%"+escapeLike(o.search)+"%")
	}
	if o.prefix != "" {
		sql += ` AND name COLLATE "C" LIKE ` + arg(escapeLike(o.prefix)+"%")
	}
	if o.startAfter != "" {
		sql += " AND name > " + arg(o.startAfter)
	}
	if o.sort != "" { // a schema enum, never free text
		sql += ` ORDER BY "` + o.sort + `" `
		if o.order == "desc" {
			sql += "DESC"
		} else {
			sql += "ASC"
		}
	}
	if o.limit > 0 {
		sql += " LIMIT " + arg(o.limit)
	}
	if o.offset > 0 {
		sql += " OFFSET " + arg(o.offset)
	}
	rows, err := t.Query(t.ctx, sql, args...)
	if err != nil {
		return nil, mapPG(err)
	}
	defer rows.Close()
	out := []*bucket{}
	for rows.Next() {
		b := &bucket{}
		if err := rows.Scan(b.dest()...); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, mapPG(rows.Err())
}

func (q *request) listBuckets() error {
	o := bucketQuery{limit: q.query.int("limit", 0), offset: q.query.int("offset", 0),
		sort: q.query.str("sortColumn"), order: q.query.str("sortOrder"), search: q.query.str("search")}
	var list []*bucket
	var err error
	if q.s.lite != nil {
		list, err = q.liteListBuckets(o)
	} else {
		err = q.tx(q.id, func(t *dbtx) (err error) { list, err = t.buckets(o); return })
	}
	if err != nil {
		return err
	}
	// Old Python clients fail on fields they do not know.
	extra := !olderThan(oldPython, q.r.Header.Get("X-Client-Info"), 2, 18, 0) && !olderThan(oldStorage3, q.r.UserAgent(), 0, 12, 1)
	out := make([]bucketJSON, len(list))
	for i, b := range list {
		out[i] = b.json(extra, extra)
	}
	return q.json(out)
}

func (q *request) updateBucket() error {
	const need = "body must have required property '"
	if len(q.body) == 0 {
		return errValidation("body must have required property 'public', body must have required property 'file_size_limit', " +
			"body must have required property 'allowed_mime_types', body must have required property 'versioning_status', body must match a schema in anyOf")
	}
	known := false
	for _, p := range updateBucket.props {
		known = known || q.body.has(p.name)
	}
	if !known {
		return errValidation(need + "public'")
	}
	if !bucketNameRe.MatchString(q.bucket) {
		return errBucketName(q.bucket)
	}
	if q.body.has("versioning_status") {
		return errFeature(q.bucket, "object versioning")
	}
	limit, mimes, err := q.bucketLimits()
	if err != nil {
		return err
	}
	if q.s.lite != nil {
		vals := map[string]any{}
		if q.body.has("public") {
			vals["public"] = liteFlag(q.body.bool("public"))
		}
		if q.body.has("file_size_limit") {
			vals["file_size_limit"] = liteLimit(limit)
		}
		if q.body.has("allowed_mime_types") {
			vals["allowed_mime_types"] = liteMimes(mimes)
		}
		if err := q.liteUpdateBucket(vals); err != nil {
			return err
		}
		return q.message("Successfully updated")
	}
	set, args := []string{}, []any{q.bucket}
	add := func(col string, v any) {
		args = append(args, v)
		set = append(set, col+"=$"+strconv.Itoa(len(args)))
	}
	if q.body.has("public") {
		add("public", q.body.bool("public"))
	}
	if q.body.has("file_size_limit") {
		add("file_size_limit", limit)
	}
	if q.body.has("allowed_mime_types") {
		add("allowed_mime_types", mimes)
	}
	err = q.tx(q.id, func(t *dbtx) error {
		tag, err := t.Exec(t.ctx, "UPDATE storage.buckets SET "+strings.Join(set, ",")+" WHERE id=$1", args...)
		if err == nil && tag.RowsAffected() == 0 {
			return errNoSuchBucket(q.bucket)
		}
		return err
	})
	if err != nil {
		return err
	}
	return q.message("Successfully updated")
}

func (q *request) dropBucket(id string) error {
	if q.s.lite != nil {
		return q.liteDropBucket(id)
	}
	return q.tx(q.id, func(t *dbtx) error {
		err := t.as(q.s.super, func(t *dbtx) error {
			if _, err := t.bucket(id, "FOR UPDATE"); err != nil {
				return err
			}
			var used bool
			err := t.QueryRow(t.ctx, "SELECT EXISTS (SELECT 1 FROM storage.objects WHERE bucket_id=$1)", id).Scan(&used)
			if err == nil && used {
				return newErr(409, "ResourceNotEmpty", "", "The bucket you tried to delete is not empty").at(id)
			}
			return err
		})
		if err != nil {
			return err
		}
		tag, err := t.Exec(t.ctx, "DELETE FROM storage.buckets WHERE id=$1", id)
		if err == nil && tag.RowsAffected() == 0 {
			return errNoSuchBucket(id)
		}
		return err
	})
}

func (q *request) deleteBucket() error {
	if err := q.dropBucket(q.bucket); err != nil {
		return err
	}
	return q.message("Successfully deleted")
}

const emptyBucketMax = 200000

// emptyBucket answers at once and deletes what existed at that moment.
func (q *request) emptyBucket() error {
	before := time.Now()
	id := q.bucket
	may := func(t *dbtx) error {
		if _, err := t.bucket(id, ""); err != nil {
			return err
		}
		var n int
		err := t.QueryRow(t.ctx, "SELECT count(*) FROM (SELECT 1 FROM storage.objects WHERE bucket_id=$1 LIMIT $2) x", id, emptyBucketMax+1).Scan(&n)
		if err == nil && n > emptyBucketMax {
			return newErr(409, "InvalidRequest", "", "Unable to empty the bucket because it contains too many objects")
		}
		return err
	}
	var err error
	if q.s.lite != nil {
		err = q.liteMayEmpty(id)
	} else {
		err = q.tx(q.id, may)
	}
	if err != nil {
		return err
	}
	q.headersJSON() // the request must not be read after it ends
	q.s.background(q.r.Context(), func(ctx context.Context) {
		for {
			n, err := q.emptyBatch(ctx, id, before)
			if err != nil {
				slog.Error("empty bucket", "bucket", id, "err", err)
			}
			if err != nil || n == 0 {
				return
			}
		}
	})
	return q.message("Empty bucket has been queued. Completion may take up to an hour.")
}

func (q *request) emptyBatch(ctx context.Context, id string, before time.Time) (int, error) {
	var gone []*object
	var err error
	if q.s.lite != nil {
		if gone, err = q.liteEmptyBatch(ctx, id, before); err != nil {
			return 0, err
		}
		return len(gone), q.s.files.remove(ctx, q.s.contents(gone))
	}
	err = q.txCtx(ctx, q.s.super, func(t *dbtx) (err error) {
		gone, err = scanObjects(t.Query(t.ctx, `DELETE FROM storage.objects WHERE id IN (SELECT id FROM storage.objects
 WHERE bucket_id=$1 AND created_at<$2 LIMIT 500 FOR UPDATE SKIP LOCKED) RETURNING `+objectCols, id, before))
		return
	})
	if err != nil {
		return 0, err
	}
	return len(gone), q.s.files.remove(ctx, q.s.contents(gone))
}
