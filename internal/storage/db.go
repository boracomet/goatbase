package storage

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// identity is who a statement runs as: the role and the claims that RLS
// policies read.
type identity struct {
	role, jwt, sub, claims string
	owner                  *string
}

func (a identity) same(b identity) bool { return a.role == b.role && a.jwt == b.jwt }

const scopeSQL = `SELECT set_config('role',$1,true), set_config('request.jwt.claim.role',$1,true),
 set_config('request.jwt',$2,true), set_config('request.jwt.claim.sub',$3,true),
 set_config('request.jwt.claims',$4,true), set_config('request.headers',$5,true),
 set_config('request.method',$6,true), set_config('request.path',$7,true),
 set_config('storage.operation',$8,true), set_config('storage.allow_delete_query','true',true),
 set_config('statement_timeout','30000ms',true)`

// dbtx is a transaction scoped to one identity at a time.
type dbtx struct {
	pgx.Tx
	ctx   context.Context
	q     *request
	cur   identity
	probe bool
}

func (t *dbtx) scope(id identity) error {
	// "none" would reset to the connection's own, more powerful role.
	if id.role == "none" {
		e := errAccessDenied("Invalid role")
		e.REST = 403
		return e
	}
	_, err := t.Exec(t.ctx, scopeSQL, id.role, id.jwt, id.sub, id.claims, t.q.headersJSON(), t.q.r.Method, t.q.url, t.q.op)
	if err == nil {
		t.cur = id
	}
	return err
}

// tx runs fn in its own transaction as id.
func (q *request) tx(id identity, fn func(*dbtx) error) error {
	return q.txCtx(q.r.Context(), id, fn)
}

func (q *request) txCtx(ctx context.Context, id identity, fn func(*dbtx) error) error {
	tx, err := q.s.pool.Begin(ctx)
	if err != nil {
		return mapPG(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	t := &dbtx{Tx: tx, ctx: ctx, q: q}
	if err := t.scope(id); err != nil {
		return mapPG(err)
	}
	if err := fn(t); err != nil {
		return mapPG(err)
	}
	return mapPG(tx.Commit(ctx))
}

// as runs fn as id inside a savepoint and returns to the previous identity.
func (t *dbtx) as(id identity, fn func(*dbtx) error) error {
	if t.cur.same(id) {
		return fn(t)
	}
	return t.nested(id, false, fn)
}

var errProbe = errors.New("probe")

// test runs fn as id and always undoes it: only its verdict matters.
func (t *dbtx) test(id identity, fn func(*dbtx) error) error {
	return t.nested(id, true, fn)
}

func (t *dbtx) nested(id identity, undo bool, fn func(*dbtx) error) error {
	sp, err := t.Begin(t.ctx)
	if err != nil {
		return mapPG(err)
	}
	in := &dbtx{Tx: sp, ctx: t.ctx, q: t.q, cur: t.cur, probe: undo || t.probe}
	if !in.cur.same(id) {
		err = in.scope(id)
	}
	if err == nil {
		err = fn(in)
	}
	if err == nil && !undo && !t.cur.same(id) {
		err = in.scope(t.cur)
	}
	if err != nil || undo {
		if e := sp.Rollback(t.ctx); e != nil && err == nil {
			err = e
		}
		return mapPG(err)
	}
	return mapPG(sp.Commit(t.ctx))
}

// Bucket and object rows, in the column order the original selects.

type bucket struct {
	ID        string
	Name      string
	Owner     *string
	Public    bool
	Type      string
	Versions  string
	SizeLimit *int64
	Mimes     []string
	Created   *jsTime
	Updated   *jsTime
}

const bucketCols = `id, name, owner::text, coalesce(public,false), type::text, versioning_status::text, file_size_limit, allowed_mime_types, created_at, updated_at`

func (b *bucket) dest() []any {
	return []any{&b.ID, &b.Name, &b.Owner, &b.Public, &b.Type, &b.Versions, &b.SizeLimit, &b.Mimes, &b.Created, &b.Updated}
}

func (t *dbtx) bucket(id, lock string) (*bucket, error) {
	b := &bucket{}
	err := t.QueryRow(t.ctx, "SELECT "+bucketCols+" FROM storage.buckets WHERE id=$1 "+lock, id).Scan(b.dest()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNoSuchBucket(id)
	}
	return b, mapPG(err)
}

type object struct {
	Name           string
	BucketID       string
	Owner          *string
	OwnerID        *string
	Version        *string
	ID             *string
	Updated        *jsTime
	Created        *jsTime
	Accessed       *jsTime
	Metadata       json.RawMessage
	UserMetadata   json.RawMessage
	ArchivedAt     *jsTime
	IsDeleteMarker *bool
	IsVersioned    *bool
}

const objectCols = `name, bucket_id, owner::text, owner_id, version, id::text, updated_at, created_at, last_accessed_at, metadata, user_metadata, archived_at, is_delete_marker, is_versioned`

func (o *object) dest() []any {
	return []any{&o.Name, &o.BucketID, &o.Owner, &o.OwnerID, &o.Version, &o.ID, &o.Updated, &o.Created, &o.Accessed,
		&o.Metadata, &o.UserMetadata, &o.ArchivedAt, &o.IsDeleteMarker, &o.IsVersioned}
}

func (o *object) version() string {
	if o.Version == nil {
		return ""
	}
	return *o.Version
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// meta decodes the stored file metadata.
func (o *object) meta() map[string]any {
	m := map[string]any{}
	_ = json.Unmarshal(o.Metadata, &m)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

func scanObjects(rows pgx.Rows, err error) ([]*object, error) {
	if err != nil {
		return nil, mapPG(err)
	}
	defer rows.Close()
	out := []*object{}
	for rows.Next() {
		o := &object{}
		if err := rows.Scan(o.dest()...); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, mapPG(rows.Err())
}

const currentRow = ` bucket_id=$1 AND name COLLATE "C"=$2 `

// object reads the current row of a key, or one version of it.
func (t *dbtx) object(bucketID, name string, version *string, lock string) (*object, error) {
	sql, args := "SELECT "+objectCols+" FROM storage.objects WHERE"+currentRow, []any{bucketID, name}
	if version != nil {
		sql += "AND version=$3 "
		args = append(args, *version)
	} else {
		sql += "AND archived_at IS NULL "
	}
	o := &object{}
	err := t.QueryRow(t.ctx, sql+"AND NOT is_delete_marker "+lock, args...).Scan(o.dest()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNoSuchKey(name)
	}
	return o, mapPG(err)
}

// maybe turns "not found" into nil.
func maybe[T any](v *T, err error) (*T, error) {
	if isCode(err, "NoSuchKey") || isCode(err, "NoSuchBucket") {
		return nil, nil
	}
	return v, err
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-5][0-9a-fA-F]{3}-[089abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)

func ownerUUID(owner *string) *string {
	if owner != nil && uuidRe.MatchString(*owner) {
		return owner
	}
	return nil
}

type write struct {
	bucket, name, version string
	owner                 *string
	meta                  map[string]any
	userMeta              json.RawMessage
	upsert                bool
}

func jsonArg(v any) any {
	switch x := v.(type) {
	case json.RawMessage:
		if len(x) == 0 || string(x) == "null" {
			return nil
		}
		return string(x)
	case map[string]any:
		if x == nil {
			return nil
		}
	}
	return string(encodeJSON(v))
}

// writeObject inserts the row of a new version, or replaces the current one.
// Like the original it leaves out columns without a value, so that an upsert
// by a caller without a subject keeps the owner. A plain insert returns
// nothing: RETURNING would demand SELECT permission from the caller.
func (t *dbtx) writeObject(w write) (*object, error) {
	cols := []string{"name", "bucket_id", "version"}
	args := []any{w.name, w.bucket, w.version}
	add := func(col string, v any) { cols, args = append(cols, col), append(args, v) }
	if u := ownerUUID(w.owner); u != nil {
		add("owner", *u)
	}
	if w.owner != nil {
		add("owner_id", *w.owner)
	}
	if w.meta != nil {
		add("metadata", jsonArg(w.meta))
	}
	if v := jsonArg(w.userMeta); v != nil {
		add("user_metadata", v)
	}
	var set, holes []string
	for i, c := range cols {
		hole := "$" + strconv.Itoa(i+1)
		switch c {
		case "owner":
			hole += "::text::uuid"
		case "metadata", "user_metadata":
			hole += "::text::jsonb"
		}
		holes = append(holes, hole)
		if i > 1 {
			set = append(set, c+"=EXCLUDED."+c)
		}
	}
	if !w.upsert {
		tag, err := t.Exec(t.ctx, "INSERT INTO storage.objects ("+strings.Join(cols, ",")+") VALUES ("+strings.Join(holes, ",")+")", args...)
		if err != nil {
			return nil, mapWrite(err, w.name)
		}
		if tag.RowsAffected() != 1 {
			return nil, errRejected()
		}
		return nil, nil
	}
	ret := objectCols
	if t.probe {
		// Versioned, so it can only conflict with the current row.
		cols, holes, ret = append(cols, "is_versioned"), append(holes, "true"), "version"
	} else {
		cols, holes = append(cols, "is_versioned", "is_delete_marker"), append(holes, "false", "false")
		set = append(set, "is_versioned=false", "is_delete_marker=false")
	}
	o := &object{}
	dest := o.dest()
	if t.probe {
		dest = []any{&o.Version}
	}
	err := t.QueryRow(t.ctx, "INSERT INTO storage.objects ("+strings.Join(cols, ",")+") VALUES ("+strings.Join(holes, ",")+
		`) ON CONFLICT (bucket_id, name COLLATE "C") WHERE archived_at IS NULL DO UPDATE SET `+strings.Join(set, ",")+
		" RETURNING "+ret, args...).Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && o.version() != w.version) {
		return nil, errRejected()
	}
	if err != nil {
		return nil, mapWrite(err, w.name)
	}
	return o, nil
}

func errRejected() *Error { return errAccessDenied("Object write was rejected by a database trigger") }

func mapWrite(err error, name string) error {
	err = mapPG(err)
	if isCode(err, "ResourceAlreadyExists") {
		return errKeyExists(name)
	}
	return err
}

// lockHash is the djb2 variant the original locks object keys with, computed
// the way JavaScript does so both servers take the same lock.
func lockHash(s string) int64 {
	h := 5381.0
	for _, u := range utf16Units(s) {
		h = float64(int32(uint32(int64(h*33))) ^ int32(u))
	}
	return int64(uint32(int32(h)))
}

func (t *dbtx) lockKeys(keys ...string) error {
	hashes := make([]int64, 0, len(keys))
	for _, k := range keys {
		hashes = append(hashes, lockHash(k))
	}
	slices.Sort(hashes)
	hashes = slices.Compact(hashes)
	if _, err := t.Exec(t.ctx, "SELECT set_config('lock_timeout','5000ms',true)"); err != nil {
		return err
	}
	for _, h := range hashes {
		if _, err := t.Exec(t.ctx, "SELECT pg_advisory_xact_lock($1)", h); err != nil {
			if isCode(mapPG(err), "ResourceLocked") {
				return newErr(503, "LockTimeout", "acquiring_lock_timeout", "acquiring lock timeout")
			}
			return mapPG(err)
		}
	}
	_, err := t.Exec(t.ctx, "SELECT set_config('lock_timeout','0',true)")
	return err
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
