package rest

import (
	"reflect"
	"strings"
	"testing"
)

func mustParse(t *testing.T, raw string) queryParams {
	t.Helper()
	q, err := parseQuery(raw, false)
	if err != nil {
		t.Fatalf("%s: %s, %v", raw, err.Message, err.Details)
	}
	return q
}

func TestParseSelect(t *testing.T) {
	q := mustParse(t, `select=id,n:name::text,data->a->>0,total.sum()::int,kids!fk!inner(*,...x(y)),"a,b"`)
	if len(q.sel) != 6 {
		t.Fatalf("%d items", len(q.sel))
	}
	if s := q.sel[1]; *s.alias != "n" || s.field.name != "name" || *s.cast != "text" {
		t.Errorf("alias and cast: %+v", s)
	}
	if want := []jsonOp{{val: "a"}, {text: true, idx: true, val: "+0"}}; !reflect.DeepEqual(q.sel[2].field.path, want) {
		t.Errorf("json path: %+v", q.sel[2].field.path)
	}
	if s := q.sel[3]; s.agg == "" || *s.aggC != "int" {
		t.Errorf("aggregate: %+v", s)
	}
	if s := q.sel[4]; s.field.name != "kids" || *s.hint != "fk" || s.join != "inner" || len(s.kids) != 2 || s.kids[1].kids[0].field.name != "y" {
		t.Errorf("embedding: %+v", s)
	}
	if q.sel[5].field.name != "a,b" {
		t.Errorf("quoted: %+v", q.sel[5])
	}
}

func TestParseFilters(t *testing.T) {
	q := mustParse(t, `a=eq.1&b=not.in.(1,"x,\"y",)&k.c=like(any).{*a*}&d=fts(english).cat&e=is.null&f->>g=gte.2`)
	if len(q.filters) != 6 {
		t.Fatalf("%d filters", len(q.filters))
	}
	op := func(i int) opExpr { return q.filters[i].val.op }
	if op(0).val != "1" || op(0).not {
		t.Errorf("eq: %+v", op(0))
	}
	if !op(1).not || !reflect.DeepEqual(op(1).list, []string{"1", `x,"y`, ""}) {
		t.Errorf("in: %+v", op(1))
	}
	if op(2).quant != "ANY" || !reflect.DeepEqual(q.filters[2].path, []string{"k"}) {
		t.Errorf("any: %+v", q.filters[2])
	}
	if *op(3).lang != "english" || op(3).val != "cat" {
		t.Errorf("fts: %+v", op(3))
	}
	if op(4).kind != opIs {
		t.Errorf("is: %+v", op(4))
	}
	if f := q.filters[5].val.field; f.name != "f" || len(f.path) != 1 || !f.path[0].text {
		t.Errorf("json: %+v", f)
	}
}

func TestParseLogic(t *testing.T) {
	q := mustParse(t, `kids.not.or=(a.eq.1,and(b.gt.2,c.not.is.null),not.and(d.in.(1,2),e.eq."x,y)"))`)
	l := q.logic[0]
	if !reflect.DeepEqual(l.path, []string{"kids"}) || !l.val.not || !strings.Contains(l.val.op, "OR") || len(l.val.kids) != 3 {
		t.Fatalf("%+v", l)
	}
	if k := l.val.kids[2]; !k.not || k.kids[0].filter.op.list[1] != "2" || k.kids[1].filter.op.val != "x,y)" {
		t.Errorf("%+v", k)
	}
}

func TestParseOrderAndRest(t *testing.T) {
	q := mustParse(t, `order=a.desc.nullslast,rel(b).asc,c->d&kids.order=x&limit=5&offset=2&kids.limit=1&columns=b,"a"&on_conflict=x,y`)
	if len(q.order) != 2 || len(q.order[0].val) != 3 || q.order[0].val[1].rel != "rel" {
		t.Errorf("order: %+v", q.order)
	}
	if !reflect.DeepEqual(q.columns, []string{"a", "b"}) || !reflect.DeepEqual(q.onConflict, []string{"x", "y"}) {
		t.Errorf("columns %v, on_conflict %v", q.columns, q.onConflict)
	}
	if len(q.ranges) != 2 {
		t.Errorf("ranges: %+v", q.ranges)
	}
}

// The texts are part of the API.
func TestParseErrors(t *testing.T) {
	for raw, want := range map[string][2]string{
		"select=id}":   {`"failed to parse select parameter (id})" (line 1, column 3)`, `unexpected '}' expecting letter, digit, "-", "->>", "->", "::", ".", ")", "," or end of input`},
		"id=1":         {`"failed to parse filter (1)" (line 1, column 1)`, `unexpected "1" expecting "not" or operator (eq, gt, ...)`},
		"id=in.(1,":    {`"failed to parse filter (in.(1,)" (line 1, column 7)`, `unexpected end of input expecting "," or ")"`},
		"order=id}":    {`"failed to parse order (id})" (line 1, column 3)`, `unexpected '}' expecting letter, digit, "-", "->>", "->", delimiter (.), "," or end of input`},
		"name.=eq.zzz": {`"failed to parse tree path (name.)" (line 1, column 6)`, `unexpected end of input expecting field name (* or [a..z0..9_$])`},
	} {
		_, err := parseQuery(raw, false)
		if err == nil {
			t.Errorf("%s: no error", raw)
		} else if err.status != 400 || err.Code != "PGRST100" || err.Message != want[0] || err.Details != want[1] {
			t.Errorf("%s:\n got %s | %v\nwant %s | %s", raw, err.Message, err.Details, want[0], want[1])
		}
	}
}

func TestRPCArguments(t *testing.T) {
	q, err := parseQuery("a=1&b=eq.2&a=3", true)
	if err != nil || !reflect.DeepEqual(q.params, []param{{"a", "1"}, {"a", "3"}}) || len(q.filters) != 1 {
		t.Errorf("%+v %v", q, err)
	}
}

func TestQuoting(t *testing.T) {
	if got := ident(`a"; drop`); got != `"a""; drop"` {
		t.Error(got)
	}
	if got := ident("a\x00b"); strings.ContainsRune(got, 0) {
		t.Errorf("%q", got)
	}
	if got := literal(`a'\b`); !strings.HasPrefix(strings.TrimSpace(got), "E'") || !strings.Contains(got, `''`) || !strings.Contains(got, `\\`) {
		t.Error(got)
	}
}

func FuzzParseQuery(f *testing.F) {
	f.Add(`select=a,b(c)&a=in.("x",y)&or=(a.eq.1,b.is.null)&order=a.desc&limit=1`)
	f.Fuzz(func(t *testing.T, raw string) {
		parseQuery(raw, false) // must not panic or hang
		parseQuery(raw, true)
	})
}

func FuzzCSV(f *testing.F) {
	f.Add([]byte("a,b\n\"x\"\"\",2\n"))
	f.Fuzz(func(t *testing.T, b []byte) { csvPayload(b) })
}

func TestOneContentLength(t *testing.T) {
	p := &response{body: []byte("a")}
	p.length()
	p.body = []byte("abc")
	p.length()
	if len(p.headers) != 1 || p.headers[0][1] != "3" {
		t.Fatal(p.headers)
	}
}
