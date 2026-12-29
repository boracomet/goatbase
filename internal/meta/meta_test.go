package meta

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"gobibase/internal/config"
)

func check(t *testing.T, name, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s\n got: %s\nwant: %s", name, got, want)
	}
}

func TestQuoting(t *testing.T) {
	for in, want := range map[string]string{"a_1": "a_1", "User Name": `"User Name"`, `a"b`: `"a""b"`, "select": `"select"`, "Üx": `"Üx"`} {
		check(t, in, ident(in), want)
	}
	for _, c := range []struct {
		in   any
		want string
	}{{"it's", `'it''s'`}, {`a\b`, `E'a\\b'`}, {nil, "NULL"}, {true, "'t'"}} {
		check(t, "literal", literal(c.in), c.want)
	}
}

func TestJSON(t *testing.T) {
	for in, want := range map[string]string{
		` {"b":1,"2":0,"1":[true,null],"b":3} `: `{"1":[true,null],"2":0,"b":3}`,
		`[1.0, 1e21, 1e-7, 0.1, 123456789012]`:  `[1,1e+21,1e-7,0.1,123456789012]`,
		`"\u00e9</a>&\u0001"`:                   `"é</a>&\u0001"`,
	} {
		v, err := parse([]byte(in))
		if err != nil {
			t.Fatal(in, err)
		}
		check(t, in, string(stringify(v)), want)
	}
	for in, want := range map[string]string{
		"":          "Unexpected end of JSON input",
		"{":         "Expected property name or '}' in JSON at position 1 (line 1 column 2)",
		"[1,\n2 3]": "Expected ',' or ']' after array element in JSON at position 6 (line 2 column 3)",
		"1 x":       "Unexpected non-whitespace character after JSON at position 2 (line 1 column 3)",
		`{"a":x}`:   `Unexpected token 'x', "{"a":x}" is not valid JSON`,
		"[" + strings.Repeat(" ", 19) + "x" + strings.Repeat("2", 20) + "]": `Unexpected token 'x', ..."          x222222222"... is not valid JSON`,
	} {
		_, err := parse([]byte(in))
		if err == nil {
			t.Fatal(in, "should fail")
		}
		check(t, in, err.Error(), want)
	}
}

func TestDecode(t *testing.T) {
	for _, c := range []struct {
		oid      uint32
		in, want string
	}{
		{pgtype.Int8OID, "9007199254740993", `"9007199254740993"`},
		{pgtype.Int8OID, "12", `12`},
		{pgtype.Float8OID, "NaN", `null`},
		{pgtype.NumericOID, "1.50", `"1.50"`},
		{pgtype.Int4ArrayOID, "{{1,NULL},{3,4}}", `[[1,null],[3,4]]`},
		{pgtype.TextArrayOID, `{a,"b,\"c",NULL,"NULL"}`, `["a","b,\"c",null,"NULL"]`},
		{pgtype.ByteaOID, `\x01ff`, `{"type":"Buffer","data":[1,255]}`},
	} {
		check(t, c.in, string(stringify(decode(c.oid, c.in))), c.want)
	}
}

func TestDescribe(t *testing.T) {
	err := &pgconn.PgError{Severity: "ERROR", Code: "42703", Message: "no", Position: 13}
	check(t, "error", describe(err, "select 1,\n  é", 0).str("error"), "ERROR:  42703: no\nLINE 2:   é\n          ^\n")
}

// TestAnswers covers what is decided without a database.
func TestAnswers(t *testing.T) {
	h := New(nil, &config.Config{})
	for _, c := range []struct {
		method, path, body string
		status             int
		want               string
	}{
		{"GET", "/health", "", 200, `{"date":`},
		{"GET", "/nothing", "", 404, `{"error":"Not found"}`},
		{"GET", "/tables?limit=x", "", 400, `querystring/limit must be integer`},
		{"POST", "/query", "{", 500, `Expected property name`},
		{"POST", "/query", "{}", 500, `{"error":"query not found"}`},
		{"POST", "/query/format", `{"query":"select 1"}`, 501, `no SQL parser`},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s %s: %d %s", c.method, c.path, w.Code, w.Body)
		}
	}
}

func TestLayout(t *testing.T) {
	long := []string{strings.Repeat("a", 40), strings.Repeat("b", 40)}
	o := openObject(member("a-b", rawType("string")), member("list", suffixArray(literalUnion([]string{"x", `y"`}))),
		member("long", literalUnion(long)), member("f", &tsType{kind: "object", members: []tsMember{member("Args", rawType("never"))}}))
	check(t, "layout", printDoc(o.doc(), 80), `{
  "a-b": string
  list: "x" | 'y"'[]
  long:
    | "`+long[0]+`"
    | "`+long[1]+`"
  f: { Args: never }
}`)
	check(t, "array", printDoc(arrayType(literalUnion([]string{"x", "y"})).doc(), 80), `("x" | "y")[]`)
}

func TestGenerators(t *testing.T) {
	m := &metadata{
		schemas: []string{"public"},
		tables:  []relation{{id: 1, schema: "public", name: "user_items"}},
		columns: []column{
			{table: 1, schema: "public", tableName: "user_items", name: "id", format: "int8", identity: true, always: true},
			{table: 1, schema: "public", tableName: "user_items", name: "tags", format: "_text", nullable: true},
		},
		compare: strings.Compare,
	}
	q := &request{params: &object{}}
	for name, c := range map[string]struct {
		generate func(*request, *metadata) string
		want     string
	}{
		"typescript": {typescript, "        Insert: {\n          id?: never\n          tags?: string[] | null\n        }\n"},
		"go":         {golang, "type PublicUserItemsSelect struct {\n  Id   int64      `json:\"id\"`\n  Tags []*string  `json:\"tags\"`\n}"},
		"python":     {python, "class PublicUserItems(BaseModel):\n    id: int = Field(alias=\"id\")\n    tags: Optional[List[str]] = Field(alias=\"tags\")"},
		"swift":      {swift, "  internal struct UserItemsSelect: Codable, Hashable, Sendable, Identifiable {\n    internal let id: Int64\n    internal let tags: [String]?\n"},
	} {
		if got := c.generate(q, m); !strings.Contains(got, c.want) {
			t.Errorf("%s:\n%s", name, got)
		}
	}
}
