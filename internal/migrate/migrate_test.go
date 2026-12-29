package migrate

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// testdata/split.json holds what the Supabase CLI makes of split.sql.
func TestSplit(t *testing.T) {
	sql, _ := os.ReadFile("testdata/split.sql")
	raw, _ := os.ReadFile("testdata/split.json")
	var want []string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if got := Split(string(sql)); !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	for _, s := range []string{"", ";", "'", "$", "$$", "$a$ x", "\\", "/*", "/*/", "--", "e'\\", "(", ")", "begin atomic", "begin atomic end", "\""} {
		Split(s) // must not panic
	}
}

func FuzzSplit(f *testing.F) {
	f.Add("select e'\\';' $a$;$a$ begin atomic end")
	f.Fuzz(func(t *testing.T, s string) { Split(s) })
}

func TestTransactions(t *testing.T) {
	for q, want := range map[string][2]bool{
		"create index concurrently a on b(c)":    {true, false},
		"-- x\nVACUUM(full) a":                   {true, false},
		"reindex table concurrently a":           {true, false},
		"create index a on concurrently_b(c)":    {false, false},
		"begin":                                  {false, true},
		"commit":                                 {false, true},
		"rollback":                               {false, true},
		"rollback to savepoint a":                {false, false},
		"create function begin() returns int as": {false, false},
	} {
		if outsideTx(q) != want[0] || controlsTx(q) != want[1] {
			t.Errorf("%s: %v %v", q, outsideTx(q), controlsTx(q))
		}
	}
}

func TestPending(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"20200101000000_init.sql", "20240103000000_c.sql", "20240101000000_a.sql", "notes.txt", "20240102000000_b x.sql"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o600)
	}
	files, err := Local(dir, io.Discard)
	if err != nil || len(files) != 3 || files[1].Name != "b x" {
		t.Fatal(files, err)
	}
	for _, c := range []struct {
		applied []string
		all     bool
		n       int
		err     string
	}{
		{nil, false, 3, ""},
		{[]string{"20240101000000"}, false, 2, ""},
		{[]string{"20240101000000", "20240103000000"}, false, 0, "-include-all"},
		{[]string{"20240101000000", "20240103000000"}, true, 1, ""},
		{[]string{"20230101000000"}, true, 0, "20230101000000"},
	} {
		todo, err := Pending(files, c.applied, c.all)
		if len(todo) != c.n || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%v: %v %v", c, todo, err)
		}
	}
}

func TestRules(t *testing.T) {
	for in, want := range map[string]string{
		`CREATE TABLE "public"."a" (`:                                  `CREATE TABLE IF NOT EXISTS "public"."a" (`,
		`GRANT ALL ON TABLE "auth"."users" TO "x";`:                    `-- GRANT ALL ON TABLE "auth"."users" TO "x";`,
		`GRANT ALL ON TABLE "public"."auth" TO "x";`:                   `GRANT ALL ON TABLE "public"."auth" TO "x";`,
		`REVOKE ALL ON SCHEMA "storage" FROM "x";`:                     `-- REVOKE ALL ON SCHEMA "storage" FROM "x";`,
		`CREATE PUBLICATION "supabase_realtime" WITH (x);`:             `-- CREATE PUBLICATION "supabase_realtime" WITH (x);`,
		`ALTER PUBLICATION "supabase_realtime" ADD TABLE ONLY "a"."b"`: `ALTER PUBLICATION "supabase_realtime" ADD TABLE ONLY "a"."b"`,
	} {
		if got := rewrite(in, schemaRules); got != want {
			t.Errorf("got %s want %s", got, want)
		}
	}
	for in, want := range map[string]string{
		`CREATE ROLE "anon";`: `-- CREATE ROLE "anon";`,
		`CREATE ROLE "mine";`: `CREATE ROLE "mine";`,
		`ALTER ROLE "mine" WITH NOSUPERUSER LOGIN NOREPLICATION;`: `ALTER ROLE "mine" WITH LOGIN;`,
		`ALTER ROLE "anon" SET "statement_timeout" TO '3s';`:      `ALTER ROLE "anon" SET "statement_timeout" TO '3s';`,
		`GRANT "anon" TO "authenticator" WITH INHERIT FALSE;`:     `-- GRANT "anon" TO "authenticator" WITH INHERIT FALSE;`,
	} {
		if got := rewrite(in, roleRules); got != want {
			t.Errorf("got %s want %s", got, want)
		}
	}
}

type fake struct {
	cols map[string]map[string]bool
	log  []string
}

func (f *fake) columns(_ context.Context, t string) (map[string]bool, error) { return f.cols[t], nil }
func (f *fake) exec(_ context.Context, q string) error                       { f.log = append(f.log, q); return nil }
func (f *fake) copy(_ context.Context, q string, r io.Reader) (int64, error) {
	b, err := io.ReadAll(r)
	f.log = append(f.log, q+"|"+string(b))
	return int64(strings.Count(string(b), "\n")), err
}

func TestLoad(t *testing.T) {
	dump := "\\restrict x\nSET a = 1;\nSET transaction_timeout = 0;\n" +
		"COPY \"auth\".\"users\" (\"id\", \"new\", \"mail\") FROM stdin;\n1\tx\ta@b\n2\t\\N\t\\\\.\n\\.\n\n" +
		"COPY \"auth\".\"gone\" (\"id\") FROM stdin;\n1\n\\.\n" +
		"COPY \"public\".\"t\" (\"a\") FROM stdin;\nCOPY \"x\".\"y\" (\"z\") FROM stdin;\n\\restrict \n\\.\n" +
		"SELECT pg_catalog.setval('\"auth\".\"gone_seq\"', 1, true);\nSELECT pg_catalog.setval('\"public\".\"s\"', 1, true);\n"
	f := &fake{cols: map[string]map[string]bool{`"auth"."users"`: {`"id"`: true, `"mail"`: true}}}
	var warned []string
	n, err := load(t.Context(), strings.NewReader(dump), f, func(s string, _ ...any) { warned = append(warned, s) })
	want := []string{"SET a = 1", "COPY \"auth\".\"users\" (\"id\", \"mail\") FROM STDIN|1\ta@b\n2\t\\\\.\n",
		"COPY \"public\".\"t\" (\"a\") FROM STDIN|COPY \"x\".\"y\" (\"z\") FROM stdin;\n\\restrict \n", "SELECT pg_catalog.setval('\"public\".\"s\"', 1, true)"}
	if err != nil || !slices.Equal(f.log, want) || len(warned) != 2 || n[`"auth"."users"`] != 2 {
		t.Fatalf("%v %v %v\n%q", err, n, warned, f.log)
	}
	if _, err := load(t.Context(), strings.NewReader("COPY \"public\".\"t\" (\"a\") FROM stdin;\n1\n"), f, nil); err == nil {
		t.Fatal("a truncated dump was accepted")
	}
}

func TestOwnObjects(t *testing.T) {
	got := ownObjects(`CREATE POLICY "a" ON "storage"."objects" USING (("x" = 'a;

b'::text));
CREATE TRIGGER "own" AFTER INSERT ON "auth"."users" FOR EACH ROW EXECUTE FUNCTION "public"."new_user"();
CREATE TRIGGER "sys" BEFORE UPDATE ON "storage"."objects" FOR EACH ROW EXECUTE FUNCTION "storage"."update_updated_at_column"();
CREATE TABLE "auth"."x" ();`)
	if len(got) != 2 || !strings.Contains(got[0], "b'::text") || !strings.Contains(got[1], "own") {
		t.Fatalf("%q", got)
	}
}

func TestEventTriggers(t *testing.T) {
	got := eventTriggers(`CREATE EVENT TRIGGER "a" ON "ddl_command_end"
         WHEN TAG IN ('CREATE TABLE')
   EXECUTE FUNCTION "public"."f"();
ALTER EVENT TRIGGER "a" OWNER TO "postgres";
ALTER EVENT TRIGGER "a" DISABLE;
CREATE EVENT TRIGGER "b" ON "sql_drop"
   EXECUTE FUNCTION "extensions"."g"();
ALTER EVENT TRIGGER "b" DISABLE;`)
	if len(got) != 2 || !strings.Contains(got[1], "DISABLE") {
		t.Fatalf("%q", got)
	}
}
