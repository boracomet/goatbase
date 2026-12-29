package lite

import (
	"bytes"
	"image"
	"image/png"
	"io/fs"
	"mime/multipart"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
)

const ownFolder = `
create policy "own files" on storage.objects for all to authenticated
 using (bucket_id = 'docs' and (storage.foldername(name))[1] = (select auth.uid())::text)
 with check (bucket_id = 'docs' and (storage.foldername(name))[1] = (select auth.uid())::text);
`

func (f *fixture) files() (n int) {
	filepath.WalkDir(f.dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(p, "/storage/") {
			n++
		}
		return nil
	})
	return
}

func TestStorage(t *testing.T) {
	f := start(t)
	a, b := f.account("ann@example.com"), f.account("bob@example.com")
	text := []string{"Content-Type", "text/plain"}
	f.fails("bucket by a user", f.do("POST", "/storage/v1/bucket", a.token, `{"name":"docs"}`), 400, "AccessDenied")
	f.want("bucket", f.do("POST", "/storage/v1/bucket", f.svc, `{"name":"docs"}`), 200, `{"name":"docs"}`)
	f.want("public bucket", f.do("POST", "/storage/v1/bucket", f.svc, `{"name":"pub","public":true,"allowed_mime_types":["image/png"],"file_size_limit":100000}`), 200, "")
	f.fails("no policy", f.do("POST", "/storage/v1/object/docs/"+a.id+"/a.txt", a.token, "x", text...), 400, "AccessDenied")
	f.exec(ownFolder)

	mine, theirs := "/storage/v1/object/docs/"+a.id+"/a.txt", "/storage/v1/object/docs/"+b.id+"/b.txt"
	f.want("upload", f.do("POST", mine, a.token, "one", text...), 200, "")
	f.fails("again", f.do("POST", mine, a.token, "two", text...), 400, "KeyAlreadyExists")
	f.want("upsert", f.do("POST", mine, a.token, "two", "Content-Type", "text/plain", "X-Upsert", "true"), 200, "")
	if n := f.files(); n != 1 {
		t.Errorf("%d files after an upsert, want 1", n)
	}
	f.want("bob's", f.do("POST", theirs, b.token, "bob", text...), 200, "")
	if r := f.do("GET", mine, a.token, nil); r.code != 200 || r.body != "two" || r.header.Get("Content-Type") != "text/plain" {
		t.Errorf("download: %d %s %v", r.code, r.body, r.header)
	}
	expired := sign(gojwt.MapClaims{"sub": a.id, "role": "authenticated", "exp": time.Now().Add(-time.Hour).Unix()}, secret)
	forged := sign(gojwt.MapClaims{"sub": a.id, "role": "service_role", "exp": time.Now().Add(time.Hour).Unix()}, "another-secret-of-more-than-32-characters")
	for name, tok := range map[string]string{"bob": b.token, "anon": "", "expired": expired, "forged": forged} {
		if r := f.do("GET", mine, tok, nil); r.code < 400 {
			t.Errorf("%s reads ann's file: %d %s", name, r.code, r.body)
		}
		if r := f.do("POST", mine, tok, "evil", "Content-Type", "text/plain", "X-Upsert", "true"); r.code < 400 {
			t.Errorf("%s overwrites ann's file", name)
		}
		if r := f.do("DELETE", mine, tok, nil); r.code < 400 {
			t.Errorf("%s deletes ann's file", name)
		}
		f.do("DELETE", "/storage/v1/object/docs", tok, `{"prefixes":["`+a.id+`/a.txt"]}`)
		f.do("POST", "/storage/v1/object/move", tok, `{"bucketId":"docs","sourceKey":"`+a.id+`/a.txt","destinationKey":"`+b.id+`/x.txt"}`)
		f.do("POST", "/storage/v1/object/copy", tok, `{"bucketId":"docs","sourceKey":"`+a.id+`/a.txt","destinationKey":"`+b.id+`/x.txt"}`)
		if r := f.do("POST", "/storage/v1/object/list/docs", tok, `{"prefix":"`+a.id+`"}`); r.code == 200 && r.body != "[]" {
			t.Errorf("%s lists ann's folder: %s", name, r.body)
		}
		if r := f.do("POST", "/storage/v1/object/sign/docs/"+a.id+"/a.txt", tok, `{"expiresIn":60}`); r.code < 400 {
			t.Errorf("%s signs ann's file", name)
		}
	}
	if r := f.do("GET", mine, a.token, nil); r.body != "two" {
		t.Errorf("ann's file changed: %d %s", r.code, r.body)
	}
	for _, key := range []string{"docs/" + b.id + "/../" + a.id + "/a.txt", "docs/" + a.id + "%2Fa.txt", "docs/..%2f..%2fgoatbase.db", "docs/' or 1=1 --"} {
		if r := f.do("GET", "/storage/v1/object/"+key, b.token, nil); r.code == 200 {
			t.Errorf("%s: %s", key, r.body)
		}
	}

	r := f.do("POST", "/storage/v1/object/sign/docs/"+a.id+"/a.txt", a.token, `{"expiresIn":60}`)
	signed := r.str("signedURL")
	if r := f.do("GET", "/storage/v1"+signed, "", nil); r.code != 200 || r.body != "two" {
		t.Errorf("signed: %d %s", r.code, r.body)
	}
	f.fails("signed for another file", f.do("GET", "/storage/v1"+strings.Replace(signed, "a.txt", "b.txt", 1), "", nil), 400, "InvalidSignature")
	f.want("copy", f.do("POST", "/storage/v1/object/copy", a.token, `{"bucketId":"docs","sourceKey":"`+a.id+`/a.txt","destinationKey":"`+a.id+`/c.txt"}`), 200, "")
	f.want("move", f.do("POST", "/storage/v1/object/move", a.token, `{"bucketId":"docs","sourceKey":"`+a.id+`/c.txt","destinationKey":"`+a.id+`/d/e.txt"}`), 200, "")
	if r := f.do("GET", "/storage/v1/object/docs/"+a.id+"/d/e.txt", a.token, nil); r.body != "two" {
		t.Errorf("moved: %d %s", r.code, r.body)
	}
	f.fails("move away", f.do("POST", "/storage/v1/object/move", a.token, `{"bucketId":"docs","sourceKey":"`+a.id+`/a.txt","destinationKey":"`+b.id+`/z.txt"}`), 400, "AccessDenied")
	r = f.do("POST", "/storage/v1/object/list/docs", a.token, `{"prefix":"`+a.id+`"}`)
	if r.str("0.name") != "a.txt" || r.str("1.name") != "d" || r.get("1.id") != nil || r.get("2") != nil {
		t.Errorf("list: %s", r.body)
	}

	r = f.do("POST", "/storage/v1/object/upload/sign/docs/"+a.id+"/up.txt", a.token, "{}")
	up := r.str("url")
	f.want("signed upload", f.do("PUT", "/storage/v1"+up, "", "signed", text...), 200, "")
	f.fails("signed upload elsewhere", f.do("PUT", "/storage/v1"+strings.Replace(up, "up.txt", "other.txt", 1), "", "signed", text...), 400, "InvalidSignature")
	f.fails("upload URL for bob's folder", f.do("POST", "/storage/v1/object/upload/sign/docs/"+b.id+"/up.txt", a.token, "{}"), 400, "AccessDenied")

	r = f.do("DELETE", "/storage/v1/object/docs", a.token, `{"prefixes":["`+a.id+`/a.txt","`+a.id+`/up.txt","`+a.id+`/d/e.txt","`+b.id+`/b.txt"]}`)
	if l, _ := r.json().([]any); len(l) != 3 {
		t.Errorf("remove: %d %s", r.code, r.body)
	}
	if n := f.files(); n != 1 {
		t.Errorf("%d files left, want bob's", n)
	}

	var pic, form bytes.Buffer
	png.Encode(&pic, image.NewGray(image.Rect(0, 0, 40, 20)))
	mw := multipart.NewWriter(&form)
	mw.WriteField("cacheControl", "3600")
	part, _ := mw.CreatePart(map[string][]string{"Content-Disposition": {`form-data; name=""; filename="p.png"`}, "Content-Type": {"image/png"}})
	part.Write(pic.Bytes())
	mw.Close()
	f.want("form", f.do("POST", "/storage/v1/object/pub/p.png", f.svc, form.Bytes(), "Content-Type", mw.FormDataContentType()), 200, "")
	r = f.do("GET", "/storage/v1/object/public/pub/p.png", "", nil)
	if r.code != 200 || r.body != pic.String() || r.header.Get("Cache-Control") != "max-age=3600" {
		t.Errorf("public: %d %v", r.code, r.header)
	}
	r = f.do("GET", "/storage/v1/render/image/public/pub/p.png?width=10&height=10&resize=fill", "", nil)
	if m, _, err := image.DecodeConfig(strings.NewReader(r.body)); err != nil || m.Width != 10 || m.Height != 10 {
		t.Errorf("transformed: %d %v %v", r.code, m, err)
	}
	f.fails("type", f.do("POST", "/storage/v1/object/pub/x.txt", f.svc, "x", text...), 400, "InvalidMimeType")
	f.fails("size", f.do("POST", "/storage/v1/object/pub/x.png", f.svc, make([]byte, 100001), "Content-Type", "image/png"), 400, "EntityTooLarge")
	f.fails("private through public", f.do("GET", "/storage/v1/object/public/docs/"+b.id+"/b.txt", "", nil), 400, "NoSuchBucket")

	f.fails("S3", f.do("GET", "/storage/v1/s3/docs", f.svc, nil), 501, "NotImplemented")
	f.fails("TUS", f.do("POST", "/storage/v1/upload/resumable", a.token, nil), 501, "NotImplemented")
	f.fails("bucket in use", f.do("DELETE", "/storage/v1/bucket/docs", f.svc, nil), 400, "ResourceNotEmpty")
	f.want("empty", f.do("POST", "/storage/v1/bucket/docs/empty", f.svc, nil), 200, "")
	for i := 0; f.files() > 1 && i < 100; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	f.want("drop", f.do("DELETE", "/storage/v1/bucket/docs", f.svc, nil), 200, "")
	if n := f.files(); n != 1 {
		t.Errorf("%d files left, want the picture", n)
	}
}

// The tables of Storage are not part of the REST API.
func TestStorageTables(t *testing.T) {
	f := start(t)
	for _, p := range []string{"objects", "storage.objects", "%22storage.objects%22", "buckets"} {
		if r := f.do("GET", "/rest/v1/"+p, f.svc, nil); r.code != 404 {
			t.Errorf("%s: %d %s", p, r.code, r.body)
		}
	}
	if r := f.do("GET", "/rest/v1/objects", f.svc, nil, "Accept-Profile", "storage"); r.code != 406 {
		t.Errorf("profile: %d %s", r.code, r.body)
	}
}
