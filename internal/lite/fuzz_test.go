package lite

import (
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// gen makes random policies and requests. Both servers get the same ones.
type gen struct{ *rand.Rand }

func (g gen) pick(s ...string) string { return s[g.IntN(len(s))] }

func (g gen) uuid() string {
	return g.pick("'"+annID+"'", "'"+bobID+"'", "auth.uid()", "(select auth.uid())", "(auth.jwt() ->> 'sub')::uuid", "null::uuid")
}

func (g gen) text(t string) string {
	return g.pick(t+".kind", "'a'", "'b'", "'%'", "null::text", "lower("+t+".kind)", "coalesce("+t+".kind, 'a')", "("+t+".meta ->> 'k')", "auth.role()", "nullif("+t+".kind, 'a')", "("+t+".kind || 'x')", t+".n::text")
}

func (g gen) num(t string) string {
	return g.pick(t+".n", t+".team", "0", "1", "2", "null::int", "length("+t+".kind)", "("+t+".n + 1)", "("+t+".meta ->> 'n')::int", "("+t+".n - "+t+".team)", "coalesce("+t+".n, 0)")
}

// cond is a condition on a row of fz_docs called t.
func (g gen) cond(t string, depth int) string {
	if depth > 0 && g.IntN(2) == 0 {
		a, b := g.cond(t, depth-1), g.cond(t, depth-1)
		switch g.IntN(5) {
		case 0:
			return "not (" + a + ")"
		case 1, 2:
			return "(" + a + ") or (" + b + ")"
		case 3:
			return "((" + a + ") and (" + b + ")) is not true"
		}
		return "(" + a + ") and (" + b + ")"
	}
	op := g.pick("=", "<>", "<", ">=", "is distinct from", "is not distinct from")
	switch g.IntN(16) {
	case 0, 1, 2:
		return t + ".owner " + g.pick("=", "=", "<>", "is distinct from") + " " + g.uuid()
	case 3:
		return g.text(t) + " " + g.pick("=", "<>", "is distinct from") + " " + g.text(t)
	case 4:
		return g.num(t) + " " + op + " " + g.num(t)
	case 5:
		return t + ".pub"
	case 6:
		return t + "." + g.pick("owner", "team", "kind", "pub", "meta") + g.pick(" is null", " is not null")
	case 7:
		return t + ".pub is " + g.pick("true", "false", "not true", "not false")
	case 8:
		return t + ".kind " + g.pick("like", "not like", "ilike") + " " + g.pick("'a%'", "'_'", "'%B%'", "''")
	case 9:
		return g.num(t) + g.pick(" in ", " not in ") + g.pick("(1, 2)", "(0, null)", "(3)")
	case 10:
		return t + ".team" + g.pick(" in ", " not in ") + "(select m.team from fz_members m where " + g.pick("m.user_id = auth.uid()", "m.lvl > 1", "true", "m.lvl = "+t+".n") + ")"
	case 11:
		return g.pick("", "not ") + "exists (select 1 from fz_members m where m.team = " + t + ".team and " + g.pick("m.user_id = auth.uid()", "m.user_id = "+t+".owner", "m.lvl >= "+t+".n") + ")"
	case 12:
		return t + ".meta " + g.pick("? 'k'", "? 'z'", "-> 'k' is null", "->> 'n' = '1'")
	case 13:
		return g.num(t) + g.pick(" between ", " not between ") + g.num(t) + " and " + g.num(t)
	case 14:
		return t + ".n = (select max(m.lvl) from fz_members m)"
	}
	return g.pick("true", "false", "auth.uid() is not null", "auth.role() = 'authenticated'", t+".kind = any (array['a', 'c'])", t+".kind <> all (array['a', 'c'])")
}

func (g gen) val(vals ...string) string { return g.pick(append(vals, "null")...) }

func (g gen) row(id int) string {
	return fmt.Sprintf(`{"id":%d,"owner":%s,"team":%s,"kind":%s,"n":%s,"pub":%s,"meta":%s}`, id, g.val(`"`+annID+`"`, `"`+annID+`"`, `"`+bobID+`"`),
		g.val("1", "2", "3"), g.val(`"a"`, `"b"`, `"AB"`, `""`), g.val("0", "1", "2"), g.val("true", "false"), g.val(`{"k":"a","n":1}`, `{"k":null}`, `{"n":"2"}`))
}

func (g gen) filter() string {
	return g.pick("id=gt.0", "id=lte.4", "id=eq."+strconv.Itoa(1+g.IntN(8)), "kind=neq.a", "n=gte.1", "or=(pub.is.true,kind.eq.a)", "not.and=(n.eq.1,pub.is.true)", "meta->>k=eq.a", "owner=eq."+annID)
}

// sorted returns the rows by id: written ones have no order in PostgreSQL.
func sorted(r reply) any {
	v := r.json()
	if rows, ok := v.([]any); ok {
		slices.SortFunc(rows, func(a, b any) int {
			return int(a.(map[string]any)["id"].(float64) - b.(map[string]any)["id"].(float64))
		})
	}
	return v
}

// TestPolicyFuzz compares random policies with PostgreSQL. It needs the
// reference of TestCompare; FUZZ_SEED repeats a run and FUZZ_TIME prolongs it.
func TestPolicyFuzz(t *testing.T) {
	ref, env := reference(t)
	f := start(t)
	seed := uint64(time.Now().UnixNano())
	if s, err := strconv.ParseUint(os.Getenv("FUZZ_SEED"), 10, 64); err == nil {
		seed = s
	}
	long := 20 * time.Second
	if d, err := time.ParseDuration(os.Getenv("FUZZ_TIME")); err == nil {
		long = d
	}
	refSQL := func(sql string) reply { return ref.do("POST", "/pg/query", ref.svc, map[string]string{"query": sql}) }
	must := func(sql string) {
		t.Helper()
		if r := refSQL(sql); r.code != 200 {
			t.Fatalf("reference: %d %s\n%s", r.code, r.body, sql)
		}
	}
	const drop = `drop table if exists fz_docs, fz_members;`
	const schema = `
create table fz_docs (id integer primary key, owner uuid, team integer, kind text, n integer, pub boolean, meta jsonb);
create table fz_members (team integer, user_id uuid, lvl integer, primary key (team, user_id));
alter table fz_docs enable row level security; alter table fz_members enable row level security;`
	must(drop)
	t.Cleanup(func() { refSQL(drop) })
	must(schema + `grant all on fz_docs, fz_members to anon, authenticated, service_role; notify pgrst, 'reload schema';`)
	f.exec(schema)
	for i := 0; ref.do("GET", "/rest/v1/fz_docs?select=id", ref.svc, nil).code != 200 && i < 40; i++ {
		time.Sleep(250 * time.Millisecond)
	}
	users := [2]map[string]string{testUsers(f.svc, secret), testUsers(ref.svc, env["JWT_SECRET"])}
	g := gen{rand.New(rand.NewPCG(seed, 1))}
	rounds, requests, refused, denied, bad := 0, 0, 0, 0, 0
	for end := time.Now().Add(long); time.Now().Before(end) && bad < 5; rounds++ {
		var log []string
		reset := `delete from fz_docs; delete from fz_members;
insert into fz_members values (1, '` + annID + `', 2), (2, '` + bobID + `', 1), (3, '` + annID + `', 0), (3, '` + bobID + `', 3);`
		f.exec(reset)
		must(reset)
		rows := make([]string, 6)
		for i := range rows {
			rows[i] = g.row(i + 1)
		}
		for _, x := range []*fixture{f, ref} {
			if r := x.do("POST", "/rest/v1/fz_docs", x.svc, "["+strings.Join(rows, ",")+"]"); r.code != 201 {
				t.Fatalf("rows: %d %s", r.code, r.body)
			}
		}
		log = append(log, rows...)
		var drops []string
		add := func(table, sql string) {
			name := fmt.Sprintf("p%d", len(drops))
			sql = "create policy " + name + " on " + table + " " + sql
			_, _, err := f.s.Query(t.Context(), sql)
			r := refSQL(sql)
			undo := "drop policy " + name + " on " + table
			switch {
			case err == nil && r.code == 200:
				drops, log = append(drops, undo), append(log, sql)
			case err == nil:
				bad++
				t.Errorf("only SQLite takes this policy: %s\n%s", sql, r.body)
				f.exec(undo)
			case r.code == 200:
				refused++
				must(undo)
			}
		}
		roles := func() string { return g.pick("", "", " to authenticated", " to anon", " to anon, authenticated") }
		for range 1 + g.IntN(2) {
			add("fz_members", "for select"+roles()+" using ("+g.pick("true", "user_id = auth.uid()", "lvl > 1", "team in (1, 3)")+")")
		}
		for range 2 + g.IntN(4) {
			kind := g.pick("", "", "", " as restrictive")
			switch g.IntN(6) {
			case 0:
				add("fz_docs", kind+" for all"+roles()+" using ("+g.cond("fz_docs", 2)+")"+g.pick("", " with check ("+g.cond("fz_docs", 1)+")"))
			case 1, 2:
				add("fz_docs", kind+" for select"+roles()+" using ("+g.cond("fz_docs", 2)+")")
			case 3:
				add("fz_docs", kind+" for insert"+roles()+" with check ("+g.cond("fz_docs", 2)+")")
			case 4:
				add("fz_docs", kind+" for update"+roles()+" using ("+g.cond("fz_docs", 2)+")"+g.pick("", " with check ("+g.cond("fz_docs", 1)+")"))
			case 5:
				add("fz_docs", kind+" for delete"+roles()+" using ("+g.cond("fz_docs", 2)+")")
			}
		}
		same := func(who, method, path string, body any, h ...string) bool {
			x := f.do(method, path, users[0][who], body, h...)
			y := ref.do(method, path, users[1][who], body, h...)
			requests++
			if x.code == 401 || x.code == 403 {
				denied++
			}
			cx, cy := x.str("code"), y.str("code")
			if cy == "XX000" { // PostgreSQL's planner gave up
				return false
			}
			ok := x.code == y.code && cx == cy && (x.code >= 400 || reflect.DeepEqual(sorted(x), sorted(y)))
			if !ok {
				bad++
				t.Errorf("seed %d, round %d: %s %s %s %v %v\n  lite     %d %s\n  official %d %s\n  %s", seed, rounds, who, method, path, body, h, x.code, x.body, y.code, y.body, strings.Join(log, "\n  "))
			}
			return ok
		}
		for range 8 {
			who := g.pick("ann", "ann", "bob", "anon")
			ret := g.pick("return=representation", "return=minimal")
			ok := true
			switch g.IntN(6) {
			case 0, 1:
				ok = same(who, "GET", "/rest/v1/fz_docs?order=id&"+g.filter(), nil)
			case 2:
				ok = same(who, "POST", "/rest/v1/fz_docs", g.row(1+g.IntN(12)), "Prefer", ret)
			case 3:
				ok = same(who, "PATCH", "/rest/v1/fz_docs?"+g.filter(), g.pick(`{"n":2}`, `{"kind":"a"}`, `{"owner":"`+annID+`"}`, `{"owner":"`+bobID+`","team":3}`, `{"pub":null}`), "Prefer", ret)
			case 4:
				ok = same(who, "DELETE", "/rest/v1/fz_docs?"+g.filter(), nil, "Prefer", ret)
			case 5:
				ok = same(who, "POST", "/rest/v1/fz_docs", g.row(1+g.IntN(8)), "Prefer", g.pick("resolution=merge-duplicates,", "resolution=ignore-duplicates,")+ret)
			}
			if !ok || !same("svc", "GET", "/rest/v1/fz_docs?order=id", nil) {
				break
			}
		}
		f.exec(strings.Join(drops, ";"))
		must(strings.Join(append(drops, "select 1"), ";"))
	}
	t.Logf("seed %d: %d rounds, %d requests, %d denied, %d policies refused by SQLite", seed, rounds, requests, denied, refused)
}
