//go:build compat

package storage

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func setup(t *testing.T) {
	psql(t, reset)
	t.Cleanup(func() { psql(t, reset) })
}

func TestMisc(t *testing.T) {
	run(t,
		call{method: "GET", path: "/status"},
		call{method: "GET", path: "/health", auth: service},
		call{method: "GET", path: "/version"},
		call{method: "GET", path: "/.well-known/jwks.json"},
		call{method: "GET", path: "/nope"},
		call{method: "GET", path: "/object"},
		call{method: "PATCH", path: "/object/st-x/y", auth: service},
		call{method: "POST", path: "/vector/ListIndexes", auth: service, body: `{}`},
		call{method: "GET", path: "/iceberg/v1/config", auth: service},
		call{name: "no token", method: "GET", path: "/bucket"},
		call{name: "garbage token", method: "GET", path: "/bucket", auth: "abc"},
		call{name: "forged token", method: "GET", path: "/bucket", auth: sign("not the secret, but long enough to be one", map[string]any{"role": "service_role", "exp": time.Now().Unix() + 99})},
		call{name: "expired token", method: "GET", path: "/bucket", auth: token(map[string]any{"role": "service_role"}, -time.Hour)},
		call{name: "unknown role", method: "GET", path: "/bucket", auth: token(map[string]any{"role": "st_nobody"}, time.Hour)},
		call{name: "role none", method: "GET", path: "/bucket/st-x", auth: token(map[string]any{"role": "none"}, time.Hour), skipBody: true},
	)
}

func TestBuckets(t *testing.T) {
	setup(t)
	run(t,
		bucket("st-a", `,"public":true`),
		bucket("st-a", ``),
		bucket("st-b", `,"file_size_limit":100,"allowed_mime_types":["image/*","text/plain"]`),
		bucket("st-c", `,"file_size_limit":"1MB"`),
		bucket("st-d", `,"file_size_limit":"1 lightyear"`),
		bucket("st-d", `,"allowed_mime_types":["nonsense"]`),
		bucket("st-d", `,"file_size_limit":99999999999999`),
		bucket("st-d/x", ``),
		bucket(" st-d", ``),
		bucket(strings.Repeat("s", 101), ``),
		call{name: "without name", method: "POST", path: "/bucket", auth: service, body: `{"public":true}`},
		call{name: "wrong types", method: "POST", path: "/bucket", auth: service, body: `{"name":"st-e","public":"maybe"}`},
		call{name: "coerced type", method: "POST", path: "/bucket", auth: service, body: `{"name":"st-e","public":"true"}`},
		call{name: "bad json", method: "POST", path: "/bucket", auth: service, body: `{"name":`},
		call{name: "empty json", method: "POST", path: "/bucket", auth: service, head: map[string]string{"Content-Type": "application/json"}},
		call{name: "anon creates", method: "POST", path: "/bucket", auth: anon, body: `{"name":"st-anon"}`},
		call{name: "user creates", method: "POST", path: "/bucket", auth: alice, body: `{"name":"st-user"}`},
		call{method: "GET", path: "/bucket/st-a", auth: service},
		call{method: "GET", path: "/bucket/st-b", auth: service},
		call{method: "GET", path: "/bucket/st-b", auth: anon, name: "anon reads bucket"},
		call{method: "GET", path: "/bucket/st-none", auth: service},
		call{method: "GET", path: "/bucket?search=st-&sortColumn=name", auth: service},
		call{method: "GET", path: "/bucket?search=st-&limit=1&offset=1&sortColumn=name&sortOrder=desc", auth: service},
		call{method: "GET", path: "/bucket?limit=0", auth: service},
		call{method: "GET", path: "/bucket?limit=x", auth: service},
		call{method: "GET", path: "/bucket?sortColumn=evil", auth: service},
		call{method: "GET", path: "/bucket?search=st-&sortColumn=name", auth: anon, name: "anon lists buckets"},
		call{name: "update", method: "PUT", path: "/bucket/st-b", auth: service, body: `{"public":true,"file_size_limit":null,"allowed_mime_types":null}`},
		call{method: "GET", path: "/bucket/st-b", auth: service, name: "after update"},
		call{name: "update missing", method: "PUT", path: "/bucket/st-none", auth: service, body: `{"public":true}`},
		call{name: "update as anon", method: "PUT", path: "/bucket/st-b", auth: anon, body: `{"public":false}`},
		call{name: "update nothing", method: "PUT", path: "/bucket/st-b", auth: service, body: `{}`},
		call{method: "GET", path: "/bucket/st-a/lifecycle", auth: service, skipBody: true},
		upload("st-a/one.txt", service, "one", nil),
		call{name: "delete not empty", method: "DELETE", path: "/bucket/st-a", auth: service},
		call{name: "empty as anon", method: "POST", path: "/bucket/st-a/empty", auth: anon},
		call{name: "empty missing", method: "POST", path: "/bucket/st-none/empty", auth: service},
		call{name: "delete as anon", method: "DELETE", path: "/bucket/st-c", auth: anon},
		call{name: "delete", method: "DELETE", path: "/bucket/st-c", auth: service},
		call{name: "delete twice", method: "DELETE", path: "/bucket/st-c", auth: service},
	)
	// Emptying needs the job queue in the official server, so wait for ours only.
	if a, err := ours.send(call{method: "POST", path: "/bucket/st-a/empty", auth: service}); err != nil || a.status != 200 {
		t.Fatalf("empty: %v %+v", err, a)
	}
	time.Sleep(300 * time.Millisecond)
	if a, _ := ours.send(call{method: "DELETE", path: "/bucket/st-a", auth: service}); a.status != 200 {
		t.Errorf("delete after empty: %+v", a)
	}
}

func TestUpload(t *testing.T) {
	setup(t)
	body, ct := form([][2]string{{"cacheControl", "3600"}, {"metadata", `{"color":"red","n":1}`}}, "image/png", "not really a png")
	bad, _ := form([][2]string{{"cacheControl", "3600"}}, "video/mp4", "x")
	big, _ := form(nil, "text/plain", strings.Repeat("x", 200))
	run(t,
		bucket("st-up", ``), bucket("st-lim", `,"file_size_limit":100,"allowed_mime_types":["image/*","text/plain"]`),
		upload("st-up/a.txt", service, "hello", nil),
		upload("st-up/a.txt", service, "again", nil),
		upload("st-up/a.txt", service, "upsert", map[string]string{"X-Upsert": "true"}),
		upload("st-up/deep/er/%C3%A7%20a%C4%9F.txt", service, "unicode", nil),
		upload("st-up/deep/a%20b+c&d=e!'().txt", service, "special", nil),
		upload("st-up/a%3Fb.txt", service, "question", nil),
		upload("st-up/a%23b.txt", service, "hash", nil),
		upload("st-up/a%7Bb.txt", service, "brace", nil),
		upload("st-up/empty.txt", service, "", nil),
		upload("st-up/notype", service, "bytes", map[string]string{"Content-Type": "-", "Cache-Control": "-"}),
		upload("st-up/enc.txt", service, "zzz", map[string]string{"Content-Encoding": "gzip"}),
		upload("st-up/robots.txt", service, "r", map[string]string{"X-Robots-Tag": "all"}),
		upload("st-up/robots2.txt", service, "r", map[string]string{"X-Robots-Tag": "nonsense value"}),
		upload("st-up/meta.txt", service, "m", map[string]string{"X-Metadata": "eyJjb2xvciI6ImJsdWUifQ=="}),
		upload("st-none/a.txt", service, "x", nil),
		upload("st-up/", service, "x", nil),
		upload("st-lim/big.txt", service, strings.Repeat("x", 101), nil),
		upload("st-lim/fits.txt", service, strings.Repeat("x", 100), nil),
		upload("st-lim/mime.html", service, "x", map[string]string{"Content-Type": "text/html"}),
		upload("st-lim/img.png", service, "x", map[string]string{"Content-Type": "image/png"}),
		upload("st-lim/odd", service, "x", map[string]string{"Content-Type": "nonsense"}),
		call{name: "form", method: "POST", path: "/object/st-up/form.png", auth: service, body: body, head: map[string]string{"Content-Type": ct}},
		call{method: "GET", path: "/object/info/st-up/form.png", auth: service},
		call{name: "form put", method: "PUT", path: "/object/st-up/form.png", auth: service, body: body, head: map[string]string{"Content-Type": ct}},
		call{name: "put new key", method: "PUT", path: "/object/st-up/new.txt", auth: service, body: "new", head: map[string]string{"Content-Type": "text/plain"}},
		call{name: "form wrong mime", method: "POST", path: "/object/st-lim/f.mp4", auth: service, body: bad, head: map[string]string{"Content-Type": ct}},
		call{name: "form too large", method: "POST", path: "/object/st-lim/f.txt", auth: service, body: big, head: map[string]string{"Content-Type": ct}},
		call{name: "form without boundary", method: "POST", path: "/object/st-up/f.txt", auth: service, body: big, head: map[string]string{"Content-Type": "multipart/form-data"}, skipBody: true},
		call{name: "form without file", method: "POST", path: "/object/st-up/f.txt", auth: service, body: "--stBoundary--\r\n", head: map[string]string{"Content-Type": ct}, skipBody: true},
		call{method: "POST", path: "/object/list/st-up", auth: service, body: `{"prefix":""}`},
		call{method: "POST", path: "/object/list/st-lim", auth: service, body: `{"prefix":""}`, name: "nothing refused is listed"},
	)
	for _, f := range []string{"a.txt", "deep/er/%C3%A7%20a%C4%9F.txt", "deep/a%20b+c&d=e!'().txt", "empty.txt", "notype", "enc.txt", "robots.txt", "meta.txt", "form.png"} {
		run(t, call{name: "read back " + f, method: "GET", path: "/object/st-up/" + f, auth: service},
			call{name: "info " + f, method: "GET", path: "/object/info/st-up/" + f, auth: service})
	}
}

func TestTraversal(t *testing.T) {
	setup(t)
	run(t, bucket("st-t", `,"public":true`))
	raw := func(path string) func(*side, *http.Request) {
		return func(s *side, r *http.Request) {
			p := strings.TrimPrefix(s.base, r.URL.Scheme+"://"+r.URL.Host)
			r.URL.Opaque = "//" + r.URL.Host + p + path
		}
	}
	for _, k := range []string{"..%2Fescape.txt", "a/..%2F..%2F..%2Fescape.txt", "%2e%2e/escape.txt", "./x.txt", "a/./b.txt", "a//b.txt",
		"..%5Cescape.txt", "%00.txt", "a%0Ab.txt", "%2Fetc%2Fpasswd", "C%3A%5Cx", "...", "a/.../b"} {
		run(t,
			call{name: "upload " + k, method: "POST", path: "/", auth: service, body: "x", head: map[string]string{"Content-Type": "text/plain"}, do: raw("/object/st-t/" + k)},
			call{name: "read " + k, method: "GET", path: "/", auth: service, do: raw("/object/st-t/" + k)},
			call{name: "public " + k, method: "GET", path: "/", do: raw("/object/public/st-t/" + k)},
		)
	}
	run(t,
		call{name: "bucket ..", method: "GET", path: "/", do: raw("/object/public/%2E%2E/st-t/x"), skipBody: true},
		call{name: "copy to ..", method: "POST", path: "/object/copy", auth: service, body: `{"bucketId":"st-t","sourceKey":"...","destinationKey":"../../x"}`},
		call{name: "move to ..", method: "POST", path: "/object/move", auth: service, body: `{"bucketId":"st-t","sourceKey":"...","destinationKey":"a/../../x"}`},
		call{name: "list all", method: "POST", path: "/object/list/st-t", auth: service, body: `{"prefix":""}`},
	)
}

func TestDownload(t *testing.T) {
	setup(t)
	text := strings.Repeat("0123456789", 50)
	run(t, bucket("st-pub", `,"public":true`), bucket("st-prv", ``),
		upload("st-pub/a.txt", service, text, nil), upload("st-prv/a.txt", service, text, nil),
		upload("st-pub/page.html", service, "<script>alert(1)</script>", map[string]string{"Content-Type": "text/html; charset=utf-8"}),
		upload("st-pub/x.svg", service, "<svg/>", map[string]string{"Content-Type": "image/svg+xml"}),
	)
	ref.vars["etag"], ours.vars["etag"] = etagOf(t, ref), etagOf(t, ours)
	get := func(name, path, auth string, head map[string]string) call {
		return call{name: name, method: "GET", path: path, auth: auth, head: head}
	}
	pub := "/object/public/st-pub/a.txt"
	run(t,
		get("public", pub, "", nil),
		get("public html", "/object/public/st-pub/page.html", "", nil),
		get("public svg", "/object/public/st-pub/x.svg", "", nil),
		get("private as public", "/object/public/st-prv/a.txt", "", nil),
		get("public missing", "/object/public/st-pub/none", "", nil),
		get("public missing bucket", "/object/public/st-none/a", "", nil),
		get("authenticated", "/object/authenticated/st-prv/a.txt", service, nil),
		get("authenticated anon", "/object/authenticated/st-prv/a.txt", anon, nil),
		get("authenticated no token", "/object/authenticated/st-prv/a.txt", "", nil),
		get("plain", "/object/st-prv/a.txt", service, nil),
		get("plain anon", "/object/st-prv/a.txt", anon, nil),
		get("plain no token, public", "/object/st-pub/a.txt", "", nil),
		get("plain no token, private", "/object/st-prv/a.txt", "", nil),
		get("plain bad token, public", "/object/st-pub/a.txt", "junk", nil),
		get("missing", "/object/st-prv/none", service, nil),
		get("etag match", pub, "", map[string]string{"If-None-Match": "{{etag}}"}),
		get("etag weak", pub, "", map[string]string{"If-None-Match": "W/{{etag}}, \"x\""}),
		get("etag star", pub, "", map[string]string{"If-None-Match": "*"}),
		get("etag other", pub, "", map[string]string{"If-None-Match": `"other"`}),
		get("modified since past", pub, "", map[string]string{"If-Modified-Since": "Mon, 01 Jan 2024 00:00:00 GMT"}),
		get("modified since future", pub, "", map[string]string{"If-Modified-Since": "Fri, 01 Jan 2049 00:00:00 GMT"}),
		get("modified since junk", pub, "", map[string]string{"If-Modified-Since": "junk"}),
		get("if-match", pub, "", map[string]string{"If-Match": `"other"`}),
		get("unmodified since past", pub, "", map[string]string{"If-Unmodified-Since": "Mon, 01 Jan 2024 00:00:00 GMT"}),
		get("range", pub, "", map[string]string{"Range": "bytes=0-9"}),
		get("range open", pub, "", map[string]string{"Range": "bytes=495-"}),
		get("range suffix", pub, "", map[string]string{"Range": "bytes=-5"}),
		get("range too long", pub, "", map[string]string{"Range": "bytes=490-9999"}),
		get("range beyond", pub, "", map[string]string{"Range": "bytes=5000-"}),
		get("range reversed", pub, "", map[string]string{"Range": "bytes=9-1"}),
		get("range junk", pub, "", map[string]string{"Range": "potatoes"}),
		get("range several", pub, "", map[string]string{"Range": "bytes=0-1,5-6"}),
		get("range private", "/object/st-prv/a.txt", service, map[string]string{"Range": "bytes=10-19"}),
		get("range and etag", pub, "", map[string]string{"Range": "bytes=0-9", "If-None-Match": "{{etag}}"}),
		get("download", pub+"?download", "", nil),
		get("download empty", pub+"?download=", "", nil),
		get("download name", pub+"?download=report.txt", "", nil),
		get("download unicode", pub+"?download=%C3%A7a%C4%9F%20(1)'%22%0A.txt", "", nil),
		get("info", "/object/info/st-prv/a.txt", service, nil),
		get("info authenticated", "/object/info/authenticated/st-prv/a.txt", service, nil),
		get("info anon", "/object/info/st-prv/a.txt", anon, nil),
		get("info public", "/object/info/public/st-pub/a.txt", "", nil),
		get("info public, private", "/object/info/public/st-prv/a.txt", "", nil),
		get("info missing", "/object/info/st-prv/none", service, nil),
	)
	for _, p := range []string{"/object/public/st-pub/a.txt", "/object/public/st-prv/a.txt", "/object/st-prv/a.txt", "/object/authenticated/st-prv/a.txt",
		"/object/info/st-prv/a.txt", "/object/st-prv/none", "/object/public/st-pub/page.html", "/object/public/st-pub/a.txt?download=x"} {
		auth := service
		if strings.Contains(p, "public") {
			auth = ""
		}
		run(t, call{method: "HEAD", path: p, auth: auth})
	}
	run(t, call{name: "HEAD etag other", method: "HEAD", path: pub, head: map[string]string{"If-None-Match": `"other"`}},
		call{name: "HEAD etag match", method: "HEAD", path: pub, head: map[string]string{"If-None-Match": "{{etag}}"}},
		call{name: "HEAD anon", method: "HEAD", path: "/object/st-prv/a.txt", auth: anon})
}

func etagOf(t *testing.T, s *side) string {
	a, err := s.send(call{method: "GET", path: "/object/public/st-pub/a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	return a.head.Get("Etag")
}

func TestList(t *testing.T) {
	setup(t)
	run(t, bucket("st-ls", ``))
	for _, k := range []string{"a.txt", "b.txt", "C2.txt", "dir/1.txt", "dir/2.txt", "dir/sub/3.txt", "dir2/x", "pct%25_x", "z/.emptyFolderPlaceholder", "%C3%A7.txt"} {
		run(t, upload("st-ls/"+k, service, k, nil))
	}
	list := func(name, body string) call {
		return call{name: name, method: "POST", path: "/object/list/st-ls", auth: service, body: body}
	}
	run(t,
		list("root", `{"prefix":""}`), list("folder", `{"prefix":"dir"}`), list("folder slash", `{"prefix":"dir/"}`),
		list("sub", `{"prefix":"dir/sub"}`), list("limit", `{"prefix":"","limit":2,"offset":1}`),
		list("desc", `{"prefix":"","sortBy":{"column":"name","order":"desc"}}`),
		list("by created", `{"prefix":"","sortBy":{"column":"created_at","order":"desc"}}`),
		list("by updated", `{"prefix":"dir","sortBy":{"column":"updated_at","order":"asc"}}`),
		list("sort default order", `{"prefix":"","sortBy":{"column":"name"}}`),
		list("search", `{"prefix":"","search":"b"}`), list("search in folder", `{"prefix":"dir","search":"2"}`),
		list("search wildcard", `{"prefix":"","search":"%"}`), list("search wildcard by date", `{"prefix":"","search":"_","sortBy":{"column":"created_at"}}`),
		list("null sort", `{"prefix":"","sortBy":null}`), list("null limit", `{"prefix":"","limit":null}`),
		list("empty order", `{"prefix":"","sortBy":{"column":"name","order":""}}`),
		list("exact", `{"prefix":"dir/1.txt","exactMatch":true}`),
		list("no prefix", `{"limit":1}`), list("bad column", `{"prefix":"","sortBy":{"column":"evil"}}`), list("bad limit", `{"prefix":"","limit":0}`),
		list("bad offset", `{"prefix":"","offset":-1}`), call{name: "not an object", method: "POST", path: "/object/list/st-ls", auth: service, body: `["a"]`, head: map[string]string{"Content-Type": "application/json"}},
		call{name: "missing bucket", method: "POST", path: "/object/list/st-none", auth: service, body: `{"prefix":""}`},
		call{name: "anon", method: "POST", path: "/object/list/st-ls", auth: anon, body: `{"prefix":""}`},
	)
	v2 := func(name, body string) call {
		return call{name: "v2 " + name, method: "POST", path: "/object/list-v2/st-ls", auth: service, body: body, save: map[string]string{"cursor": "nextCursor"}}
	}
	run(t,
		v2("exact", `{"prefix":"dir/1.txt","exactMatch":true}`),
		v2("exact with delimiter", `{"prefix":"dir/1.txt","exactMatch":true,"with_delimiter":true}`),
		v2("exact missing", `{"prefix":"dir","exactMatch":true}`),
		v2("exact without prefix", `{"exactMatch":true}`),
		v2("all", `{}`), v2("limit", `{"limit":3}`), v2("next", `{"limit":3,"cursor":"{{cursor}}"}`),
		v2("delimiter", `{"with_delimiter":true}`), v2("delimiter limit", `{"with_delimiter":true,"limit":3}`),
		v2("delimiter next", `{"with_delimiter":true,"limit":3,"cursor":"{{cursor}}"}`),
		v2("prefix", `{"prefix":"dir","with_delimiter":true}`), v2("prefix slash", `{"prefix":"dir/","with_delimiter":true}`),
		v2("prefix flat", `{"prefix":"dir/"}`), v2("desc", `{"sortBy":{"column":"name","order":"desc"},"limit":2}`),
		v2("desc next", `{"sortBy":{"column":"name","order":"desc"},"limit":2,"cursor":"{{cursor}}"}`),
		v2("delimiter desc", `{"with_delimiter":true,"sortBy":{"column":"name","order":"desc"},"limit":2}`),
		v2("delimiter desc next", `{"with_delimiter":true,"limit":2,"cursor":"{{cursor}}"}`),
		v2("bad cursor", `{"cursor":"!!"}`), v2("bad cursor 2", `{"cursor":"Zm9v"}`), v2("bad limit", `{"limit":0}`), v2("large limit", `{"limit":5000}`),
		v2("bad column", `{"sortBy":{"column":"last_accessed_at"}}`),
	)
	for _, col := range []string{"created_at", "updated_at"} {
		for _, d := range []string{"", `"with_delimiter":true,`} {
			c := v2(col+d, `{`+d+`"limit":2,"sortBy":{"column":"`+col+`","order":"desc"}}`)
			n := v2(col+d+" next", `{`+d+`"limit":2,"cursor":"{{cursor}}"}`)
			c.skipBody, n.skipBody = false, false
			run(t, maskCursor(c), maskCursor(n))
		}
	}
}

// maskCursor skips the body where the cursor holds a time.
func maskCursor(c call) call { c.skipBody = true; c.skip = []string{"Content-Length"}; return c }

func TestObjects(t *testing.T) {
	setup(t)
	post := func(name, path, auth, body string) call {
		return call{name: name, method: "POST", path: path, auth: auth, body: body}
	}
	run(t, bucket("st-o", ``), bucket("st-o2", `,"allowed_mime_types":["image/png"]`), bucket("st-o3", `,"file_size_limit":2`),
		upload("st-o/a.txt", service, "aaaa", map[string]string{"X-Metadata": "eyJjb2xvciI6ImJsdWUifQ=="}), upload("st-o/b.txt", alice, "denied", nil),
		upload("st-o/b.txt", service, "bbbb", nil), upload("st-o/c.txt", service, "cccc", nil), upload("st-o/d/e.txt", service, "eeee", nil),
		post("copy", "/object/copy", service, `{"bucketId":"st-o","sourceKey":"a.txt","destinationKey":"copy.txt"}`),
		post("copy exists", "/object/copy", service, `{"bucketId":"st-o","sourceKey":"a.txt","destinationKey":"b.txt"}`),
		call{name: "copy upsert", method: "POST", path: "/object/copy", auth: service, body: `{"bucketId":"st-o","sourceKey":"a.txt","destinationKey":"copy.txt"}`, head: map[string]string{"X-Upsert": "true"}},
		post("copy bucket", "/object/copy", service, `{"bucketId":"st-o","sourceKey":"a.txt","destinationBucket":"st-o3","destinationKey":"x/copy.txt"}`),
		post("copy bucket mime", "/object/copy", service, `{"bucketId":"st-o","sourceKey":"a.txt","destinationBucket":"st-o2","destinationKey":"copy.txt"}`),
		post("copy new metadata", "/object/copy", service, `{"bucketId":"st-o","sourceKey":"a.txt","destinationKey":"meta.txt","copyMetadata":false,"metadata":{"mimetype":"text/markdown","cacheControl":"max-age=5"}}`),
		post("copy missing", "/object/copy", service, `{"bucketId":"st-o","sourceKey":"none","destinationKey":"x"}`),
		post("copy missing bucket", "/object/copy", service, `{"bucketId":"st-o","sourceKey":"a.txt","destinationBucket":"st-none","destinationKey":"x"}`),
		post("copy anon", "/object/copy", anon, `{"bucketId":"st-o","sourceKey":"a.txt","destinationKey":"x"}`),
		post("copy onto itself", "/object/copy", service, `{"bucketId":"st-o","sourceKey":"a.txt","destinationKey":"a.txt"}`),
		post("copy incomplete", "/object/copy", service, `{"bucketId":"st-o"}`),
		call{method: "GET", path: "/object/st-o/copy.txt", auth: service}, call{method: "GET", path: "/object/info/st-o/copy.txt", auth: service},
		call{method: "GET", path: "/object/info/st-o/meta.txt", auth: service}, call{method: "GET", path: "/object/st-o3/x/copy.txt", auth: service},
		post("move", "/object/move", service, `{"bucketId":"st-o","sourceKey":"copy.txt","destinationKey":"moved/m.txt"}`),
		call{method: "GET", path: "/object/st-o/moved/m.txt", auth: service}, call{method: "GET", path: "/object/st-o/copy.txt", auth: service, name: "moved away"},
		post("move bucket", "/object/move", service, `{"bucketId":"st-o","sourceKey":"moved/m.txt","destinationBucket":"st-o3","destinationKey":"m.txt"}`),
		post("move exists", "/object/move", service, `{"bucketId":"st-o","sourceKey":"a.txt","destinationKey":"b.txt"}`),
		post("move missing", "/object/move", service, `{"bucketId":"st-o","sourceKey":"none","destinationKey":"x"}`),
		post("move anon", "/object/move", anon, `{"bucketId":"st-o","sourceKey":"a.txt","destinationKey":"x"}`),
		post("move onto itself", "/object/move", service, `{"bucketId":"st-o","sourceKey":"a.txt","destinationKey":"a.txt"}`),
		call{name: "delete anon", method: "DELETE", path: "/object/st-o/a.txt", auth: anon},
		call{name: "delete", method: "DELETE", path: "/object/st-o/c.txt", auth: service},
		call{name: "delete again", method: "DELETE", path: "/object/st-o/c.txt", auth: service},
		call{name: "delete with empty json", method: "DELETE", path: "/object/st-o/meta.txt", auth: service, body: `{}`},
		call{name: "delete many", method: "DELETE", path: "/object/st-o", auth: service, body: `{"prefixes":["b.txt","none","d/e.txt"]}`, skipBody: true, skip: []string{"Content-Length"}},
		call{name: "delete many anon", method: "DELETE", path: "/object/st-o", auth: anon, body: `{"prefixes":["a.txt"]}`},
		call{name: "delete many none", method: "DELETE", path: "/object/st-o", auth: service, body: `{"prefixes":[]}`},
		call{name: "delete many bad", method: "DELETE", path: "/object/st-o", auth: service, body: `{"prefixes":"a.txt"}`},
		call{name: "delete one of many", method: "DELETE", path: "/object/st-o", auth: service, body: `{"prefixes":["a.txt"]}`},
		call{name: "what is left", method: "POST", path: "/object/list/st-o", auth: service, body: `{"prefix":""}`},
	)
}

func TestSigned(t *testing.T) {
	setup(t)
	now := time.Now().Unix()
	claims := func(m map[string]any) string {
		m["iat"] = now
		if m["exp"] == nil {
			m["exp"] = now + 600
		}
		return sign(conf["JWT_SECRET"], m)
	}
	get := func(name, tok string) call {
		return call{name: name, method: "GET", path: "/object/sign/st-s/a.txt?token=" + tok}
	}
	run(t, bucket("st-s", ``), upload("st-s/a.txt", service, "signed content", nil), upload("st-s/b%20%C3%A7.txt", service, "b", nil),
		call{name: "sign", method: "POST", path: "/object/sign/st-s/a.txt", auth: service, body: `{"expiresIn":600}`, save: map[string]string{"url": "signedURL"}},
		call{name: "use", method: "GET", path: "{{url}}"},
		call{name: "use download", method: "GET", path: "{{url}}&download=x.txt"},
		call{name: "use range", method: "GET", path: "{{url}}", head: map[string]string{"Range": "bytes=0-3"}},
		call{name: "sign special", method: "POST", path: "/object/sign/st-s/b%20%C3%A7.txt", auth: service, body: `{"expiresIn":600}`, save: map[string]string{"url2": "signedURL"}},
		call{name: "sign transform", method: "POST", path: "/object/sign/st-s/a.txt", auth: service, body: `{"expiresIn":600,"transform":{"width":100,"height":50,"resize":"contain","quality":50,"format":"origin"}}`},
		call{name: "sign empty transform", method: "POST", path: "/object/sign/st-s/a.txt", auth: service, body: `{"expiresIn":600,"transform":{}}`},
		call{name: "sign missing", method: "POST", path: "/object/sign/st-s/none", auth: service, body: `{"expiresIn":600}`},
		call{name: "sign anon", method: "POST", path: "/object/sign/st-s/a.txt", auth: anon, body: `{"expiresIn":600}`},
		call{name: "sign without life", method: "POST", path: "/object/sign/st-s/a.txt", auth: service, body: `{}`},
		call{name: "sign zero", method: "POST", path: "/object/sign/st-s/a.txt", auth: service, body: `{"expiresIn":0}`},
		call{name: "sign many", method: "POST", path: "/object/sign/st-s", auth: service, body: `{"expiresIn":600,"paths":["a.txt","none","b ç.txt"]}`},
		call{name: "sign many anon", method: "POST", path: "/object/sign/st-s", auth: anon, body: `{"expiresIn":600,"paths":["a.txt"]}`},
		call{name: "sign many empty", method: "POST", path: "/object/sign/st-s", auth: service, body: `{"expiresIn":600,"paths":[]}`},
		get("own token", claims(map[string]any{"url": "st-s/a.txt", "scope": "download"})),
		get("legacy token", claims(map[string]any{"url": "st-s/a.txt"})),
		get("other object", claims(map[string]any{"url": "st-s/b.txt", "scope": "download"})),
		get("upload token", claims(map[string]any{"url": "st-s/a.txt", "scope": "upload", "upsert": true})),
		get("legacy upload token", claims(map[string]any{"url": "st-s/a.txt", "upsert": true})),
		get("expired", claims(map[string]any{"url": "st-s/a.txt", "scope": "download", "exp": now - 5})),
		get("forged", sign("another secret that is long enough too", map[string]any{"url": "st-s/a.txt", "scope": "download", "exp": now + 60})),
		get("access token", service), get("garbage", "abc"), get("empty", ""),
		call{name: "no token", method: "GET", path: "/object/sign/st-s/a.txt"},
		call{name: "alg none", method: "GET", path: "/object/sign/st-s/a.txt?token=eyJhbGciOiJub25lIn0.eyJ1cmwiOiJzdC1zL2EudHh0IiwiZXhwIjo5OTk5OTk5OTk5fQ."},
		call{name: "upload url", method: "POST", path: "/object/upload/sign/st-s/up.txt", auth: service, save: map[string]string{"up": "url", "tok": "token"}},
		call{name: "upload url exists", method: "POST", path: "/object/upload/sign/st-s/a.txt", auth: service},
		call{name: "upload url upsert", method: "POST", path: "/object/upload/sign/st-s/a.txt", auth: service, head: map[string]string{"X-Upsert": "true"}, save: map[string]string{"ups": "url"}},
		call{name: "upload url anon", method: "POST", path: "/object/upload/sign/st-s/up.txt", auth: anon},
		call{name: "upload signed", method: "PUT", path: "{{up}}", body: "via url", head: map[string]string{"Content-Type": "text/plain"}},
		call{name: "upload signed twice", method: "PUT", path: "{{up}}", body: "via url", head: map[string]string{"Content-Type": "text/plain"}},
		call{name: "upload signed upsert", method: "PUT", path: "{{ups}}", body: "replaced", head: map[string]string{"Content-Type": "text/plain"}},
		call{name: "upload signed other", method: "PUT", path: "/object/upload/sign/st-s/other.txt?token={{tok}}", body: "x", head: map[string]string{"Content-Type": "text/plain"}},
		call{name: "upload with download token", method: "PUT", path: "/object/upload/sign/st-s/a.txt?token=" + claims(map[string]any{"url": "st-s/a.txt", "scope": "download"}), body: "x", head: map[string]string{"Content-Type": "text/plain"}},
		call{name: "download with upload token", method: "GET", path: "/object/sign/st-s/up.txt?token={{tok}}"},
		call{method: "GET", path: "/object/st-s/up.txt", auth: service}, call{method: "GET", path: "/object/st-s/a.txt", auth: service, name: "after signed upsert"},
	)
}

func TestRLS(t *testing.T) {
	setup(t)
	psql(t, `
CREATE POLICY st_own ON storage.objects FOR ALL TO authenticated USING (bucket_id='st-rls' AND owner_id=auth.uid()::text)
  WITH CHECK (bucket_id='st-rls' AND (storage.foldername(name))[1]=auth.uid()::text);
CREATE POLICY st_read ON storage.objects FOR SELECT TO anon USING (bucket_id='st-rls' AND (storage.foldername(name))[1]='open');
CREATE POLICY st_small ON storage.objects FOR INSERT TO anon WITH CHECK (bucket_id='st-rls' AND name LIKE 'drop/%'
  AND (metadata->>'contentLength')::int < 20 AND metadata->>'mimetype'='text/plain');
CREATE POLICY st_op ON storage.objects FOR SELECT TO anon USING (bucket_id='st-rls' AND name LIKE 'op/%' AND storage.operation()='storage.object.list');
CREATE POLICY st_buckets ON storage.buckets FOR SELECT TO authenticated USING (id='st-rls');`)
	a := aliceID
	run(t, bucket("st-rls", ``),
		upload("st-rls/"+a+"/mine.txt", alice, "mine", nil), upload("st-rls/other/x.txt", alice, "x", nil),
		upload("st-rls/"+a+"/theirs.txt", bob, "x", nil), upload("st-rls/"+a+"/mine.txt", bob, "x", map[string]string{"X-Upsert": "true"}),
		upload("st-rls/"+a+"/mine.txt", alice, "changed", map[string]string{"X-Upsert": "true"}),
		upload("st-rls/open/o.txt", service, "open", nil), upload("st-rls/op/l.txt", service, "op", nil),
		upload("st-rls/drop/ok.txt", anon, "small", nil), upload("st-rls/drop/big.txt", anon, strings.Repeat("x", 30), nil),
		upload("st-rls/drop/type.txt", anon, "x", map[string]string{"Content-Type": "text/html"}), upload("st-rls/"+a+"/anon.txt", anon, "x", nil),
		call{name: "alice reads", method: "GET", path: "/object/st-rls/" + a + "/mine.txt", auth: alice},
		call{name: "bob reads", method: "GET", path: "/object/st-rls/" + a + "/mine.txt", auth: bob},
		call{name: "anon reads open", method: "GET", path: "/object/st-rls/open/o.txt", auth: anon},
		call{name: "nobody reads open", method: "GET", path: "/object/st-rls/open/o.txt"},
		call{name: "anon reads mine", method: "GET", path: "/object/st-rls/" + a + "/mine.txt", auth: anon},
		call{name: "anon lists op", method: "POST", path: "/object/list/st-rls", auth: anon, body: `{"prefix":"op"}`},
		call{name: "anon reads op", method: "GET", path: "/object/st-rls/op/l.txt", auth: anon},
		call{name: "alice lists", method: "POST", path: "/object/list/st-rls", auth: alice, body: `{"prefix":""}`},
		call{name: "bob lists", method: "POST", path: "/object/list/st-rls", auth: bob, body: `{"prefix":""}`},
		call{name: "alice sees bucket", method: "GET", path: "/bucket/st-rls", auth: alice},
		call{name: "bob signs", method: "POST", path: "/object/sign/st-rls/" + a + "/mine.txt", auth: bob, body: `{"expiresIn":60}`},
		call{name: "alice signs", method: "POST", path: "/object/sign/st-rls/" + a + "/mine.txt", auth: alice, body: `{"expiresIn":60}`},
		call{name: "alice upload url", method: "POST", path: "/object/upload/sign/st-rls/" + a + "/s.txt", auth: alice, save: map[string]string{"up": "url"}},
		call{name: "alice upload url elsewhere", method: "POST", path: "/object/upload/sign/st-rls/z/s.txt", auth: alice},
		call{name: "alice uploads signed", method: "PUT", path: "{{up}}", body: "s", head: map[string]string{"Content-Type": "text/plain"}},
		call{name: "alice owns signed upload", method: "GET", path: "/object/st-rls/" + a + "/s.txt", auth: alice},
		call{name: "alice copies out", method: "POST", path: "/object/copy", auth: alice, body: `{"bucketId":"st-rls","sourceKey":"` + a + `/mine.txt","destinationKey":"open/stolen.txt"}`},
		call{name: "alice copies", method: "POST", path: "/object/copy", auth: alice, body: `{"bucketId":"st-rls","sourceKey":"` + a + `/mine.txt","destinationKey":"` + a + `/copy.txt"}`},
		call{name: "alice moves out", method: "POST", path: "/object/move", auth: alice, body: `{"bucketId":"st-rls","sourceKey":"` + a + `/mine.txt","destinationKey":"open/stolen.txt"}`},
		call{name: "bob moves", method: "POST", path: "/object/move", auth: bob, body: `{"bucketId":"st-rls","sourceKey":"` + a + `/mine.txt","destinationKey":"x"}`},
		call{name: "bob deletes", method: "DELETE", path: "/object/st-rls/" + a + "/mine.txt", auth: bob},
		call{name: "bob deletes many", method: "DELETE", path: "/object/st-rls", auth: bob, body: `{"prefixes":["` + a + `/mine.txt"]}`},
		call{name: "alice deletes", method: "DELETE", path: "/object/st-rls/" + a + "/mine.txt", auth: alice},
		call{name: "service lists all", method: "POST", path: "/object/list-v2/st-rls", auth: service, body: `{}`},
	)
}
