package storage

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"gobibase/internal/config"
	"gobibase/internal/jwt"
	litedb "gobibase/internal/lite/db"
)

// NewLite starts the service of the SQLite mode: the same handlers and files,
// with the rows and policies of an SQLite database. Resumable uploads and the
// S3 protocol are left out.
func NewLite(ctx context.Context, cfg *config.Config, v *jwt.Verifier, db *litedb.DB) (http.Handler, error) {
	s := &Server{cfg: cfg, verifier: v, lite: db, images: make(chan struct{}, 2), ctx: ctx}
	s.super = identity{role: "service_role", claims: `{"role":"service_role"}`}
	if err := s.openFiles(); err != nil {
		return nil, err
	}
	return s, nil
}

func errLite(what string) *Error {
	e := newErr(501, "NotImplemented", "", what+" not supported in SQLite mode")
	e.REST = 501
	return e
}

// litetx is a transaction of the SQLite mode for one caller. There is one
// writer at a time, so nothing has to be locked.
type litetx struct {
	*litedb.Tx
	c *litedb.Caller
}

func (q *request) liteCaller(id identity) (*litedb.Caller, error) {
	if id.role == "service_role" {
		return litedb.Admin, nil
	}
	if id.role != "anon" && id.role != "authenticated" {
		e := errAccessDenied("Invalid role")
		e.REST = 403
		return nil, e
	}
	c := &litedb.Caller{Role: id.role}
	return c, json.Unmarshal([]byte(id.claims), &c.Claims)
}

func (q *request) liteRead(id identity, f func(*litetx) error) error {
	c, err := q.liteCaller(id)
	if err == nil {
		err = q.s.lite.Read(q.r.Context(), func(tx *litedb.Tx) error { return f(&litetx{tx, c}) })
	}
	return mapPG(err)
}

func (q *request) liteWrite(ctx context.Context, id identity, f func(*litetx) error) error {
	c, err := q.liteCaller(id)
	if err == nil {
		err = q.s.lite.Write(ctx, func(tx *litedb.Tx) error { return f(&litetx{tx, c}) })
	}
	return mapPG(err)
}

// asAdmin is for what the service has to know whatever the caller may see.
func (t *litetx) asAdmin() *litetx { return &litetx{t.Tx, litedb.Admin} }

const (
	liteBuckets = "storage.buckets"
	liteObjects = "storage.objects"
)

func (t *litetx) table(name string) *litedb.Table { return t.S.Tables[name] }

// from starts a query on the rows the caller may see for all commands.
func (t *litetx) from(table, cols string, cmds ...string) (*litedb.SQL, error) {
	b := (&litedb.SQL{}).W("SELECT ", cols, " FROM ")
	return b, t.S.Source(b, t.c, t.table(table), "t", cmds...)
}

// row makes a row of the columns that are set.
func (t *litetx) row(table string, vals map[string]any) litedb.Row {
	r, tb := litedb.Row{}, t.table(table)
	for i := range tb.Columns {
		if v, ok := vals[tb.Columns[i].Name]; ok {
			r.Cols, r.Vals = append(r.Cols, &tb.Columns[i]), append(r.Vals, v)
		}
	}
	return r
}

func (t *litetx) now() (any, error) {
	var v any
	_, err := t.Row((&litedb.SQL{}).W("SELECT now()"), &v)
	return v, err
}

// Buckets

const liteBucketCols = `"\id", id, name, owner, public, type, file_size_limit, allowed_mime_types, created_at, updated_at`

func (t *litetx) buckets(b *litedb.SQL) (out []*bucket, ids []int64, err error) {
	out = []*bucket{}
	err = t.Rows(b, func(scan func(...any) error) error {
		x, id, mimes := &bucket{Versions: "DISABLED"}, int64(0), []byte(nil)
		if err := scan(&id, &x.ID, &x.Name, &x.Owner, &x.Public, &x.Type, &x.SizeLimit, &mimes, &x.Created, &x.Updated); err != nil {
			return err
		}
		if mimes != nil {
			if err := json.Unmarshal(mimes, &x.Mimes); err != nil {
				return err
			}
		}
		out, ids = append(out, x), append(ids, id)
		return nil
	})
	return
}

func (t *litetx) bucket(id string, cmds ...string) (*bucket, int64, error) {
	b, err := t.from(liteBuckets, liteBucketCols, append([]string{"SELECT"}, cmds...)...)
	if err != nil {
		return nil, 0, err
	}
	list, ids, err := t.buckets(b.W(" WHERE id = ").Arg(id))
	if err != nil {
		return nil, 0, err
	}
	if len(list) == 0 {
		return nil, 0, errNoSuchBucket(id)
	}
	return list[0], ids[0], nil
}

func (q *request) liteBucket(id identity, name string) (b *bucket, err error) {
	err = q.liteRead(id, func(t *litetx) (err error) { b, _, err = t.bucket(name); return })
	return b, err
}

func (q *request) liteListBuckets(o bucketQuery) (list []*bucket, err error) {
	err = q.liteRead(q.id, func(t *litetx) error {
		b, err := t.from(liteBuckets, liteBucketCols, "SELECT")
		if err != nil {
			return err
		}
		if o.search != "" {
			b.W(" WHERE gobi_like(name, ").Arg("%" + escapeLike(o.search) + "%").W(", 1)")
		}
		if o.sort != "" { // a schema enum, never free text
			b.W(" ORDER BY ", litedb.Quote(o.sort))
			if o.order == "desc" {
				b.W(" DESC")
			}
		}
		if o.limit <= 0 {
			o.limit = -1
		}
		list, _, err = t.buckets(b.W(" LIMIT ").Arg(o.limit).W(" OFFSET ").Arg(o.offset))
		return err
	})
	return
}

func liteMimes(m []string) any {
	if m == nil {
		return nil
	}
	return jsonArg(json.RawMessage(encodeJSON(m)))
}

func liteLimit(n *int64) any {
	if n == nil {
		return nil
	}
	return *n
}

func liteText(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func liteFlag(b bool) any {
	if b {
		return int64(1)
	}
	return int64(0)
}

func liteOwner(vals map[string]any, owner *string) {
	if owner == nil {
		return
	}
	vals["owner_id"] = *owner
	if u := ownerUUID(owner); u != nil {
		vals["owner"] = strings.ToLower(*u)
	}
}

func (q *request) liteNewBucket(id, name string, public bool, mimes []string, limit *int64) error {
	err := q.liteWrite(q.r.Context(), q.id, func(t *litetx) error {
		vals := map[string]any{"id": id, "name": name, "public": liteFlag(public), "allowed_mime_types": liteMimes(mimes), "file_size_limit": liteLimit(limit)}
		liteOwner(vals, q.id.owner)
		_, _, err := t.Insert(t.c, t.table(liteBuckets), []litedb.Row{t.row(liteBuckets, vals)}, false, nil)
		return err
	})
	if isCode(err, "ResourceAlreadyExists") {
		return newErr(409, "BucketAlreadyExists", "Duplicate", "The resource already exists").at(id)
	}
	return err
}

func (q *request) liteUpdateBucket(vals map[string]any) error {
	return q.liteWrite(q.r.Context(), q.id, func(t *litetx) error {
		_, id, err := t.bucket(q.bucket, "UPDATE")
		if err != nil {
			return err
		}
		r := t.row(liteBuckets, vals)
		_, err = t.Update(t.c, t.table(liteBuckets), &r, []int64{id}, true)
		return err
	})
}

func (q *request) liteDropBucket(id string) error {
	return q.liteWrite(q.r.Context(), q.id, func(t *litetx) error {
		if _, _, err := t.asAdmin().bucket(id); err != nil {
			return err
		}
		n, err := t.asAdmin().count(id, 1)
		if err != nil {
			return err
		}
		if n > 0 {
			return newErr(409, "ResourceNotEmpty", "", "The bucket you tried to delete is not empty").at(id)
		}
		_, key, err := t.bucket(id, "DELETE")
		if err != nil {
			return err
		}
		return t.Delete(t.c, t.table(liteBuckets), []int64{key})
	})
}

// count counts the objects of a bucket up to a maximum.
func (t *litetx) count(bucket string, most int) (n int, err error) {
	b := (&litedb.SQL{}).W("SELECT count(*) FROM (SELECT 1 FROM ")
	if err := t.S.Source(b, t.c, t.table(liteObjects), "t", "SELECT"); err != nil {
		return 0, err
	}
	_, err = t.Row(b.W(" WHERE bucket_id = ").Arg(bucket).W(" LIMIT ").Arg(most).W(")"), &n)
	return n, err
}

func (q *request) liteMayEmpty(id string) error {
	return q.liteRead(q.id, func(t *litetx) error {
		if _, _, err := t.bucket(id); err != nil {
			return err
		}
		n, err := t.count(id, emptyBucketMax+1)
		if err == nil && n > emptyBucketMax {
			return newErr(409, "InvalidRequest", "", "Unable to empty the bucket because it contains too many objects")
		}
		return err
	})
}

func (q *request) liteEmptyBatch(ctx context.Context, id string, before time.Time) (gone []*object, err error) {
	err = q.liteWrite(ctx, q.s.super, func(t *litetx) error {
		b, err := t.from(liteObjects, liteObjectCols, "SELECT")
		if err != nil {
			return err
		}
		b.W(" WHERE bucket_id = ").Arg(id).W(" AND created_at <= ").Arg(before.UTC().Format("2006-01-02T15:04:05.999999")).W(" LIMIT 500")
		var ids []int64
		if gone, ids, err = t.objects(b); err != nil {
			return err
		}
		return t.Delete(t.c, t.table(liteObjects), ids)
	})
	return
}

// Objects

const liteObjectCols = `"\id", name, bucket_id, owner, owner_id, version, id, updated_at, created_at, last_accessed_at, metadata, user_metadata`

func (t *litetx) objects(b *litedb.SQL) (out []*object, ids []int64, err error) {
	out = []*object{}
	err = t.Rows(b, func(scan func(...any) error) error {
		o, id := &object{IsDeleteMarker: new(false), IsVersioned: new(false)}, int64(0)
		err := scan(&id, &o.Name, &o.BucketID, &o.Owner, &o.OwnerID, &o.Version, &o.ID, &o.Updated, &o.Created, &o.Accessed,
			(*[]byte)(&o.Metadata), (*[]byte)(&o.UserMetadata))
		out, ids = append(out, o), append(ids, id)
		return err
	})
	return
}

func (t *litetx) object(bucket, name string, version *string, cmds ...string) (*object, int64, error) {
	b, err := t.from(liteObjects, liteObjectCols, append([]string{"SELECT"}, cmds...)...)
	if err != nil {
		return nil, 0, err
	}
	b.W(" WHERE bucket_id = ").Arg(bucket).W(" AND name = ").Arg(name)
	if version != nil {
		b.W(" AND version = ").Arg(*version)
	}
	list, ids, err := t.objects(b)
	if err != nil {
		return nil, 0, err
	}
	if len(list) == 0 {
		return nil, 0, errNoSuchKey(name)
	}
	return list[0], ids[0], nil
}

func (t *litetx) named(bucket string, names []string, cmds ...string) ([]*object, []int64, error) {
	b, err := t.from(liteObjects, liteObjectCols, cmds...)
	if err != nil {
		return nil, nil, err
	}
	b.W(" WHERE bucket_id = ").Arg(bucket).W(" AND name IN (SELECT value FROM json_each(").Arg(string(encodeJSON(names))).W("))")
	return t.objects(b)
}

func (q *request) liteFind(id identity, bucket, key string, version *string) (o *object, err error) {
	err = q.liteRead(id, func(t *litetx) (err error) { o, _, err = t.object(bucket, key, version); return })
	return o, err
}

func (q *request) liteNamed(names []string) (list []*object, err error) {
	err = q.liteRead(q.id, func(t *litetx) (err error) { list, _, err = t.named(q.bucket, names, "SELECT"); return })
	return
}

// write inserts or replaces the row of an object as the caller.
func (t *litetx) write(w write) error {
	now, err := t.now()
	if err != nil {
		return err
	}
	vals := map[string]any{"name": w.name, "bucket_id": w.bucket, "version": w.version, "updated_at": now}
	liteOwner(vals, w.owner)
	if w.meta != nil {
		vals["metadata"] = jsonArg(w.meta)
	}
	if v := jsonArg(w.userMeta); v != nil {
		vals["user_metadata"] = v
	}
	var on *litedb.Conflict
	if w.upsert {
		on = &litedb.Conflict{Cols: []string{"bucket_id", "name"}, Update: true}
	}
	_, _, err = t.Insert(t.c, t.table(liteObjects), []litedb.Row{t.row(liteObjects, vals)}, false, on)
	return mapWrite(err, w.name)
}

func (q *request) liteMayUpload(caller identity, w write) error {
	return q.liteWrite(q.r.Context(), caller, func(t *litetx) error {
		w.version = uuid.NewString()
		if err := t.write(w); err != nil {
			return err
		}
		return litedb.ErrRollback
	})
}

// liteFinish stores the row of an uploaded or copied object with the rights
// of the caller. It returns the new and the replaced one.
func (q *request) liteFinish(ctx context.Context, caller identity, w write, size int64) (done, old *object, err error) {
	err = q.liteWrite(ctx, caller, func(t *litetx) error {
		su := t.asAdmin()
		b, _, err := su.bucket(w.bucket)
		if err != nil {
			return err
		}
		if old, _, err = su.object(w.bucket, w.name, nil); err != nil && !isCode(err, "NoSuchKey") {
			return err
		}
		if size > q.s.limitFor(b) {
			return errTooLarge("object")
		}
		if old != nil && !w.upsert {
			return errKeyExists(w.name)
		}
		if err := t.write(w); err != nil {
			return err
		}
		done, _, err = su.object(w.bucket, w.name, nil)
		return err
	})
	return
}

func (q *request) liteUsed(ctx context.Context, bucket, name, version string) (used bool, err error) {
	err = q.liteWrite(ctx, q.s.super, func(t *litetx) error { // not Read: it must see the last write
		o, err := maybe(sole(t.object(bucket, name, &version)))
		used = o != nil
		return err
	})
	return
}

func sole[T, U any](v T, _ U, err error) (T, error) { return v, err }

func (q *request) liteDelete(bucket, key string, version *string) (gone *object, err error) {
	err = q.liteWrite(q.r.Context(), q.id, func(t *litetx) (err error) {
		if _, _, err = t.asAdmin().object(bucket, key, version); err != nil {
			return err
		}
		var id int64
		if gone, id, err = t.object(bucket, key, version, "DELETE"); isCode(err, "NoSuchKey") {
			return errAccessDenied("Access denied")
		} else if err != nil {
			return err
		}
		return t.Delete(t.c, t.table(liteObjects), []int64{id})
	})
	return
}

func (q *request) liteDeleteNames(bucket string, names []string) (gone []*object, err error) {
	err = q.liteWrite(q.r.Context(), q.id, func(t *litetx) error {
		var ids []int64
		if gone, ids, err = t.named(bucket, names, "SELECT", "DELETE"); err != nil {
			return err
		}
		return t.Delete(t.c, t.table(liteObjects), ids)
	})
	return
}

type renaming struct {
	from, src, to, dst, version string
	pinned                      *string
}

// rename moves the row as the caller, who needs the right to update it. want
// is the version the caller has seen before.
func (t *litetx) rename(q *request, m renaming, want *object, meta map[string]any) (*object, error) {
	row, _, err := t.object(m.from, m.src, m.pinned)
	if err != nil {
		return nil, err
	}
	if want != nil && (*row.ID != *want.ID || row.version() != want.version()) {
		return nil, errLocked()
	}
	if m.from != m.to || m.src != m.dst {
		o, err := maybe(sole(t.asAdmin().object(m.to, m.dst, nil)))
		if err != nil {
			return nil, err
		}
		if o != nil {
			return nil, errKeyExists(m.dst)
		}
	}
	_, id, err := t.object(m.from, m.src, m.pinned, "UPDATE")
	if err != nil {
		return nil, err
	}
	now, err := t.now()
	if err != nil {
		return nil, err
	}
	vals := map[string]any{"name": m.dst, "bucket_id": m.to, "version": m.version, "updated_at": now}
	liteOwner(vals, q.id.owner)
	if meta != nil {
		vals["metadata"] = jsonArg(meta)
	}
	r := t.row(liteObjects, vals)
	_, err = t.Update(t.c, t.table(liteObjects), &r, []int64{id}, true)
	return row, mapWrite(err, m.dst)
}

func (q *request) liteMayMove(m renaming) (row *object, err error) {
	err = q.liteWrite(q.r.Context(), q.id, func(t *litetx) (err error) {
		if row, err = t.rename(q, m, nil, nil); err != nil {
			return err
		}
		return litedb.ErrRollback
	})
	return
}

func (q *request) liteMove(ctx context.Context, m renaming, row *object, f fileMeta) error {
	return q.liteWrite(ctx, q.id, func(t *litetx) error {
		if _, _, err := t.asAdmin().bucket(m.to); err != nil {
			return err
		}
		meta := row.meta()
		f.orStored(meta)
		for k, v := range f.stored() {
			meta[k] = v
		}
		_, err := t.rename(q, m, row, meta)
		return err
	})
}

// Listing

// liteEntry is a file, or a folder when it has no key.
type liteEntry struct {
	id       int64
	name     string
	at       string // the sort column
	folderAt string // when the oldest file in a folder was created
}

type liteListing struct {
	bucket, prefix string
	fold           bool   // names are compared without case
	flat           bool   // no folders
	column         string // name or a time, from a schema enum
	desc           bool
}

var errStop = errors.New("stop")

// each calls f for the files and folders below the prefix, by name.
func (t *litetx) each(l liteListing, f func(liteEntry) bool) error {
	b, err := t.from(liteObjects, `"\id", name, `+litedb.Quote(l.column)+", created_at", "SELECT")
	if err != nil {
		return err
	}
	key, prefix := "name", l.prefix
	norm := func(s string) string { return s }
	if l.fold {
		key, norm = "lower(name)", lowerASCII
		prefix = norm(prefix)
	}
	b.W(" WHERE bucket_id = ").Arg(l.bucket)
	if prefix != "" {
		b.W(" AND ", key, " >= ").Arg(prefix).W(" AND ", key, " < ").Arg(prefix + "\U0010FFFF")
	}
	b.W(" ORDER BY ", key)
	if l.desc {
		b.W(" DESC")
	}
	var folder *liteEntry
	seen := ""
	err = t.Rows(b, func(scan func(...any) error) error {
		var e liteEntry
		var created string
		if err := scan(&e.id, &e.name, &e.at, &created); err != nil {
			return err
		}
		if i := strings.IndexByte(e.name[len(l.prefix):], '/'); i >= 0 && !l.flat {
			e.name = e.name[:len(l.prefix)+i+1]
			if folder != nil && norm(e.name) == seen {
				folder.folderAt = min(folder.folderAt, created)
				return nil
			}
			if folder != nil && !f(*folder) {
				folder = nil
				return errStop
			}
			folder, seen = &liteEntry{name: e.name, folderAt: created}, norm(e.name)
			return nil
		}
		if folder != nil {
			ok := f(*folder)
			if folder = nil; !ok {
				return errStop
			}
		}
		if !f(e) {
			return errStop
		}
		return nil
	})
	if errors.Is(err, errStop) {
		return nil
	}
	if err == nil && folder != nil {
		f(*folder)
	}
	return err
}

func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// rows loads the objects of the entries by key.
func (t *litetx) rows(list []liteEntry) (map[int64]*object, error) {
	ids := []int64{}
	for _, e := range list {
		if e.id != 0 {
			ids = append(ids, e.id)
		}
	}
	b, err := t.from(liteObjects, liteObjectCols, "SELECT")
	if err != nil {
		return nil, err
	}
	objs, keys, err := t.objects(b.W(` WHERE "\id" IN (SELECT value FROM json_each(`).Arg(string(encodeJSON(ids))).W("))"))
	out := make(map[int64]*object, len(objs))
	for i, o := range objs {
		out[keys[i]] = o
	}
	return out, err
}

// liteSearch does what storage.search does: names relative to the prefix,
// and folders first unless the order is by name.
func (q *request) liteSearch(prefix, search, column, order string, limit, offset int64) ([]listRow, error) {
	out := []listRow{}
	err := q.liteRead(q.id, func(t *litetx) error {
		desc := order == "desc"
		limit = min(limit, 1500)
		l := liteListing{bucket: q.bucket, prefix: prefix + search, fold: true, column: column, desc: desc}
		var page, files []liteEntry
		err := t.each(l, func(e liteEntry) bool {
			if column != "name" && e.id != 0 {
				files = append(files, e)
				return true
			}
			page = append(page, e)
			return column != "name" || int64(len(page)) < offset+limit
		})
		if err != nil {
			return err
		}
		slices.SortStableFunc(files, func(a, b liteEntry) int {
			n := cmp.Or(compareTime(a.at, b.at), strings.Compare(a.name, b.name))
			if desc {
				return -n
			}
			return n
		})
		page = append(page, files...)
		page = page[min(offset, int64(len(page))):]
		page = page[:min(limit, int64(len(page)))]
		objs, err := t.rows(page)
		if err != nil {
			return err
		}
		for _, e := range page {
			r := listRow{Name: strings.TrimSuffix(e.name[len(prefix):], "/")}
			if o := objs[e.id]; o != nil {
				r = listRow{e.name[len(prefix):], o.ID, o.Updated, o.Created, o.Accessed, o.Metadata, o.Version, nil, o.IsDeleteMarker, o.IsVersioned}
			}
			out = append(out, r)
		}
		return nil
	})
	return out, err
}

// compareTime orders stored times, whose fractions have different lengths.
func compareTime(a, b string) int { return parseLite(a).Compare(parseLite(b)) }

func parseLite(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func (q *request) liteListExact(prefix, search string, limit, offset int64) (out []flatRow, err error) {
	out = []flatRow{}
	err = q.liteRead(q.id, func(t *litetx) error {
		o, err := maybe(sole(t.object(q.bucket, prefix, nil)))
		if o != nil && limit > 0 && offset == 0 && strings.Contains(strings.ToLower(o.Name), strings.ToLower(search)) {
			out = append(out, flatRow{o.ID, o.Name, o.Metadata, o.Updated, o.Created, o.Accessed, o.Version, nil, o.IsDeleteMarker, o.IsVersioned})
		}
		return err
	})
	return
}

// liteList returns one entry more than the limit if there are more.
func (q *request) liteList(o listOptions, after string) (got []listEntry, err error) {
	column, desc := orDefault(o.column, "name"), o.order == "desc"
	from := parseLite(orDefault(after, "1970-01-01T00:00:00Z")).Truncate(time.Millisecond)
	when := func(e liteEntry) time.Time {
		if column == "name" {
			return from
		}
		return parseLite(orDefault(e.folderAt, e.at)).Truncate(time.Millisecond)
	}
	order := func(at, bt time.Time, a, b string) int {
		n := cmp.Or(at.Compare(bt), strings.Compare(a, b))
		if desc {
			return -n
		}
		return n
	}
	err = q.liteRead(q.id, func(t *litetx) error {
		var page []liteEntry
		if o.exact {
			_, id, err := t.object(o.bucket, o.prefix, nil)
			if isCode(err, "NoSuchKey") {
				return nil
			} else if err != nil {
				return err
			}
			page = []liteEntry{{id: id, name: o.prefix}}
		} else {
			err := t.each(liteListing{bucket: o.bucket, prefix: o.prefix, flat: o.delimiter == "", column: column, desc: desc}, func(e liteEntry) bool {
				if o.startAfter == "" || order(when(e), from, e.name, o.startAfter) > 0 {
					page = append(page, e)
				}
				return column != "name" || int64(len(page)) <= o.limit
			})
			if err != nil {
				return err
			}
		}
		slices.SortStableFunc(page, func(a, b liteEntry) int { return order(when(a), when(b), a.name, b.name) })
		page = page[:min(o.limit+1, int64(len(page)))]
		objs, err := t.rows(page)
		if err != nil {
			return err
		}
		for _, e := range page {
			x := listEntry{name: e.name}
			if f := objs[e.id]; f != nil {
				x = listEntry{nil, f.Name, f.ID, f.Metadata, f.Updated, f.Created, f.Accessed, f.Version, f.IsDeleteMarker, f.IsVersioned}
				if o.delimiter != "" {
					x.key = new(f.Name[strings.LastIndexByte(o.prefix, '/')+1:])
				}
			} else if column != "name" {
				at := &jsTime{parseLite(e.folderAt)}
				x.updated, x.created = at, at
			}
			got = append(got, x)
		}
		return nil
	})
	return
}
