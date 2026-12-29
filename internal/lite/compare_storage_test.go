package lite

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
)

const storagePolicies = `
create policy lt_read on storage.objects for select to authenticated using (bucket_id = 'lt-own' and (storage.foldername(name))[1] = (select auth.uid()::text));
create policy lt_write on storage.objects for insert to authenticated with check (bucket_id = 'lt-own' and (storage.foldername(name))[1] = (select auth.uid()::text));
create policy lt_change on storage.objects for update to authenticated using (bucket_id = 'lt-own' and (storage.foldername(name))[1] = (select auth.uid()::text));
create policy lt_remove on storage.objects for delete to authenticated using (bucket_id = 'lt-own' and (storage.foldername(name))[1] = (select auth.uid()::text) and storage.extension(name) <> 'keep');
create policy lt_drop on storage.objects for insert to anon with check (bucket_id = 'lt-drop' and storage.extension(name) = 'txt');
create policy lt_blind on storage.objects for insert to authenticated with check (bucket_id = 'lt-drop');
create policy lt_buckets on storage.buckets for select to authenticated using (id = 'lt-own');
`

const dropStoragePolicies = `
drop policy if exists lt_read on storage.objects;
drop policy if exists lt_write on storage.objects;
drop policy if exists lt_change on storage.objects;
drop policy if exists lt_remove on storage.objects;
drop policy if exists lt_drop on storage.objects;
drop policy if exists lt_blind on storage.objects;
drop policy if exists lt_buckets on storage.buckets;
`

var volatile = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[0-9a-f]{4}-[0-9a-f]{12}|\d{4}-\d\d-\d\dT[0-9:.]+Z|token=[\w.-]+|"token":"[\w.-]+"`)

// TestCompareStorage sends the same requests to both servers. Buckets and
// policies on the reference are called lt-* and lt_* and removed again.
func TestCompareStorage(t *testing.T) {
	ref, env := reference(t)
	f := start(t)
	refSQL := func(sql string) {
		t.Helper()
		if r := ref.do("POST", "/pg/query", ref.svc, map[string]string{"query": sql}); r.code != 200 {
			t.Fatalf("reference: %d %s", r.code, r.body)
		}
	}
	clean := func() {
		for _, b := range []string{"lt-own", "lt-pub", "lt-drop", "lt-new"} {
			for range 20 {
				if ref.do("GET", "/storage/v1/bucket/"+b, ref.svc, nil).code != 200 {
					break
				}
				ref.do("POST", "/storage/v1/bucket/"+b+"/empty", ref.svc, "{}")
				time.Sleep(100 * time.Millisecond)
				ref.do("DELETE", "/storage/v1/bucket/"+b, ref.svc, "{}")
			}
		}
		refSQL(dropStoragePolicies)
	}
	clean()
	t.Cleanup(clean)
	refSQL(storagePolicies)
	f.exec(storagePolicies)
	const ann, bob = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	user := func(key, id string) string {
		return sign(gojwt.MapClaims{"sub": id, "role": "authenticated", "aud": "authenticated", "exp": time.Now().Add(time.Hour).Unix()}, key)
	}
	who := map[string][2]string{"anon": {"", ""}, "svc": {f.svc, ref.svc}, "ann": {user(secret, ann), user(env["JWT_SECRET"], ann)}, "bob": {user(secret, bob), user(env["JWT_SECRET"], bob)}}
	n, bad := 0, 0
	for _, line := range strings.Split(strings.NewReplacer("$ann", ann, "$bob", bob).Replace(storageRequests), "\n") {
		if line = strings.TrimSpace(line); line == "" || line[0] == '#' {
			continue
		}
		known := line[0] == '~'
		req, h, _ := strings.Cut(strings.TrimPrefix(line, "~"), " | ")
		p := strings.SplitN(req, " ", 4)
		var headers []string
		for _, x := range strings.Split(h, "; ") {
			if k, v, ok := strings.Cut(x, ": "); ok {
				headers = append(headers, k, v)
			}
		}
		var body any
		if len(p) == 4 {
			body = p[3]
		}
		n++
		x := f.do(p[1], "/storage/v1/"+p[2], who[p[0]][0], body, headers...)
		y := ref.do(p[1], "/storage/v1/"+p[2], who[p[0]][1], body, headers...)
		if strings.Contains(p[2], "/empty") {
			time.Sleep(700 * time.Millisecond)
		}
		// The reference may run on a volume that cannot hold files. Its rows are
		// then copied from this server, so that the rest can be compared.
		if known || y.code == 500 && strings.Contains(y.body, "extended attributes") {
			known = known || x.code == 200
			refSQL(mirror(f))
		}
		x.body, y.body = volatile.ReplaceAllString(x.body, "*"), volatile.ReplaceAllString(y.body, "*")
		same := x.body == y.body
		if x.json() != nil {
			same = differ(x, y) == ""
		}
		if !known && (x.code != y.code || !same) {
			bad++
			t.Errorf("%s\n   lite     %d %s\n   official %d %s", line, x.code, x.body, y.code, y.body)
		}
	}
	t.Logf("%d requests, %d differ", n, bad)
}

// mirror writes the rows of all objects as SQL for the reference.
func mirror(f *fixture) string {
	_, rows, err := f.s.Query(context.Background(), `select json_array(id, bucket_id, name, owner_id, version, metadata, user_metadata, created_at, updated_at) from "storage.objects"`)
	if err != nil {
		f.Fatal(err)
	}
	q := `set local storage.allow_delete_query = 'true'; delete from storage.objects where bucket_id like 'lt-%';`
	for _, r := range rows {
		q += `insert into storage.objects (id, bucket_id, name, owner_id, version, metadata, user_metadata, created_at, updated_at)
 select (j->>0)::uuid, j->>1, j->>2, j->>3, j->>4, (j->>5)::jsonb, (j->>6)::jsonb, (j->>7)::timestamptz, (j->>8)::timestamptz from (select '` +
			strings.ReplaceAll(fmt.Sprint(r[0]), "'", "''") + `'::jsonb j) x;`
	}
	return "begin;" + q + "commit;"
}

const storageRequests = `
svc POST bucket {"name":"lt-own","id":"lt-own"}
svc POST bucket {"name":"lt-own","id":"lt-own"}
svc POST bucket {"name":"lt-pub","public":true,"file_size_limit":"1KB","allowed_mime_types":["text/*","image/png"]}
svc POST bucket {"name":"lt-drop","file_size_limit":100}
svc POST bucket {"name":"bad/name"}
ann POST bucket {"name":"lt-new"}
anon POST bucket {"name":"lt-new"}
svc GET bucket/lt-pub
svc GET bucket/lt-nope
ann GET bucket
ann GET bucket/lt-pub
anon GET bucket
svc GET bucket?search=LT-O&sortColumn=name&sortOrder=desc&limit=1
svc PUT bucket/lt-drop {"public":false,"file_size_limit":50}
ann PUT bucket/lt-own {"public":true}
svc PUT bucket/lt-nope {"public":true}
svc PUT bucket/lt-drop {}
ann POST object/lt-own/$ann/a.txt hello | Content-Type: text/plain
ann POST object/lt-own/$ann/a.txt again | Content-Type: text/plain
ann POST object/lt-own/$ann/a.txt again | Content-Type: text/plain; X-Upsert: true
ann PUT object/lt-own/$ann/a.txt third | Content-Type: text/plain; Cache-Control: max-age=60
ann PUT object/lt-own/$ann/new.txt third | Content-Type: text/plain
ann POST object/lt-own/$bob/a.txt evil | Content-Type: text/plain
ann POST object/lt-own/$bob/a.txt evil | Content-Type: text/plain; X-Upsert: true
ann POST object/lt-own/a.txt evil | Content-Type: text/plain
ann POST object/lt-nope/a.txt evil | Content-Type: text/plain
anon POST object/lt-own/$ann/b.txt evil | Content-Type: text/plain
bob POST object/lt-own/$bob/b.txt bobs | Content-Type: text/plain
bob POST object/lt-own/$ann/a.txt evil | Content-Type: text/plain; X-Upsert: true
bob GET object/lt-own/$ann/a.txt
bob GET object/authenticated/lt-own/$ann/a.txt
bob GET object/info/lt-own/$ann/a.txt
bob GET object/info/lt-own/$ann/none.txt
anon GET object/lt-own/$ann/a.txt
~ann GET object/lt-own/$ann/a.txt
ann GET object/info/lt-own/$ann/a.txt
~ann GET object/lt-own/$ann/a.txt?download=x.txt
~ann GET object/lt-own/$ann/a.txt - | Range: bytes=1-2
ann GET object/public/lt-own/$ann/a.txt
anon POST object/lt-drop/x.txt drop | Content-Type: text/plain
anon POST object/lt-drop/x.txt drop | Content-Type: text/plain
anon POST object/lt-drop/x.txt drop | Content-Type: text/plain; X-Upsert: true
anon POST object/lt-drop/x.exe drop | Content-Type: text/plain
ann POST object/lt-drop/blind.txt drop | Content-Type: text/plain
ann POST object/lt-drop/blind.txt drop | Content-Type: text/plain; X-Upsert: true
ann POST object/lt-drop/long.txt 123456789012345678901234567890123456789012345678901234567890 | Content-Type: text/plain
svc POST object/lt-pub/pic/a.txt public | Content-Type: text/plain; X-Metadata: eyJhIjoxfQ==
svc POST object/lt-pub/pic/B.txt public | Content-Type: text/plain
svc POST object/lt-pub/pic/deep/c.txt public | Content-Type: text/plain
svc POST object/lt-pub/pic/deep/er/d.txt public | Content-Type: text/plain
svc POST object/lt-pub/pic!.txt public | Content-Type: text/plain
svc POST object/lt-pub/Z.txt public | Content-Type: text/plain
svc POST object/lt-pub/top.txt public | Content-Type: text/plain
svc POST object/lt-pub/top.zip public | Content-Type: application/zip
~svc POST object/lt-pub/bad%00name public | Content-Type: text/plain
~anon GET object/public/lt-pub/top.txt
~anon GET object/lt-pub/top.txt
anon GET object/public/lt-pub/none.txt
anon GET object/info/public/lt-pub/pic/a.txt
anon GET object/public/lt-nope/none.txt
svc POST object/list/lt-pub {"prefix":""}
svc POST object/list/lt-pub {"prefix":"","sortBy":{"column":"name","order":"desc"}}
svc POST object/list/lt-pub {"prefix":"","sortBy":{"column":"created_at","order":"desc"}}
svc POST object/list/lt-pub {"prefix":"","sortBy":{"column":"updated_at","order":"asc"},"limit":3,"offset":1}
svc POST object/list/lt-pub {"prefix":"","limit":2,"offset":1}
svc POST object/list/lt-pub {"prefix":"pic"}
svc POST object/list/lt-pub {"prefix":"pic/","search":"a"}
svc POST object/list/lt-pub {"prefix":"pic/","search":"b"}
svc POST object/list/lt-pub {"prefix":"pic","search":"deep/e"}
svc POST object/list/lt-pub {"prefix":"pic","search":"d","sortBy":{"column":"created_at","order":"asc"}}
svc POST object/list/lt-pub {"prefix":"PIC"}
svc POST object/list/lt-pub {"prefix":"p%"}
svc POST object/list/lt-pub {"prefix":"pic/a.txt","exactMatch":true}
svc POST object/list/lt-pub {"prefix":"","sortBy":{"column":"name; drop table x"}}
svc POST object/list/lt-nope {"prefix":""}
ann POST object/list/lt-own {"prefix":""}
ann POST object/list/lt-own {"prefix":"$ann"}
ann POST object/list/lt-own {"prefix":"$bob"}
ann POST object/list/lt-pub {"prefix":""}
anon POST object/list/lt-own {"prefix":""}
ann POST object/list-v2/lt-own {}
svc POST object/list-v2/lt-pub {}
svc POST object/list-v2/lt-pub {"with_delimiter":true}
svc POST object/list-v2/lt-pub {"with_delimiter":true,"prefix":"pic/"}
svc POST object/list-v2/lt-pub {"with_delimiter":true,"prefix":"pic"}
svc POST object/list-v2/lt-pub {"with_delimiter":true,"limit":2}
svc POST object/list-v2/lt-pub {"with_delimiter":true,"cursor":"bDpwaWMv"}
svc POST object/list-v2/lt-pub {"with_delimiter":true,"sortBy":{"column":"name","order":"desc"},"cursor":"bDpwaWMvCm86ZGVzYw=="}
svc POST object/list-v2/lt-pub {"with_delimiter":true,"sortBy":{"column":"created_at","order":"desc"}}
svc POST object/list-v2/lt-pub {"prefix":"pic/a.txt","exactMatch":true}
ann POST object/sign/lt-own/$ann/a.txt {"expiresIn":60}
ann POST object/sign/lt-own/$bob/b.txt {"expiresIn":60}
ann POST object/sign/lt-own {"expiresIn":60,"paths":["$ann/a.txt","$bob/b.txt","none"]}
ann POST object/upload/sign/lt-own/$ann/s.txt {}
ann POST object/upload/sign/lt-own/$bob/s.txt {}
ann POST object/upload/sign/lt-own/$ann/a.txt {}
~ann POST object/copy {"bucketId":"lt-own","sourceKey":"$ann/a.txt","destinationKey":"$ann/copy.txt"}
~ann POST object/copy {"bucketId":"lt-own","sourceKey":"$ann/a.txt","destinationKey":"$ann/copy.txt"}
ann POST object/copy {"bucketId":"lt-own","sourceKey":"$ann/a.txt","destinationKey":"$bob/copy.txt"}
ann POST object/copy {"bucketId":"lt-own","sourceKey":"$bob/b.txt","destinationKey":"$ann/stolen.txt"}
ann POST object/copy {"bucketId":"lt-own","sourceKey":"$ann/a.txt","destinationBucket":"lt-nope","destinationKey":"$ann/x.txt"}
~ann POST object/move {"bucketId":"lt-own","sourceKey":"$ann/copy.txt","destinationKey":"$ann/moved.txt"}
~ann POST object/move {"bucketId":"lt-own","sourceKey":"$ann/copy.txt","destinationKey":"$ann/moved.txt"}
ann POST object/move {"bucketId":"lt-own","sourceKey":"$ann/a.txt","destinationKey":"$ann/moved.txt"}
ann POST object/move {"bucketId":"lt-own","sourceKey":"$ann/a.txt","destinationKey":"$bob/a.txt"}
ann POST object/move {"bucketId":"lt-own","sourceKey":"$ann/a.txt","destinationKey":"$bob/b.txt"}
ann POST object/move {"bucketId":"lt-own","sourceKey":"$bob/b.txt","destinationKey":"$ann/b.txt"}
ann POST object/move {"bucketId":"lt-own","sourceKey":"$ann/a.txt","destinationBucket":"lt-drop","destinationKey":"$ann/a.txt"}
svc POST object/lt-own/$ann/x.keep kept | Content-Type: text/plain
ann DELETE object/lt-own/$ann/x.keep
ann DELETE object/lt-own/$bob/b.txt
ann DELETE object/lt-own/$ann/none
ann DELETE object/lt-own {"prefixes":["$ann/x.keep","$ann/moved.txt","$bob/b.txt","none"]}
ann DELETE object/lt-own/$ann/a.txt
ann DELETE object/lt-own/$ann/a.txt
anon DELETE object/lt-own {"prefixes":["$ann/x.keep"]}
svc DELETE bucket/lt-own
ann DELETE bucket/lt-own
ann POST bucket/lt-own/empty {}
svc POST bucket/lt-own/empty {}
svc POST object/list/lt-own {"prefix":""}
ann DELETE bucket/lt-own {}
svc DELETE bucket/lt-own {}
svc DELETE bucket/lt-own {}
~svc GET object/lt-pub/../lt-drop/x.txt
svc GET nope
`
