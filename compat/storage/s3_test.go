//go:build compat

package storage

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"
)

// signer signs requests with SigV4, optionally in a wrong way.
type signer struct {
	access, secret, token string
	region, service       string
	presign               int // seconds; 0 signs with a header
	at                    time.Duration
	unsigned              []string // headers left out of SignedHeaders
	chunked               string   // streaming algorithm
	chunk                 int
	spoil                 string // "signature", "chunk", "length", "end"
	payload               string
}

const emptySum = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func hm(k []byte, s string) []byte {
	m := hmac.New(sha256.New, k)
	m.Write([]byte(s))
	return m.Sum(nil)
}

func sum(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

func keys() signer {
	return signer{access: conf["S3_PROTOCOL_ACCESS_KEY_ID"], secret: conf["S3_PROTOCOL_ACCESS_KEY_SECRET"]}
}

// session signs as a user: tenant id, anon key and the user's token.
func session(jwt string) signer { return signer{access: "stub", secret: conf["ANON_KEY"], token: jwt} }

func enc(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }

func (g signer) scope(now time.Time) (day, scope string, key []byte) {
	if g.region == "" {
		g.region = "stub"
	}
	if g.service == "" {
		g.service = "s3"
	}
	day = now.Format("20060102")
	return day, day + "/" + g.region + "/" + g.service + "/aws4_request",
		hm(hm(hm(hm([]byte("AWS4"+g.secret), day), g.region), g.service), "aws4_request")
}

func (g signer) sign(s *side, r *http.Request) {
	now := time.Now().UTC().Add(g.at)
	date := now.Format("20060102T150405Z")
	_, scope, key := g.scope(now)
	body, _ := io.ReadAll(r.Body)
	payload := sum(string(body))
	if g.payload != "" {
		payload = g.payload
	}
	if g.chunked != "" {
		payload = g.chunked
		r.Header.Set("X-Amz-Decoded-Content-Length", fmt.Sprint(len(body)))
		if g.spoil == "length" {
			r.Header.Set("X-Amz-Decoded-Content-Length", fmt.Sprint(len(body)-1))
		}
		r.Header.Set("Content-Encoding", "aws-chunked")
	}
	q := r.URL.Query()
	if g.presign == 0 {
		r.Header.Set("X-Amz-Date", date)
		r.Header.Set("X-Amz-Content-Sha256", payload)
		if g.token != "" {
			r.Header.Set("X-Amz-Security-Token", g.token)
		}
	}
	names := []string{"host"}
	for k := range r.Header {
		k = strings.ToLower(k)
		if strings.HasPrefix(k, "x-amz-") || k == "content-type" || k == "content-md5" {
			names = append(names, k)
		}
	}
	for _, u := range g.unsigned {
		for i, n := range names {
			if n == u {
				names = append(names[:i], names[i+1:]...)
				break
			}
		}
	}
	sort.Strings(names)
	signed := strings.Join(names, ";")
	if g.presign != 0 {
		q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
		q.Set("X-Amz-Credential", g.access+"/"+scope)
		q.Set("X-Amz-Date", date)
		q.Set("X-Amz-Expires", fmt.Sprint(g.presign))
		q.Set("X-Amz-SignedHeaders", signed)
		if g.token != "" {
			q.Set("X-Amz-Security-Token", g.token)
		}
		payload = "UNSIGNED-PAYLOAD"
	}
	var lines, pairs []string
	for _, n := range names {
		v := r.Header.Get(n)
		if n == "host" {
			v = r.URL.Host
		}
		lines = append(lines, n+":"+v)
	}
	for k, v := range q {
		pairs = append(pairs, enc(k)+"="+enc(strings.Join(v, ",")))
	}
	sort.Strings(pairs)
	path := s.prefix + r.URL.EscapedPath()
	canonical := strings.Join([]string{r.Method, path, strings.Join(pairs, "&"), strings.Join(lines, "\n"), "", signed, payload}, "\n")
	sig := hex.EncodeToString(hm(key, "AWS4-HMAC-SHA256\n"+date+"\n"+scope+"\n"+sum(canonical)))
	if g.spoil == "signature" {
		sig = strings.Repeat("0", 64)
	}
	if g.presign != 0 {
		q.Set("X-Amz-Signature", sig)
		r.URL.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
	} else {
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+g.access+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
	}
	if g.chunked != "" {
		body = g.chunks(body, date, scope, sig, key)
	}
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	if len(body) == 0 {
		r.Body = http.NoBody
	}
}

func (g signer) chunks(body []byte, date, scope, prev string, key []byte) []byte {
	var b bytes.Buffer
	size := g.chunk
	if size == 0 {
		size = 64 << 10
	}
	hasSig, trailer := !strings.Contains(g.chunked, "UNSIGNED"), strings.HasSuffix(g.chunked, "TRAILER")
	for first := true; ; first = false {
		n := min(size, len(body))
		part := body[:n]
		body = body[n:]
		fmt.Fprintf(&b, "%x", n)
		if hasSig {
			prev = hex.EncodeToString(hm(key, "AWS4-HMAC-SHA256-PAYLOAD\n"+date+"\n"+scope+"\n"+prev+"\n"+emptySum+"\n"+sum(string(part))))
			if g.spoil == "chunk" && first {
				prev = strings.Repeat("a", 64)
			}
			b.WriteString(";chunk-signature=" + prev)
		}
		b.WriteString("\r\n")
		b.Write(part)
		if n == 0 {
			if trailer {
				b.WriteString("x-amz-checksum-crc32:AAAAAA==\r\n")
			}
			b.WriteString("\r\n")
			return b.Bytes()
		}
		b.WriteString("\r\n")
		if g.spoil == "end" {
			return b.Bytes()
		}
	}
}

func s3(g signer, method, path string, opts ...func(*call)) call {
	c := call{method: method, path: "/s3" + path, do: g.sign, head: map[string]string{}}
	for _, o := range opts {
		o(&c)
	}
	return c
}

func body(b string) func(*call) {
	return func(c *call) {
		if c.body = b; strings.HasPrefix(b, "<") {
			c.head["Content-Type"] = "application/xml"
		}
	}
}
func named(n string) func(*call) {
	return func(c *call) { c.name = n }
}
func hdr(k, v string) func(*call)       { return func(c *call) { c.head[k] = v } }
func saving(v, from string) func(*call) { return func(c *call) { c.save = map[string]string{v: from} } }
func noBody(c *call)                    { c.skipBody = true }

func TestS3Buckets(t *testing.T) {
	setup(t)
	k := keys()
	run(t,
		s3(k, "PUT", "/st-s3a"),
		s3(k, "PUT", "/st-s3a", named("create again")),
		s3(k, "PUT", "/st-s3p", hdr("X-Amz-Acl", "public-read")),
		s3(k, "PUT", "/st-s3b/", named("create with slash")),
		s3(k, "PUT", "/st%2Fbad"),
		call{method: "GET", path: "/bucket/st-s3p", auth: service},
		s3(k, "HEAD", "/st-s3a"),
		s3(k, "HEAD", "/st-none"),
		s3(k, "GET", "/?prefix=st-"),
		s3(k, "GET", "/?prefix=st-&max-buckets=1", saving("ct", "ContinuationToken")),
		s3(k, "GET", "/?prefix=st-&max-buckets=1&continuation-token={{ct}}", named("next buckets")),
		s3(k, "GET", "/?max-buckets=0"),
		s3(k, "GET", "/?max-buckets=x"),
		s3(k, "GET", "/?prefix=st-&bucket-region=mars"),
		s3(k, "GET", "/?prefix=st-&bucket-region=stub"),
		s3(k, "GET", "/?prefix=st-&continuation-token=!!"),
		s3(k, "GET", "/st-s3a?location"),
		s3(k, "GET", "/st-s3a?versioning"),
		s3(k, "GET", "/st-none?versioning"),
		s3(k, "PUT", "/st-s3a?versioning", body(`<VersioningConfiguration/>`)),
		s3(k, "PUT", "/st-s3a?versioning", body(`<VersioningConfiguration><Status>Nope</Status></VersioningConfiguration>`), named("bad versioning")),
		s3(k, "PUT", "/st-s3a?versioning", body(`<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`), named("versioning on")),
		s3(k, "GET", "/st-s3a?lifecycle"),
		s3(k, "DELETE", "/st-s3a?lifecycle"),
		s3(k, "PUT", "/st-s3a?acl"),
		s3(k, "PUT", "/st-s3a?uploads"),
		s3(k, "DELETE", "/st-s3a?policy"),
		s3(k, "PUT", "/st-s3a/x?tagging", body("<Tagging/>")),
		s3(k, "DELETE", "/st-s3a/x?tagging"),
		s3(k, "PATCH", "/st-s3a"),
		s3(k, "POST", "/"),
		s3(k, "PUT", "/st-s3a/f", body("x")),
		s3(k, "DELETE", "/st-s3a", named("delete full bucket")),
		s3(k, "DELETE", "/st-s3b"),
		s3(k, "DELETE", "/st-none"),
	)
}

func TestS3Auth(t *testing.T) {
	setup(t)
	k := keys()
	with := func(f func(*signer)) signer { g := keys(); f(&g); return g }
	run(t,
		bucket("st-s3", ``),
		s3(k, "PUT", "/st-s3/a.txt", body("hello"), hdr("Content-Type", "text/plain")),
		call{name: "no signature", method: "GET", path: "/s3/st-s3"},
		call{name: "bearer only", method: "GET", path: "/s3/st-s3", auth: service},
		s3(with(func(g *signer) { g.access = "nobody" }), "GET", "/st-s3", named("wrong access key")),
		s3(with(func(g *signer) { g.secret = "guess" }), "GET", "/st-s3", named("wrong secret")),
		s3(with(func(g *signer) { g.spoil = "signature" }), "GET", "/st-s3", named("forged signature")),
		s3(with(func(g *signer) { g.service = "ec2" }), "GET", "/st-s3", named("wrong service")),
		s3(with(func(g *signer) { g.region = "us-east-1" }), "GET", "/st-s3", named("us-east-1")),
		s3(with(func(g *signer) { g.region = "auto" }), "GET", "/st-s3", named("auto region")),
		s3(with(func(g *signer) { g.region = "mars" }), "GET", "/st-s3", named("other region")),
		s3(with(func(g *signer) { g.at = -time.Hour }), "GET", "/st-s3", named("too old")),
		s3(with(func(g *signer) { g.at = time.Hour }), "GET", "/st-s3", named("too new")),
		s3(with(func(g *signer) { g.payload = "UNSIGNED-PAYLOAD" }), "PUT", "/st-s3/u.txt", body("unsigned"), named("unsigned payload")),
		s3(with(func(g *signer) { g.unsigned = []string{"x-amz-meta-color"} }), "PUT", "/st-s3/u.txt", body("x"), hdr("X-Amz-Meta-Color", "red"), named("unsigned meta header")),
		s3(with(func(g *signer) { g.unsigned = []string{"x-amz-copy-source"} }), "PUT", "/st-s3/u2.txt", hdr("X-Amz-Copy-Source", "/st-s3/a.txt"), named("unsigned copy source")),
		s3(with(func(g *signer) { g.presign = 60 }), "GET", "/st-s3/a.txt", named("presigned get")),
		s3(with(func(g *signer) { g.presign = 60 }), "HEAD", "/st-s3/a.txt", named("presigned head")),
		s3(with(func(g *signer) { g.presign = 60 }), "PUT", "/st-s3/p.txt", body("presigned"), named("presigned put")),
		s3(with(func(g *signer) { g.presign = 60 }), "PUT", "/st-s3/p2.txt?x-amz-meta-color=blue", body("presigned"), named("presigned put with meta")),
		s3(k, "HEAD", "/st-s3/p2.txt"),
		s3(with(func(g *signer) { g.presign = 60; g.spoil = "signature" }), "GET", "/st-s3/a.txt", named("presigned forged")),
		s3(with(func(g *signer) { g.presign = 60; g.at = -2 * time.Minute }), "GET", "/st-s3/a.txt", named("presigned expired")),
		s3(with(func(g *signer) { g.presign = 700000 }), "GET", "/st-s3/a.txt", named("presigned too long")),
		s3(session(service), "GET", "/st-s3/a.txt", named("session service")),
		s3(session(anon), "GET", "/st-s3/a.txt", named("session anon")),
		s3(session(sign("not the secret, but long enough to be one", map[string]any{"role": "service_role"})), "GET", "/st-s3/a.txt", named("session forged token")),
		s3(session(token(map[string]any{"role": "service_role"}, -time.Hour)), "GET", "/st-s3/a.txt", named("session expired token"), noBody),
	)
	psql(t, `CREATE POLICY st_own ON storage.objects FOR ALL TO authenticated USING (bucket_id='st-s3' AND owner_id=auth.uid()::text) WITH CHECK (bucket_id='st-s3' AND owner_id=auth.uid()::text)`)
	a, b := session(alice), session(bob)
	run(t,
		s3(a, "PUT", "/st-s3/alice.txt", body("mine")),
		s3(a, "GET", "/st-s3/alice.txt", named("alice reads")),
		s3(b, "GET", "/st-s3/alice.txt", named("bob reads")),
		s3(b, "PUT", "/st-s3/alice.txt", body("stolen"), named("bob overwrites")),
		s3(b, "DELETE", "/st-s3/alice.txt", named("bob deletes")),
		s3(b, "POST", "/st-s3?delete", body(`<Delete><Object><Key>alice.txt</Key></Object><Object><Key>none</Key></Object></Delete>`), named("bob deletes many")),
		s3(b, "PUT", "/st-s3/copy.txt", hdr("X-Amz-Copy-Source", "st-s3/alice.txt"), named("bob copies")),
		s3(a, "PUT", "/st-s3/copy.txt", hdr("X-Amz-Copy-Source", "st-s3/alice.txt"), named("alice copies")),
		s3(a, "GET", "/st-s3?list-type=2", named("alice lists")),
		s3(b, "GET", "/st-s3?list-type=2", named("bob lists")),
		s3(session(anon), "PUT", "/st-s3/anon.txt", body("x"), named("anon writes")),
		s3(session(anon), "POST", "/st-s3/anon.txt?uploads", named("anon starts multipart")),
		s3(a, "PUT", "/st-s3/new-bucket.txt?uploadId=nope&partNumber=1", body("x"), named("part of nothing")),
		s3(a, "PUT", "/st-user", named("alice creates bucket")),
		s3(a, "GET", "/", named("alice lists buckets")),
		s3(a, "HEAD", "/st-s3", named("alice heads bucket")),
	)
}

func TestS3Objects(t *testing.T) {
	setup(t)
	k := keys()
	run(t,
		bucket("st-s3", ``),
		bucket("st-lim", `,"file_size_limit":10,"allowed_mime_types":["text/plain"]`),
		s3(k, "PUT", "/st-s3/a.txt", body("hello world"), hdr("Content-Type", "text/plain"), hdr("Cache-Control", "max-age=5"), hdr("X-Amz-Meta-Color", "red")),
		s3(k, "PUT", "/st-s3/enc.txt", body("hello world"), hdr("Content-Encoding", "gzip")),
		s3(k, "PUT", "/st-s3/plain", body("no type"), hdr("Expires", "Wed, 21 Oct 2037 07:28:00 GMT")),
		s3(k, "PUT", "/st-s3/folder/", named("folder")),
		s3(k, "PUT", "/st-s3/empty.txt", named("empty object")),
		s3(k, "PUT", "/st-s3/dir/sp%20ace%20%26%20%C3%A4.txt", body("x"), named("invalid key")),
		s3(k, "PUT", "/st-s3/dir/sp%20ace%20%26%20b.txt", body("x"), named("odd key")),
		s3(k, "GET", "/st-s3/dir/sp%20ace%20%26%20b.txt", named("read odd key")),
		s3(k, "PUT", "/st-none/a.txt", body("x")),
		s3(k, "PUT", "/st-lim/a.txt", body("more than ten bytes"), hdr("Content-Type", "text/plain"), named("too large")),
		s3(k, "PUT", "/st-lim/a.txt", body("x"), hdr("Content-Type", "image/png"), named("wrong type")),
		s3(k, "PUT", "/st-s3/a.txt", body("again"), hdr("If-None-Match", "*"), named("create only")),
		s3(k, "PUT", "/st-s3/a.txt", body("again"), hdr("If-None-Match", `"x"`), named("create only wrong")),
		s3(k, "PUT", "/st-s3/new.txt", body("again"), hdr("If-None-Match", "*"), named("create only new")),
		s3(k, "HEAD", "/st-s3/a.txt", saving("etag", "ETag")),
		s3(k, "HEAD", "/st-s3/enc.txt"),
		s3(k, "HEAD", "/st-s3/plain"),
		s3(k, "HEAD", "/st-s3/none"),
		s3(k, "HEAD", "/st-none/none"),
		s3(k, "GET", "/st-s3/a.txt"),
		s3(k, "GET", "/st-s3/enc.txt"),
		s3(k, "GET", "/st-s3/empty.txt"),
		s3(k, "GET", "/st-s3/none"),
		s3(k, "GET", "/st-none/none"),
		s3(k, "GET", "/st-s3/a.txt?versionId=1"),
		s3(k, "GET", "/st-s3/a.txt?tagging"),
		s3(k, "GET", "/st-s3/none?tagging"),
		s3(k, "GET", "/st-s3/a.txt?attributes", hdr("X-Amz-Object-Attributes", "ETag,ObjectSize,StorageClass")),
		s3(k, "GET", "/st-s3/a.txt?attributes", hdr("X-Amz-Object-Attributes", "Magic"), named("bad attribute")),
		s3(k, "GET", "/st-s3/a.txt?attributes", named("no attributes")),
		s3(k, "GET", "/st-s3/a.txt?response-content-type=text%2Fhtml&response-content-disposition=attachment&response-cache-control=no-store&response-content-language=tr&response-content-encoding=br", named("response overrides")),
		s3(k, "GET", "/st-s3/a.txt?response-expires=Wed%2C%2021%20Oct%202037%2007%3A28%3A00%20GMT"),
		s3(k, "GET", "/st-s3/a.txt?response-expires=later"),
		s3(k, "GET", "/st-s3/a.txt", hdr("Range", "bytes=0-4"), named("range")),
		s3(k, "GET", "/st-s3/a.txt", hdr("Range", "bytes=-4"), named("suffix range")),
		s3(k, "GET", "/st-s3/a.txt", hdr("Range", "bytes=6-"), named("open range")),
		s3(k, "GET", "/st-s3/a.txt", hdr("Range", "bytes=99-"), named("range outside")),
		s3(k, "GET", "/st-s3/a.txt", hdr("Range", "lines=1-2"), named("range unit")),
		s3(k, "GET", "/st-s3/a.txt", hdr("Range", "bytes=0-1,3-4"), named("many ranges")),
		s3(k, "GET", "/st-s3/a.txt", hdr("If-None-Match", "{{etag}}"), named("not modified")),
		s3(k, "GET", "/st-s3/a.txt", hdr("If-Match", `"nope"`), named("if-match fails")),
		s3(k, "GET", "/st-s3/a.txt", hdr("If-Modified-Since", "Wed, 21 Oct 2037 07:28:00 GMT"), named("if-modified-since")),
		s3(k, "GET", "/st-s3/a.txt", hdr("Accept", "application/json"), named("accept json")),
	)
	run(t,
		s3(k, "PUT", "/st-s3/copy.txt", hdr("X-Amz-Copy-Source", "/st-s3/a.txt"), named("copy")),
		s3(k, "HEAD", "/st-s3/copy.txt"),
		s3(k, "PUT", "/st-s3/copy2.txt", hdr("X-Amz-Copy-Source", "st-s3%2Fa.txt"), hdr("X-Amz-Metadata-Directive", "REPLACE"), hdr("Content-Type", "text/css"), hdr("X-Amz-Meta-Color", "blue"), named("copy replace")),
		s3(k, "HEAD", "/st-s3/copy2.txt"),
		s3(k, "PUT", "/st-s3/c", hdr("X-Amz-Copy-Source", "/st-s3/a.txt"), hdr("X-Amz-Metadata-Directive", "MAYBE"), named("copy bad directive")),
		s3(k, "PUT", "/st-s3/c", hdr("X-Amz-Copy-Source", "/st-s3/none"), named("copy missing")),
		s3(k, "PUT", "/st-s3/c", hdr("X-Amz-Copy-Source", "/st-s3"), named("copy without key")),
		s3(k, "PUT", "/st-s3/c", hdr("X-Amz-Copy-Source", "/st-s3/a.txt?versionId=3"), named("copy version")),
		s3(k, "PUT", "/st-s3/c", hdr("X-Amz-Copy-Source", "/st-s3/a.txt"), hdr("X-Amz-Copy-Source-If-Match", `"nope"`), named("copy if-match fails")),
		s3(k, "PUT", "/st-s3/c", hdr("X-Amz-Copy-Source", "/st-s3/a.txt"), hdr("X-Amz-Copy-Source-If-None-Match", `{{etag}}`), named("copy if-none-match fails")),
		s3(k, "PUT", "/st-s3/c", hdr("X-Amz-Copy-Source", "/st-s3/a.txt"), hdr("X-Amz-Copy-Source-If-Match", `{{etag}}`), named("copy if-match")),
		s3(k, "DELETE", "/st-s3/c"),
		s3(k, "DELETE", "/st-s3/c", named("delete again")),
		s3(k, "DELETE", "/st-none/c"),
		s3(k, "DELETE", "/st-s3/a.txt?versionId=1"),
		s3(k, "POST", "/st-s3?delete", body(`<Delete><Object><Key>copy.txt</Key></Object><Object><Key>none</Key></Object></Delete>`)),
		s3(k, "POST", "/st-s3?delete", body(`<Delete><Quiet>true</Quiet><Object><Key>copy2.txt</Key></Object></Delete>`), named("quiet delete")),
		s3(k, "POST", "/st-s3?delete", body(`<Delete></Delete>`), named("delete nothing")),
		s3(k, "POST", "/st-s3?delete", body(`<Other/>`), named("delete other")),
		s3(k, "POST", "/st-s3?delete", body(`<Delete><Object`), named("delete broken xml"), noBody, func(c *call) { c.skip = []string{"Content-Length"} }),
		s3(k, "POST", "/st-none?delete", body(`<Delete><Object><Key>x</Key></Object></Delete>`)),
		s3(k, "PUT", "/st-s3/../st-lim/x", body("x"), named("traversal")),
		s3(k, "PUT", "/st-s3/%2e%2e/%2e%2e/x", body("x"), named("encoded traversal")),
		s3(k, "GET", "/st-s3/%2e%2e%2f%2e%2e%2f%2e%2e%2fetc%2fpasswd", named("encoded slashes")),
	)
}

func TestS3List(t *testing.T) {
	setup(t)
	k := keys()
	steps := []call{bucket("st-s3", ``)}
	for _, n := range []string{"a.txt", "b/1.txt", "b/2.txt", "b/c/3.txt", "d%20e.txt", "f-1.txt", "f-2.txt", "z.txt"} {
		steps = append(steps, s3(k, "PUT", "/st-s3/"+n, body("body of "+n)))
	}
	for _, v := range []string{"list-type=2&", ""} {
		for _, q := range []string{"", "delimiter=%2F", "prefix=b%2F", "prefix=b%2F&delimiter=%2F", "delimiter=-", "max-keys=3", "max-keys=3&delimiter=%2F", "max-keys=0",
			"max-keys=x", "max-keys=-1", "encoding-type=url", "encoding-type=base64", "prefix=nope", "delimiter=", "max-keys=5000"} {
			steps = append(steps, s3(k, "GET", "/st-s3?"+v+q))
		}
	}
	for _, q := range []string{"max-keys=2", "max-keys=2&delimiter=%2F", "max-keys=1&prefix=b%2F&delimiter=%2F", "max-keys=1&delimiter=-"} {
		steps = append(steps, s3(k, "GET", "/st-s3?list-type=2&"+q, named(q+" page 1"), saving("t", "NextContinuationToken")),
			s3(k, "GET", "/st-s3?list-type=2&"+q+"&continuation-token={{t}}", named(q+" page 2")))
	}
	steps = append(steps,
		s3(k, "GET", "/st-s3?list-type=2&start-after=b%2F1.txt"),
		s3(k, "GET", "/st-s3?list-type=2&start-after=b%2F1.txt&delimiter=%2F"),
		s3(k, "GET", "/st-s3?list-type=2&continuation-token=%21%21"),
		s3(k, "GET", "/st-s3?marker=b%2F2.txt"),
		s3(k, "GET", "/st-s3?max-keys=2&delimiter=%2F", named("v1 page 1"), saving("m", "NextMarker")),
		s3(k, "GET", "/st-s3?max-keys=2&delimiter=%2F&marker={{m}}", named("v1 page 2")),
		s3(k, "GET", "/st-s3?marker=b%2F2.txt&encoding-type=url&delimiter=%2F"),
		s3(k, "GET", "/st-none?list-type=2"),
		s3(k, "GET", "/st-none"),
	)
	run(t, steps...)
}

func TestS3Multipart(t *testing.T) {
	setup(t)
	k := keys()
	big := strings.Repeat("0123456789abcdef", 5<<16) // 5 MiB
	copyFrom := hdr("X-Amz-Copy-Source", "/st-s3/big.bin")
	run(t,
		bucket("st-s3", ``),
		bucket("st-lim", `,"file_size_limit":10,"allowed_mime_types":["text/plain"]`),
		s3(k, "POST", "/st-s3/big.bin?uploads", hdr("Content-Type", "text/x-big"), hdr("Cache-Control", "max-age=9"), hdr("X-Amz-Meta-Color", "red"), saving("id", "UploadId")),
		s3(k, "GET", "/st-s3/big.bin?uploadId={{id}}", named("no parts yet")),
		s3(k, "PUT", "/st-s3/big.bin?partNumber=1&uploadId={{id}}", body(big), named("part 1"), saving("e1", "Etag")),
		s3(k, "PUT", "/st-s3/big.bin?partNumber=2&uploadId={{id}}", body("tail"), named("part 2"), saving("e2", "Etag")),
		s3(k, "PUT", "/st-s3/big.bin?partNumber=0&uploadId={{id}}", body("x"), named("part 0")),
		s3(k, "PUT", "/st-s3/big.bin?partNumber=10001&uploadId={{id}}", body("x"), named("part 10001")),
		s3(k, "PUT", "/st-s3/other.bin?partNumber=1&uploadId={{id}}", body("x"), named("part of other key")),
		s3(k, "PUT", "/st-s3/big.bin?partNumber=1&uploadId=nope", body("x"), named("part of unknown upload")),
		s3(k, "GET", "/st-s3/big.bin?uploadId={{id}}", named("list parts")),
		s3(k, "GET", "/st-s3/big.bin?uploadId={{id}}&max-parts=1", named("list one part")),
		s3(k, "GET", "/st-s3/big.bin?uploadId={{id}}&max-parts=1&part-number-marker=1", named("list next part")),
		s3(k, "GET", "/st-s3/big.bin?uploadId={{id}}&max-parts=0", named("max-parts 0")),
		s3(k, "GET", "/st-s3/big.bin?uploadId=nope", named("list unknown upload")),
		s3(k, "GET", "/st-s3?uploads"),
		s3(k, "POST", "/st-s3/dir/x.bin?uploads", saving("id2", "UploadId")),
		s3(k, "GET", "/st-s3?uploads&delimiter=%2F"),
		s3(k, "GET", "/st-s3?uploads&prefix=dir"),
		s3(k, "GET", "/st-s3?uploads&max-uploads=1"),
		s3(k, "GET", "/st-s3?uploads&max-uploads=0"),
		s3(k, "GET", "/st-s3?uploads&key-marker=big.bin"),
		s3(k, "GET", "/st-none?uploads"),
		s3(k, "POST", "/st-s3/big.bin?uploadId={{id}}", body(`<CompleteMultipartUpload><Part><PartNumber>2</PartNumber><ETag>{{e2}}</ETag></Part><Part><PartNumber>1</PartNumber><ETag>{{e1}}</ETag></Part></CompleteMultipartUpload>`), named("wrong order")),
		s3(k, "POST", "/st-s3/big.bin?uploadId={{id}}", body(`<CompleteMultipartUpload><Part><ETag>x</ETag></Part></CompleteMultipartUpload>`), named("part without number")),
		s3(k, "POST", "/st-s3/big.bin?uploadId={{id}}", body(`<CompleteMultipartUpload><Part><PartNumber>7</PartNumber><ETag>x</ETag></Part></CompleteMultipartUpload>`), named("missing part")),
		s3(k, "POST", "/st-s3/big.bin?uploadId={{id}}", body(`<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>{{e1}}</ETag></Part><Part><PartNumber>2</PartNumber><ETag>{{e2}}</ETag></Part></CompleteMultipartUpload>`), named("complete")),
		s3(k, "POST", "/st-s3/big.bin?uploadId={{id}}", body(`<CompleteMultipartUpload/>`), named("complete again")),
		s3(k, "HEAD", "/st-s3/big.bin"),
		s3(k, "GET", "/st-s3/big.bin", hdr("Range", "bytes=5242878-5242885"), named("across parts")),
		s3(k, "GET", "/st-s3/big.bin", named("whole")),
		s3(k, "PUT", "/st-s3/dir/x.bin?partNumber=1&uploadId={{id2}}", copyFrom, hdr("X-Amz-Copy-Source-Range", "bytes=0-9"), named("part copy")),
		s3(k, "PUT", "/st-s3/dir/x.bin?partNumber=2&uploadId={{id2}}", copyFrom, hdr("X-Amz-Copy-Source-Range", "bytes=0-99999999"), named("part copy outside")),
		s3(k, "PUT", "/st-s3/dir/x.bin?partNumber=2&uploadId={{id2}}", copyFrom, hdr("X-Amz-Copy-Source-Range", "junk"), named("part copy junk")),
		s3(k, "PUT", "/st-s3/dir/x.bin?partNumber=2&uploadId={{id2}}", hdr("X-Amz-Copy-Source", "/st-s3/none"), named("part copy missing")),
		s3(k, "POST", "/st-s3/dir/x.bin?uploadId={{id2}}", named("complete without list")),
		s3(k, "GET", "/st-s3/dir/x.bin"),
		s3(k, "POST", "/st-s3/ab.bin?uploads", saving("id3", "UploadId")),
		s3(k, "DELETE", "/st-s3/other?uploadId={{id3}}", named("abort other key")),
		s3(k, "DELETE", "/st-s3/ab.bin?uploadId={{id3}}", named("abort")),
		s3(k, "DELETE", "/st-s3/ab.bin?uploadId={{id3}}", named("abort again")),
		s3(k, "POST", "/st-lim/a?uploads", hdr("Content-Type", "image/png"), named("wrong type")),
		s3(k, "POST", "/st-lim/a?uploads", hdr("Content-Type", "text/plain"), named("limited upload"), saving("id4", "UploadId")),
		s3(k, "PUT", "/st-lim/a?partNumber=1&uploadId={{id4}}", body("12345678"), named("limited part 1")),
		s3(k, "PUT", "/st-lim/a?partNumber=2&uploadId={{id4}}", body("12345678"), named("limited part 2")),
		s3(k, "POST", "/st-none/a?uploads"),
	)
}

func TestS3Streaming(t *testing.T) {
	setup(t)
	mode := func(alg, spoil string) signer {
		g := keys()
		g.chunked, g.spoil, g.chunk = alg, spoil, 10
		return g
	}
	const signed, trailer, unsigned = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER", "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	data := body("a body that needs several chunks to arrive")
	steps := []call{bucket("st-s3", ``)}
	for i, alg := range []string{signed, trailer, unsigned} {
		key := fmt.Sprintf("/st-s3/%d.txt", i)
		steps = append(steps, s3(mode(alg, ""), "PUT", key, data, named(alg)), s3(keys(), "GET", key), s3(keys(), "HEAD", key),
			s3(mode(alg, "chunk"), "PUT", key+"x", data, named(alg+" bad chunk")),
			s3(mode(alg, "length"), "PUT", key+"x", data, named(alg+" bad length")),
			s3(mode(alg, "end"), "PUT", key+"x", data, named(alg+" cut short")),
			s3(keys(), "GET", key+"x", named(alg+" leaves nothing")))
	}
	steps = append(steps,
		s3(mode(signed, ""), "PUT", "/st-s3/empty", named("empty stream")),
		s3(keys(), "POST", "/st-s3/mp?uploads", saving("id", "UploadId")),
		s3(mode(signed, ""), "PUT", "/st-s3/mp?partNumber=1&uploadId={{id}}", data, named("streamed part")),
		s3(keys(), "POST", "/st-s3/mp?uploadId={{id}}", named("complete streamed")),
		s3(keys(), "GET", "/st-s3/mp"),
	)
	run(t, steps...)
}

// post builds a browser upload with a signed policy.
func post(name string, policy string, fields map[string]string, file string, opts ...func(*call)) call {
	c := call{name: name, method: "POST", path: "/s3/st-s3", head: map[string]string{}}
	c.do = func(_ *side, r *http.Request) {
		g, now := keys(), time.Now().UTC()
		date := now.Format("20060102T150405Z")
		_, scope, key := g.scope(now)
		p := strings.NewReplacer("$DATE", date, "$CRED", g.access+"/"+scope, "$SOON", now.Add(time.Minute).Format("2006-01-02T15:04:05Z"),
			"$PAST", now.Add(-time.Minute).Format("2006-01-02T15:04:05Z")).Replace(policy)
		p = base64.StdEncoding.EncodeToString([]byte(p))
		list := [][2]string{{"X-Amz-Algorithm", "AWS4-HMAC-SHA256"}, {"X-Amz-Credential", g.access + "/" + scope}, {"X-Amz-Date", date},
			{"Policy", p}, {"X-Amz-Signature", hex.EncodeToString(hm(key, p))}}
		for _, k := range []string{"key", "content-type", "success_action_status", "x-amz-meta-color", "extra"} {
			if v, ok := fields[k]; ok {
				list = append(list, [2]string{k, v})
			}
		}
		if v := fields["signature"]; v != "" {
			list[4][1] = v
		}
		b, ct := form(list, "text/plain", file)
		b = strings.Replace(b, `name=""; filename`, `name="file"; filename`, 1)
		r.Header.Set("Content-Type", ct)
		r.Body, r.ContentLength = io.NopCloser(strings.NewReader(b)), int64(len(b))
	}
	for _, o := range opts {
		o(&c)
	}
	return c
}

func TestS3PostPolicy(t *testing.T) {
	setup(t)
	const pol = `{"expiration":"$SOON","conditions":[{"bucket":"st-s3"},["starts-with","$key","up/"],["content-length-range",2,10],["starts-with","$content-type","text/"],["starts-with","$success_action_status",""],["starts-with","$x-amz-meta-color",""]]}`
	f := func(kv ...string) map[string]string {
		m := map[string]string{"key": "up/a.txt", "content-type": "text/plain", "success_action_status": "", "x-amz-meta-color": "red"}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	run(t,
		bucket("st-s3", ``),
		post("post", pol, f(), "hello"),
		s3(keys(), "GET", "/st-s3/up/a.txt"),
		post("post 200", pol, f("success_action_status", "200"), "hello"),
		post("post 201", pol, f("success_action_status", "201"), "hello"),
		post("wrong key", pol, f("key", "down/a.txt"), "hello"),
		post("wrong type", pol, f("content-type", "image/png"), "hello"),
		post("too large", pol, f("key", "up/l"), "hello hello hello"),
		post("too small", pol, f("key", "up/s"), "h"),
		post("uncovered field", pol, f("extra", "1"), "hello"),
		post("forged", pol, f("signature", strings.Repeat("0", 64)), "hello"),
		post("expired", strings.Replace(pol, "$SOON", "$PAST", 1), f(), "hello"),
		post("no expiration", strings.Replace(pol, "expiration", "expires", 1), f(), "hello"),
		post("bucket not covered", strings.Replace(pol, `{"bucket":"st-s3"},`, "", 1), f(), "hello"),
		post("other bucket", strings.Replace(pol, `"st-s3"`, `"st-x"`, 1), f(), "hello"),
		post("odd condition", strings.Replace(pol, `{"bucket":"st-s3"}`, `["ends-with","$key","x"]`, 1), f(), "hello"),
		post("not json", "nope", f(), "hello"),
		s3(keys(), "GET", "/st-s3?list-type=2", named("what was stored")),
	)
}
