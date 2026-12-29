package rest

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// version is the PostgREST release whose behaviour this package copies.
const version = "14.18"

type obj = map[string]any

// openAPI answers GET / with the OpenAPI 2.0 description of what the role
// may use.
func (s *server) openAPI(st *state, r *request) (*response, error) {
	if !slices.ContainsFunc(r.accept, func(m mediaType) bool {
		return m.name == mtOpenAPI.name || m.name == mtJSON.name || m.name == mtAny.name
	}) {
		return nil, errMedia(r.accept)
	}
	var tables []*table
	var funcs []*routine
	var desc *string
	arg := func(sql string) *statement {
		s := raw(sql)
		s.vals, s.oids, s.bins = [][]byte{[]byte(r.schema)}, []uint32{pgtype.TextOID}, []int16{0}
		return s
	}
	ctx := r.Context()
	err := s.inTx(ctx, st, r, txSetup{}, nil, nil, func(tx *transaction, _ *pgconn.Result) error {
		get := func(s *statement) (*pgconn.Result, error) {
			res, err := tx.query(ctx, nil, s)
			if err != nil {
				return nil, err
			}
			return res[0], nil
		}
		may := map[string]bool{}
		if st.o.openAPIMode != "ignore-privileges" {
			var names []setting
			res, err := get(arg(jsonRows(sqlAccessibleTables)))
			if err == nil {
				err = json.Unmarshal(res.Rows[0][0], &names)
			}
			if err != nil {
				return err
			}
			for _, n := range names {
				may[n.Value] = true
			}
			if res, err = get(arg(jsonRows(sqlAccessibleFunctions))); err == nil {
				err = json.Unmarshal(res.Rows[0][0], &funcs)
			}
			if err != nil {
				return err
			}
		} else {
			for k, fs := range st.c.routines {
				if k.schema == r.schema {
					funcs = append(funcs, fs...)
				}
			}
		}
		for k, t := range st.c.tables {
			if k.schema == r.schema && (may[k.name] || st.o.openAPIMode == "ignore-privileges") {
				tables = append(tables, t)
			}
		}
		res, err := get(arg("SELECT pg_catalog.obj_description(quote_ident($1)::regnamespace, 'pg_namespace')"))
		if err == nil && len(res.Rows) > 0 && res.Rows[0][0] != nil {
			desc = new(string(res.Rows[0][0]))
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(funcs, func(a, b *routine) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return compareRoutines(a, b)
	})
	resp := &response{status: http.StatusOK}
	resp.set("Content-Type", mtOpenAPI.contentType())
	if !r.head {
		resp.body = toJSON(st.spec(tables, funcs, desc))
		resp.length()
	}
	resp.profile(r)
	return resp, nil
}

func swaggerType(t string) string {
	switch t {
	case "boolean":
		return "boolean"
	case "smallint", "integer", "bigint":
		return "integer"
	case "numeric", "real", "double precision":
		return "number"
	case "json", "jsonb":
		return ""
	}
	if strings.HasSuffix(t, "[]") {
		return "array"
	}
	return "string"
}

func swaggerFormat(t string) string {
	switch t {
	case "smallint", "integer":
		return "int32"
	case "bigint":
		return "int64"
	}
	return t
}

// typed describes a value of type t.
func typed(t string) obj {
	o := obj{"format": swaggerFormat(t)}
	if s := swaggerType(t); s != "" {
		o["type"] = s
		if s == "array" {
			items := obj{}
			if e := swaggerType(strings.TrimSuffix(t, "[]")); e != "" {
				items["type"] = e
			}
			o["items"] = items
		}
	}
	return o
}

func describe(o obj, d *string) {
	if d != nil {
		o["description"] = *d
	}
}

// summary splits a comment into its first line and the rest.
func summary(o obj, d *string) {
	if d == nil {
		return
	}
	first, rest, _ := strings.Cut(*d, "\n")
	o["summary"] = first
	if rest = strings.TrimLeft(rest, "\n"); rest != "" {
		o["description"] = rest
	}
}

func refs(names ...string) []any {
	out := make([]any, len(names))
	for i, n := range names {
		out[i] = obj{"$ref": "#/parameters/" + n}
	}
	return out
}

func (st *state) foreignKey(t *table, col string) string {
	var best *relationship
	for _, r := range st.c.rels[relKey{qi{t.Schema, t.Name}, t.Schema}] {
		if r.computed || len(r.cols) != 1 || r.cols[0][0] != col || !(r.card == m2o || r.card == o2o && !r.parent) {
			continue
		}
		if best == nil || best.fIsView && !r.fIsView {
			best = r
		}
	}
	if best == nil {
		return ""
	}
	f, c := best.ftable.name, best.cols[0][1]
	return "This is a Foreign Key to `" + f + "." + c + "`.<fk table='" + f + "' column='" + c + "'/>"
}

func (st *state) property(t *table, c *column) obj {
	o := typed(c.Type)
	notes := []string{"Note:"}
	if slices.Contains(t.PK, c.Name) {
		notes = append(notes, "This is a Primary Key.<pk/>")
	}
	if fk := st.foreignKey(t, c.Name); fk != "" {
		notes = append(notes, fk)
	}
	describe(o, c.Description)
	if len(notes) > 1 {
		d := strings.Join(notes, "\n")
		if c.Description != nil {
			d = *c.Description + "\n\n" + d
		}
		o["description"] = d
	}
	if len(c.Enum) > 0 {
		o["enum"] = c.Enum
	}
	if c.MaxLen != nil {
		o["maxLength"] = *c.MaxLen
	}
	if c.Default != nil {
		d := *c.Default
		if swaggerType(c.Type) == "string" {
			if v, ok := strings.CutSuffix(d, "::"+c.Type); ok {
				d = strings.Trim(v, "'")
			}
			d = `"` + d + `"`
		}
		if json.Valid([]byte(d)) {
			o["default"] = json.RawMessage(d)
		}
	}
	return o
}

func param1(name, in, desc string) obj {
	return obj{"name": name, "in": in, "description": desc, "required": false, "type": "string"}
}

func preferParam(enum ...string) obj {
	o := param1("Prefer", "header", "Preference")
	if len(enum) > 0 {
		o["enum"] = enum
	}
	return o
}

var (
	jsonTypes = []string{"application/json", "application/vnd.pgrst.object+json;nulls=stripped", "application/vnd.pgrst.object+json"}
	returns   = []string{"return=representation", "return=minimal", "return=none"}
)

func (st *state) spec(tables []*table, funcs []*routine, desc *string) obj {
	defs, paths := obj{}, obj{"/": obj{"get": obj{
		"tags": []string{"Introspection"}, "summary": "OpenAPI description (this document)",
		"produces":  []string{"application/openapi+json", "application/json"},
		"responses": obj{"200": obj{"description": "OK"}},
	}}}
	unit := param1("Range-Unit", "header", "Limiting and Pagination")
	unit["default"] = "items"
	params := obj{
		"preferParams": preferParam(),
		"preferReturn": preferParam(returns...),
		"preferCount":  preferParam("count=none"),
		"preferPost":   preferParam(append(slices.Clone(returns), "resolution=ignore-duplicates", "resolution=merge-duplicates")...),
		"select":       param1("select", "query", "Filtering Columns"),
		"on_conflict":  param1("on_conflict", "query", "On Conflict"),
		"order":        param1("order", "query", "Ordering"),
		"range":        param1("Range", "header", "Limiting and Pagination"),
		"rangeUnit":    unit,
		"offset":       param1("offset", "query", "Limiting and Pagination"),
		"limit":        param1("limit", "query", "Limiting and Pagination"),
	}
	for _, t := range tables {
		props, required, filters := obj{}, []string{}, []string{}
		for i := range t.Columns {
			c := &t.Columns[i]
			props[c.Name] = st.property(t, c)
			if !c.Nullable {
				required = append(required, c.Name)
			}
			f := obj{"name": c.Name, "in": "query", "required": false, "type": "string"}
			describe(f, c.Description)
			params["rowFilter."+t.Name+"."+c.Name] = f
			filters = append(filters, "rowFilter."+t.Name+"."+c.Name)
		}
		def := obj{"type": "object"}
		if len(props) > 0 {
			def["properties"] = props
		}
		if len(required) > 0 {
			def["required"] = required
		}
		describe(def, t.Description)
		defs[t.Name] = def
		params["body."+t.Name] = obj{"name": t.Name, "description": t.Name, "required": false, "in": "body",
			"schema": obj{"$ref": "#/definitions/" + t.Name}}

		op := func(parameters []any, status, text string) obj {
			o := obj{"tags": []string{t.Name}, "parameters": parameters, "responses": obj{status: obj{"description": text}}}
			summary(o, t.Description)
			return o
		}
		with := func(more ...string) []any { return refs(append(slices.Clone(filters), more...)...) }
		get := op(with("select", "order", "range", "rangeUnit", "offset", "limit", "preferCount"), "206", "Partial Content")
		get["responses"].(obj)["200"] = obj{"description": "OK",
			"schema": obj{"type": "array", "items": obj{"$ref": "#/definitions/" + t.Name}}}
		item := obj{"get": get}
		if t.Insertable || t.Updatable || t.Deletable {
			item["post"] = op(refs("body."+t.Name, "select", "preferPost"), "201", "Created")
			item["patch"] = op(with("body."+t.Name, "preferReturn"), "204", "No Content")
			item["delete"] = op(with("preferReturn"), "204", "No Content")
		}
		paths["/"+t.Name] = item
	}
	for _, f := range funcs {
		paths["/rpc/"+f.Name] = routinePath(f)
	}

	title, about := "PostgREST API", "This is a dynamic API generated by PostgREST"
	if desc != nil {
		title, about, _ = strings.Cut(*desc, "\n")
		about = strings.TrimLeft(about, "\n")
	}
	scheme, host, base := st.o.address()
	mimes := append(slices.Clone(jsonTypes), "text/csv")
	spec := obj{
		"swagger": "2.0", "basePath": base, "host": host, "schemes": []string{scheme},
		"info":         obj{"version": version, "title": title, "description": about},
		"externalDocs": obj{"description": "PostgREST Documentation", "url": "https://postgrest.org/en/v14/references/api.html"},
		"definitions":  defs, "parameters": params, "paths": paths, "produces": mimes, "consumes": mimes,
	}
	if st.o.openAPISecurity {
		spec["securityDefinitions"] = obj{"JWT": obj{"type": "apiKey", "name": "Authorization", "in": "header",
			"description": `Add the token prepending "Bearer " (without quotes) to it`}}
		spec["security"] = []any{obj{"JWT": []string{}}}
	}
	return spec
}

func routinePath(f *routine) obj {
	op := func(parameters []any) obj {
		o := obj{"tags": []string{"(rpc) " + f.Name}, "produces": jsonTypes, "responses": obj{"200": obj{"description": "OK"}}}
		if len(parameters) > 0 {
			o["parameters"] = parameters
		}
		summary(o, f.Description)
		return o
	}
	props, required, query := obj{}, []string{}, []any{}
	for _, p := range f.Params {
		props[p.Name] = typed(p.Type)
		if p.Required {
			required = append(required, p.Name)
		}
		q := obj{"name": p.Name, "required": p.Required, "in": "query"}
		if p.Variadic {
			elem := strings.TrimSuffix(p.Type, "[]")
			items := obj{"format": swaggerFormat(elem)}
			if t := swaggerType(elem); t != "" {
				items["type"] = t
			}
			q["type"], q["collectionFormat"], q["items"] = "array", "multi", items
		} else {
			q["format"] = swaggerFormat(p.Type)
			if q["type"] = swaggerType(p.Type); q["type"] == "" || q["type"] == "array" {
				q["type"] = "string"
			}
		}
		query = append(query, q)
	}
	schema := obj{"type": "object"}
	if len(props) > 0 {
		schema["properties"] = props
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	describe(schema, f.Description)
	item := obj{"post": op([]any{obj{"name": "args", "in": "body", "required": true, "schema": schema}, refs("preferParams")[0]})}
	if f.Volatility != "v" {
		item["get"] = op(query)
	}
	return item
}

func (o *options) address() (scheme, host, base string) {
	u, err := url.Parse(o.proxyURI)
	if o.proxyURI == "" || err != nil || u.Host == "" {
		return "http", "0.0.0.0:3000", "/"
	}
	scheme, host, base = strings.ToLower(u.Scheme), u.Host, u.Path
	if base == "" {
		base = "/"
	}
	if u.Port() == "" {
		port := 80
		if scheme == "https" {
			port = 443
		}
		host += ":" + strconv.Itoa(port)
	}
	return
}
