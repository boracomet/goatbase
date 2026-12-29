package storage

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

var (
	filterMode = enumOf("exclude", "include", "only")
	listBody   = &schema{typ: "object", required: []string{"prefix"}, props: []prop{{"prefix", str}, {"exactMatch", boolean},
		{"limit", intMin(1)}, {"offset", intMin(0)},
		{"sortBy", &schema{typ: "object", required: []string{"column"}, props: []prop{
			{"column", enumOf("name", "updated_at", "created_at", "last_accessed_at")}, {"order", enumOf("asc", "desc")}}}},
		{"search", str}, {"noncurrentVersions", filterMode}, {"deleteMarkers", filterMode}}}
	listV2Body = &schema{typ: "object", props: []prop{{"prefix", str}, {"exactMatch", boolean},
		{"limit", intMin(1)}, {"cursor", str}, {"with_delimiter", boolean},
		{"sortBy", &schema{typ: "object", required: []string{"column"}, props: []prop{
			{"column", enumOf("name", "updated_at", "created_at")}, {"order", enumOf("asc", "desc")}}}},
		{"noncurrentVersions", filterMode}, {"deleteMarkers", filterMode}}}
)

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

type listRow struct {
	Name           string          `json:"name"`
	ID             *string         `json:"id"`
	Updated        *jsTime         `json:"updated_at"`
	Created        *jsTime         `json:"created_at"`
	Accessed       *jsTime         `json:"last_accessed_at"`
	Metadata       json.RawMessage `json:"metadata"`
	Version        *string         `json:"version"`
	ArchivedAt     *jsTime         `json:"archived_at"`
	IsDeleteMarker *bool           `json:"is_delete_marker"`
	IsVersioned    *bool           `json:"is_versioned"`
}

// flatRow has the column order of queries that go to the table directly.
type flatRow struct {
	ID             *string         `json:"id"`
	Name           string          `json:"name"`
	Metadata       json.RawMessage `json:"metadata"`
	Updated        *jsTime         `json:"updated_at"`
	Created        *jsTime         `json:"created_at"`
	Accessed       *jsTime         `json:"last_accessed_at"`
	Version        *string         `json:"version"`
	ArchivedAt     *jsTime         `json:"archived_at"`
	IsDeleteMarker *bool           `json:"is_delete_marker"`
	IsVersioned    *bool           `json:"is_versioned"`
}

// listExact lists the one object whose name is the prefix.
func (q *request) listExact(prefix, search, column, order string, limit, offset int64) error {
	if q.s.lite != nil {
		out, err := q.liteListExact(prefix, search, limit, offset)
		if err != nil {
			return err
		}
		return q.json(out)
	}
	out := []flatRow{}
	err := q.tx(q.id, func(t *dbtx) error {
		// column and order are schema enums.
		rows, err := t.Query(t.ctx, `SELECT id::text,name,metadata,updated_at,created_at,last_accessed_at,version,archived_at,is_delete_marker,is_versioned
 FROM storage.objects WHERE bucket_id=$1 AND name COLLATE "C"=$2 AND archived_at IS NULL AND NOT is_delete_marker AND name ILIKE $3
 ORDER BY `+column+" "+order+`, archived_at DESC, COALESCE(version,'') LIMIT $4 OFFSET $5`, q.bucket, prefix, "%"+escapeLike(search)+"%", limit, offset)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r flatRow
			if err := rows.Scan(&r.ID, &r.Name, &r.Metadata, &r.Updated, &r.Created, &r.Accessed, &r.Version, &r.ArchivedAt, &r.IsDeleteMarker, &r.IsVersioned); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	return q.json(out)
}

func (q *request) listObjects() error {
	b := q.body
	prefix := b.str("prefix")
	if b.bool("exactMatch") {
		s := b.sub("sortBy")
		return q.listExact(prefix, b.str("search"), orDefault(s.str("column"), "name"), orDefault(s.str("order"), "asc"), clampInt32(b.int("limit", 100)), b.int("offset", 0))
	}
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	sort := b.sub("sortBy")
	search, column := b.str("search"), orDefault(sort.str("column"), "name")
	if q.s.lite != nil {
		out, err := q.liteSearch(prefix, search, column, sort.str("order"), clampInt32(b.int("limit", 100)), clampInt32(b.int("offset", 0)))
		if err != nil {
			return err
		}
		return q.json(out)
	}
	levels := strings.Count(prefix+search, "/") + 1
	p := prefix
	if column != "name" {
		p, search = escapeLike(p), escapeLike(search)
	}
	out := []listRow{}
	err := q.tx(q.id, func(t *dbtx) error {
		rows, err := t.Query(t.ctx, `SELECT name,id::text,updated_at,created_at,last_accessed_at,metadata,version,archived_at,is_delete_marker,is_versioned
 FROM storage.search($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, p, q.bucket, clampInt32(b.int("limit", 100)), levels, clampInt32(b.int("offset", 0)), search,
			column, orDefault(sort.str("order"), "asc"), orDefault(b.str("noncurrentVersions"), "exclude"), orDefault(b.str("deleteMarkers"), "exclude"))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r listRow
			if err := rows.Scan(&r.Name, &r.ID, &r.Updated, &r.Created, &r.Accessed, &r.Metadata, &r.Version, &r.ArchivedAt, &r.IsDeleteMarker, &r.IsVersioned); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	return q.json(out)
}

func clampInt32(n int64) int64 { return min(n, 1<<31-1) }

// cursor is the continuation token: "key:value" lines in base64.
type cursor struct{ after, order, column, columnAfter string }

func (c cursor) encode() string {
	s := "l:" + c.after
	if c.order != "" && c.order != "asc" {
		s += "\no:" + c.order
	}
	if c.column != "" && c.column != "name" {
		s += "\nc:" + c.column
	}
	if c.columnAfter != "" {
		s += "\na:" + c.columnAfter
	}
	return base64.StdEncoding.EncodeToString([]byte(s))
}

func decodeCursor(s string, s3 bool) (*cursor, error) {
	bad := errInvalidParam("continuation token", "")
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		if raw, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "=")); err != nil {
			return nil, bad
		}
	}
	c := &cursor{}
	for _, line := range strings.Split(string(raw), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return nil, bad
		}
		switch {
		case k == "l":
			c.after = v
		case k == "o" && (v == "asc" || (v == "desc" && !s3)):
			c.order = v
		case s3:
			return nil, bad
		case k == "c" && (v == "name" || v == "created_at" || v == "updated_at"):
			c.column = v
		case k == "a":
			if _, err := time.Parse(time.RFC3339Nano, v); err != nil {
				return nil, bad
			}
			c.columnAfter = v
		case k == "n" || k == "d" || k == "e" || k == "v" || k == "r":
		default:
			return nil, bad
		}
	}
	if c.after == "" {
		return nil, bad
	}
	return c, nil
}

type listOptions struct {
	bucket, prefix, delimiter, token, startAfter, column, order string
	limit                                                       int64
	s3                                                          bool
	exact                                                       bool // only the object named by the prefix
}

type listEntry struct {
	key      *string // last segment, only from search_v2
	name     string
	id       *string
	meta     json.RawMessage
	updated  *jsTime
	created  *jsTime
	accessed *jsTime
	version  *string
	marker   *bool
	ver      *bool
}

type listResult struct {
	truncated        bool
	next, nextKey    string
	folders, objects []listEntry
}

func (q *request) list(o listOptions) (*listResult, error) {
	if o.limit <= 0 || o.limit > 1000 {
		o.limit = 1000
	}
	after := ""
	var c *cursor
	if o.token != "" {
		var err error
		if c, err = decodeCursor(o.token, o.s3); err != nil {
			return nil, err
		}
		o.startAfter, after = c.after, c.columnAfter
		o.order, o.column = orDefault(c.order, o.order), orDefault(c.column, o.column)
	}
	order := orDefault(o.order, "asc")
	args := []any{}
	arg := func(v any) string { args = append(args, v); return "$" + strconv.Itoa(len(args)) }
	var sql string
	switch o.delimiter {
	case "":
		cmp := ">"
		if order == "desc" {
			cmp = "<"
		}
		sql = "SELECT null::text,name,id::text,metadata,updated_at,created_at,last_accessed_at,version,is_delete_marker,is_versioned FROM storage.objects WHERE bucket_id=" +
			arg(o.bucket) + " AND archived_at IS NULL AND NOT is_delete_marker"
		if o.exact {
			sql += ` AND name COLLATE "C" = ` + arg(o.prefix)
		} else if o.prefix != "" {
			sql += ` AND name COLLATE "C" LIKE ` + arg(escapeLike(o.prefix)+"%")
		}
		sortBy := ""
		if o.column == "created_at" || o.column == "updated_at" {
			sortBy = "COALESCE(date_trunc('milliseconds'," + o.column + "),'epoch'::timestamptz)"
		}
		switch {
		case c != nil && sortBy != "":
			sql += " AND ROW(" + sortBy + `, name COLLATE "C") ` + cmp + " ROW(date_trunc('milliseconds',COALESCE(NULLIF(" + arg(after) +
				"::text,'')::timestamptz,'epoch'::timestamptz)), " + arg(o.startAfter) + ")"
		case o.startAfter != "":
			sql += ` AND name COLLATE "C" ` + cmp + " " + arg(o.startAfter)
		}
		sql += " ORDER BY "
		if sortBy != "" {
			sql += sortBy + " " + order + ", "
		}
		sql += `name COLLATE "C" ` + order + " LIMIT " + arg(o.limit+1)
	case "/":
		levels := 1
		if o.prefix != "" {
			levels = strings.Count(o.prefix, "/") + 1
		}
		var a any
		if after != "" {
			a = after
		}
		args = []any{o.prefix, o.bucket, o.limit + 1, levels, o.startAfter, order, orDefault(o.column, "name"), a, c != nil}
		sql = `SELECT key,name,id::text,metadata,updated_at,created_at,last_accessed_at,version,is_delete_marker,is_versioned
 FROM storage.search_v2($1,$2,$3,$4,$5,$6,$7,$8,'exclude','exclude',null,'',$9)`
	default:
		token := ""
		if c != nil {
			token = c.after
		}
		args = []any{o.bucket, o.prefix, o.delimiter, o.limit + 1, o.startAfter, token, order}
		sql = `SELECT null::text,name,id::text,metadata,updated_at,created_at,last_accessed_at,version,is_delete_marker,is_versioned
 FROM storage.list_objects_with_delimiter($1,$2,$3,$4,$5,$6,$7,'exclude','exclude',null,'')`
	}
	var got []listEntry
	query := func(t *dbtx) error {
		rows, err := t.Query(t.ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		prev := ""
		for rows.Next() {
			var e listEntry
			if err := rows.Scan(&e.key, &e.name, &e.id, &e.meta, &e.updated, &e.created, &e.accessed, &e.version, &e.marker, &e.ver); err != nil {
				return err
			}
			if o.delimiter != "" {
				if i := strings.Index(e.name[min(len(o.prefix), len(e.name)):], o.delimiter); i >= 0 {
					e.name = e.name[:len(o.prefix)+i+len(o.delimiter)]
					if e.name == prev {
						continue
					}
					prev = e.name
					e.id, e.meta, e.key, e.version = nil, nil, nil, nil
				}
			}
			got = append(got, e)
		}
		return rows.Err()
	}
	var err error
	if q.s.lite != nil {
		o.order = order
		got, err = q.liteList(o, after)
	} else {
		err = q.tx(q.id, query)
	}
	if err != nil {
		return nil, err
	}
	res := &listResult{truncated: int64(len(got)) > o.limit}
	if res.truncated {
		got = got[:o.limit]
		last := got[len(got)-1]
		n := cursor{after: last.name, order: o.order, column: o.column}
		switch {
		case o.column == "created_at" && last.created != nil:
			n.columnAfter = iso(last.created.Time)
		case o.column == "updated_at" && last.updated != nil:
			n.columnAfter = iso(last.updated.Time)
		}
		res.next, res.nextKey = n.encode(), last.name
	}
	for _, e := range got {
		if e.id == nil {
			if o.delimiter != "" && !strings.HasSuffix(e.name, o.delimiter) {
				e.name += o.delimiter
			}
			res.folders = append(res.folders, e)
		} else {
			res.objects = append(res.objects, e)
		}
	}
	return res, nil
}

func (q *request) listObjectsV2() error {
	b := q.body
	o := listOptions{bucket: q.bucket, prefix: b.str("prefix"), limit: b.int("limit", 0), token: b.str("cursor"),
		column: b.sub("sortBy").str("column"), order: b.sub("sortBy").str("order")}
	if o.exact = b.bool("exactMatch"); !o.exact && b.bool("with_delimiter") {
		o.delimiter = "/"
	}
	res, err := q.list(o)
	if err != nil {
		return err
	}
	type folder struct {
		ID       *string `json:"id"`
		Name     string  `json:"name"`
		Bucket   string  `json:"bucket_id"`
		Updated  *jsTime `json:"updated_at"`
		Created  *jsTime `json:"created_at"`
		Accessed *jsTime `json:"last_accessed_at"`
	}
	type file struct {
		Key *string `json:"key"`
		listRow
	}
	out := struct {
		HasNext bool     `json:"hasNext"`
		Next    string   `json:"nextCursor,omitempty"`
		NextKey string   `json:"nextCursorKey,omitempty"`
		Folders []folder `json:"folders"`
		Objects []any    `json:"objects"`
	}{res.truncated, res.next, res.nextKey, []folder{}, []any{}}
	for _, f := range res.folders {
		out.Folders = append(out.Folders, folder{nil, f.name, q.bucket, f.updated, f.created, f.accessed})
	}
	for _, e := range res.objects {
		if o.delimiter == "" {
			out.Objects = append(out.Objects, flatRow{e.id, e.name, e.meta, e.updated, e.created, e.accessed, e.version, nil, e.marker, e.ver})
			continue
		}
		out.Objects = append(out.Objects, file{e.key, listRow{Name: e.name, ID: e.id, Updated: e.updated, Created: e.created,
			Accessed: e.accessed, Metadata: e.meta, Version: e.version, IsDeleteMarker: e.marker, IsVersioned: e.ver}})
	}
	return q.json(out)
}
