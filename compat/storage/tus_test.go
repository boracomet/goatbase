//go:build compat

package storage

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// tusMeta builds Upload-Metadata from key, value pairs.
func tusMeta(kv ...string) string {
	var out []string
	for i := 0; i < len(kv); i += 2 {
		out = append(out, kv[i]+" "+base64.StdEncoding.EncodeToString([]byte(kv[i+1])))
	}
	return strings.Join(out, ",")
}

func tus(name, method, path, auth, content string, kv ...string) call {
	h := map[string]string{"Tus-Resumable": "1.0.0"}
	if method == "PATCH" || content != "" {
		h["Content-Type"] = "application/offset+octet-stream"
	}
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1] == "-" {
			delete(h, kv[i])
			continue
		}
		h[kv[i]] = kv[i+1]
	}
	return call{name: name, method: method, path: path, auth: auth, body: content, head: h, skip: []string{"Upload-Expires"}}
}

func (c call) keep(v, from string) call { c.save = map[string]string{v: from}; return c }

const res = "/upload/resumable"

func TestTUS(t *testing.T) {
	setup(t)
	meta := func(key string, more ...string) string {
		return tusMeta(append([]string{"bucketName", "st-tus", "objectName", key}, more...)...)
	}
	full := meta("a.txt", "contentType", "text/plain", "cacheControl", "3600", "metadata", `{"color":"red"}`)
	run(t,
		bucket("st-tus", ``),
		bucket("st-lim", `,"file_size_limit":10,"allowed_mime_types":["text/plain"]`),
		tus("options", "OPTIONS", res, "", "", "Tus-Resumable", "-"),
		tus("create", "POST", res, service, "", "Upload-Length", "11", "Upload-Metadata", full).keep("u", "Location"),
		tus("head new", "HEAD", "{{u}}", service, ""),
		tus("patch 1", "PATCH", "{{u}}", service, "hello ", "Upload-Offset", "0"),
		tus("head half", "HEAD", "{{u}}", service, ""),
		call{name: "not visible yet", method: "GET", path: "/object/st-tus/a.txt", auth: service},
		tus("wrong offset", "PATCH", "{{u}}", service, "world", "Upload-Offset", "3"),
		tus("no offset", "PATCH", "{{u}}", service, "world"),
		tus("wrong type", "PATCH", "{{u}}", service, "world", "Upload-Offset", "6", "Content-Type", "text/plain"),
		tus("too much", "PATCH", "{{u}}", service, "world and more", "Upload-Offset", "6"),
	)
	run(t,
		tus("create b", "POST", res, service, "", "Upload-Length", "11", "Upload-Metadata", full).keep("u", "Location"),
		tus("b 1", "PATCH", "{{u}}", service, "hello ", "Upload-Offset", "0"),
		tus("b 2", "PATCH", "{{u}}", service, "world", "Upload-Offset", "6"),
		tus("head done", "HEAD", "{{u}}", service, ""),
		tus("patch done", "PATCH", "{{u}}", service, "x", "Upload-Offset", "11"),
		tus("delete done", "DELETE", "{{u}}", service, ""),
		call{method: "GET", path: "/object/st-tus/a.txt", auth: service},
		call{method: "GET", path: "/object/info/st-tus/a.txt", auth: service},
		tus("exists", "POST", res, service, "", "Upload-Length", "2", "Upload-Metadata", full),
		tus("upsert", "POST", res, service, "", "Upload-Length", "2", "Upload-Metadata", full, "X-Upsert", "true").keep("u", "Location"),
		tus("upsert data", "PATCH", "{{u}}", service, "v2", "Upload-Offset", "0", "X-Upsert", "true"),
		call{name: "replaced", method: "GET", path: "/object/st-tus/a.txt", auth: service},
		tus("with upload", "POST", res, service, "hello", "Upload-Length", "11", "Upload-Metadata", meta("w.txt")).keep("u", "Location"),
		tus("with upload rest", "PATCH", "{{u}}", service, " world", "Upload-Offset", "5"),
		call{method: "GET", path: "/object/st-tus/w.txt", auth: service},
		tus("in one request", "POST", res, service, "hello", "Upload-Length", "5", "Upload-Metadata", meta("one.txt", "contentType", "text/html")),
		call{method: "GET", path: "/object/info/st-tus/one.txt", auth: service},
		tus("empty file", "POST", res, service, "", "Upload-Length", "0", "Upload-Metadata", meta("zero.txt")),
		call{method: "GET", path: "/object/info/st-tus/zero.txt", auth: service},
		tus("deferred", "POST", res, service, "", "Upload-Defer-Length", "1", "Upload-Metadata", meta("defer.txt")).keep("u", "Location"),
		tus("deferred head", "HEAD", "{{u}}", service, ""),
		tus("deferred 1", "PATCH", "{{u}}", service, "abc", "Upload-Offset", "0"),
		tus("deferred 2", "PATCH", "{{u}}", service, "def", "Upload-Offset", "3", "Upload-Length", "6"),
		call{method: "GET", path: "/object/st-tus/defer.txt", auth: service},
		tus("abandon", "POST", res, service, "", "Upload-Length", "9", "Upload-Metadata", meta("gone.txt")).keep("u", "Location"),
		tus("delete", "DELETE", "{{u}}", service, ""),
		tus("head deleted", "HEAD", "{{u}}", service, ""),
		tus("patch deleted", "PATCH", "{{u}}", service, "x", "Upload-Offset", "0"),
		tus("delete deleted", "DELETE", "{{u}}", service, ""),
	)
	run(t,
		tus("no length", "POST", res, service, "", "Upload-Metadata", full),
		tus("both lengths", "POST", res, service, "", "Upload-Length", "2", "Upload-Defer-Length", "1", "Upload-Metadata", meta("both.txt")),
		tus("bad length", "POST", res, service, "", "Upload-Length", "-1", "Upload-Metadata", full),
		tus("no metadata", "POST", res, service, "", "Upload-Length", "2"),
		tus("bad metadata", "POST", res, service, "", "Upload-Length", "2", "Upload-Metadata", "bucketName ***"),
		tus("no bucket name", "POST", res, service, "", "Upload-Length", "2", "Upload-Metadata", tusMeta("objectName", "x")),
		tus("no object name", "POST", res, service, "", "Upload-Length", "2", "Upload-Metadata", tusMeta("bucketName", "st-tus")),
		tus("no version", "POST", res, service, "", "Upload-Length", "2", "Upload-Metadata", full, "Tus-Resumable", "-"),
		tus("other version", "POST", res, service, "", "Upload-Length", "2", "Upload-Metadata", full, "Tus-Resumable", "0.2.0"),
		tus("concat", "POST", res, service, "", "Upload-Length", "2", "Upload-Concat", "partial", "Upload-Metadata", full),
		tus("missing bucket", "POST", res, service, "", "Upload-Length", "2", "Upload-Metadata", tusMeta("bucketName", "st-none", "objectName", "x")),
		tus("invalid key", "POST", res, service, "", "Upload-Length", "2", "Upload-Metadata", meta("bäd")),
		tus("traversal", "POST", res, service, "", "Upload-Length", "2", "Upload-Metadata", meta("../../x")),
		tus("huge", "POST", res, service, "", "Upload-Length", "99999999999999", "Upload-Metadata", meta("huge")),
		tus("over bucket limit", "POST", res, service, "", "Upload-Length", "11", "Upload-Metadata", tusMeta("bucketName", "st-lim", "objectName", "x", "contentType", "text/plain")),
		tus("wrong mime", "POST", res, service, "", "Upload-Length", "9", "Upload-Metadata", tusMeta("bucketName", "st-lim", "objectName", "x", "contentType", "image/png")),
		tus("right mime", "POST", res, service, "123456789", "Upload-Length", "9", "Upload-Metadata", tusMeta("bucketName", "st-lim", "objectName", "x", "contentType", "text/plain")),
		tus("deferred limit", "POST", res, service, "", "Upload-Defer-Length", "1", "Upload-Metadata", tusMeta("bucketName", "st-lim", "objectName", "d", "contentType", "text/plain")).keep("u", "Location"),
		tus("deferred too large", "PATCH", "{{u}}", service, "", "Upload-Offset", "0", "Upload-Length", "11"),
		tus("unknown id", "HEAD", res+"/"+base64.RawURLEncoding.EncodeToString([]byte("st-tus/x/11111111-1111-4111-8111-111111111111")), service, ""),
		tus("junk id", "HEAD", res+"/junk", service, ""),
		tus("id traversal", "HEAD", res+"/"+base64.RawURLEncoding.EncodeToString([]byte("st-tus/../../etc/passwd")), service, ""),
		tus("put", "PUT", res+"/junk", service, ""),
		tus("get", "GET", res+"/junk", service, ""),
		tus("no token", "POST", res, "", "", "Upload-Length", "2", "Upload-Metadata", full),
		tus("bad token", "POST", res, "abc", "", "Upload-Length", "2", "Upload-Metadata", full),
	)
}

func TestTUSRLS(t *testing.T) {
	setup(t)
	run(t, bucket("st-tus", ``))
	psql(t, `CREATE POLICY st_own ON storage.objects FOR ALL TO authenticated
 USING (bucket_id='st-tus' AND owner_id=auth.uid()::text) WITH CHECK (bucket_id='st-tus' AND owner_id=auth.uid()::text)`)
	meta := tusMeta("bucketName", "st-tus", "objectName", "alice.txt", "contentType", "text/plain")
	run(t,
		tus("anon", "POST", res, anon, "", "Upload-Length", "2", "Upload-Metadata", meta),
		tus("alice", "POST", res, alice, "", "Upload-Length", "5", "Upload-Metadata", meta).keep("u", "Location"),
		tus("anon patches", "PATCH", "{{u}}", anon, "12345", "Upload-Offset", "0"),
		tus("bob looks", "HEAD", "{{u}}", bob, ""),
		tus("alice patches", "PATCH", "{{u}}", alice, "12345", "Upload-Offset", "0"),
		call{name: "alice reads", method: "GET", path: "/object/st-tus/alice.txt", auth: alice},
		call{name: "bob reads", method: "GET", path: "/object/st-tus/alice.txt", auth: bob},
		tus("bob upserts", "POST", res, bob, "", "Upload-Length", "2", "Upload-Metadata", meta, "X-Upsert", "true"),
	)
}

func TestTUSSigned(t *testing.T) {
	setup(t)
	meta := tusMeta("bucketName", "st-tus", "objectName", "s.txt", "contentType", "text/plain")
	other := tusMeta("bucketName", "st-tus", "objectName", "other.txt")
	const at = res + "/sign"
	run(t,
		bucket("st-tus", ``),
		call{name: "sign", method: "POST", path: "/object/upload/sign/st-tus/s.txt", auth: service, save: map[string]string{"sig": "token"}},
		tus("no signature", "POST", at, "", "", "Upload-Length", "5", "Upload-Metadata", meta),
		tus("bad signature", "POST", at, "", "", "Upload-Length", "5", "Upload-Metadata", meta, "X-Signature", "abc"),
		tus("forged signature", "POST", at, "", "", "Upload-Length", "5", "Upload-Metadata", meta, "X-Signature",
			sign("not the secret, but long enough to be one", map[string]any{"url": "st-tus/s.txt", "exp": time.Now().Unix() + 60})),
		tus("other object", "POST", at, "", "", "Upload-Length", "5", "Upload-Metadata", other, "X-Signature", "{{sig}}"),
		tus("create", "POST", at, "", "", "Upload-Length", "5", "Upload-Metadata", meta, "X-Signature", "{{sig}}").keep("u", "Location"),
		tus("head", "HEAD", "{{u}}", "", "", "X-Signature", "{{sig}}"),
		tus("patch unsigned", "PATCH", "{{u}}", "", "12345", "Upload-Offset", "0"),
		tus("patch", "PATCH", "{{u}}", "", "12345", "Upload-Offset", "0", "X-Signature", "{{sig}}"),
		call{method: "GET", path: "/object/st-tus/s.txt", auth: service},
		tus("again", "POST", at, "", "", "Upload-Length", "5", "Upload-Metadata", meta, "X-Signature", "{{sig}}"),
	)
}

// TestTUSLarge sends 13 MB in the 6 MB chunks supabase-js uses, one of them
// cut off half way.
func TestTUSLarge(t *testing.T) {
	setup(t)
	const chunk = 6 << 20
	data := strings.Repeat("0123456789abcdef", 13<<16)
	run(t, bucket("st-tus", ``),
		tus("create", "POST", res, service, "", "Upload-Length", fmt.Sprint(len(data)), "Upload-Metadata", tusMeta("bucketName", "st-tus", "objectName", "big.bin")).keep("u", "Location"),
		tus("chunk 1", "PATCH", "{{u}}", service, data[:chunk], "Upload-Offset", "0"))
	for _, s := range []*side{ref, ours} {
		c := tus("", "PATCH", "{{u}}", service, "", "Upload-Offset", fmt.Sprint(chunk))
		c.do = func(_ *side, r *http.Request) {
			r.Body, r.ContentLength = io.NopCloser(io.MultiReader(strings.NewReader(data[chunk:chunk+1<<20]), errReader{})), chunk
		}
		_, _ = s.send(c)
		time.Sleep(300 * time.Millisecond)
		a, err := s.send(tus("", "HEAD", "{{u}}", service, "").keep("off", "Upload-Offset"))
		if err != nil || a.status != 200 {
			t.Fatalf("%s: %v %v", s.name, a, err)
		}
		var off int
		fmt.Sscan(s.vars["off"], &off)
		t.Logf("%s kept %d bytes of the broken chunk", s.name, off-chunk)
		for off < len(data) {
			a, err = s.send(tus("", "PATCH", "{{u}}", service, data[off:min(off+chunk, len(data))], "Upload-Offset", fmt.Sprint(off)).keep("off", "Upload-Offset"))
			if err != nil || a.status != 204 {
				t.Fatalf("%s: %v %v", s.name, a, err)
			}
			fmt.Sscan(s.vars["off"], &off)
		}
	}
	run(t, call{method: "GET", path: "/object/st-tus/big.bin", auth: service})
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, fmt.Errorf("cut off") }
