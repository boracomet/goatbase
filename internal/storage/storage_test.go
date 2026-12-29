package storage

import (
	"context"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gobibase/internal/config"
)

func testBackend(t *testing.T) *fileBackend {
	t.Helper()
	b, err := newFileBackend(t.TempDir(), "stub")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFileBackend(t *testing.T) {
	b, ctx := testBackend(t), context.Background()
	c := content{"stub/b/dir/a.txt", "v1"}
	want := fileMeta{mime: "text/plain", cacheControl: "max-age=1", encoding: "br"}
	if _, err := b.put(ctx, c, strings.NewReader("hello"), want); err != nil {
		t.Fatal(err)
	}
	a, err := b.get(ctx, c, conditions{rng: "bytes=1-2"})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(a.body)
	a.body.Close()
	if string(got) != "el" || a.status != 206 || a.contentRange != "bytes 1-2/5" || a.etag != `"5d41402abc4b2a76b9719d911017c592"` {
		t.Fatalf("%q %+v", got, a)
	}
	if err := b.remove(ctx, []content{c}); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(filepath.Join(b.root, "stub", "stub")); len(left) != 0 {
		t.Fatalf("folders left: %v", left)
	}
	if _, err := b.head(ctx, c); !isCode(err, "NoSuchKey") {
		t.Fatal(err)
	}
}

// A failed upload leaves neither the file nor its temporary copy.
func TestFileBackendAtomic(t *testing.T) {
	b := testBackend(t)
	_, err := b.put(context.Background(), content{"stub/b/a", "v"}, &sizeCap{strings.NewReader("too long"), 3}, fileMeta{})
	if !isCode(err, "EntityTooLarge") {
		t.Fatal(err)
	}
	_ = filepath.WalkDir(b.root, func(p string, d os.DirEntry, _ error) error {
		if !d.IsDir() {
			t.Errorf("left behind: %s", p)
		}
		return nil
	})
}

func TestFileBackendTraversal(t *testing.T) {
	b := testBackend(t)
	for _, k := range []string{"stub/b/../../../x", "stub/b/./x", "stub/b/x\x00", "../x"} {
		if _, err := b.put(context.Background(), content{k, "v"}, strings.NewReader("x"), fileMeta{}); err == nil {
			t.Errorf("%q was accepted", k)
		}
	}
}

func TestStoredFallback(t *testing.T) {
	var m fileMeta // what a file without extended attributes gives
	m.orStored(map[string]any{"mimetype": "image/png", "cacheControl": "max-age=3"})
	if m.mime != "image/png" || m.cacheControl != "max-age=3" {
		t.Fatalf("%+v", m)
	}
}

func TestSweep(t *testing.T) {
	b := testBackend(t)
	s := &Server{cfg: &config.Config{StorageTenant: "stub"}, staging: b, files: b}
	write := func(name, meta, data string) string {
		file, err := b.path(content{"stub/b/" + name, "11111111-1111-4111-8111-111111111111"})
		if err != nil {
			t.Fatal(err)
		}
		_ = os.MkdirAll(filepath.Dir(file), 0o755)
		_ = os.WriteFile(file, []byte(data), 0o644)
		_ = os.WriteFile(file+".json", []byte(meta), 0o644)
		return file
	}
	old, now := time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339)
	stale := write("stale", `{"id":"x","size":10,"offset":0,"creation_date":"`+old+`"}`, "half")
	done := write("done", `{"id":"x","size":4,"offset":0,"creation_date":"`+old+`"}`, "full")
	fresh := write("fresh", `{"id":"x","size":10,"offset":0,"creation_date":"`+now+`"}`, "half")
	s.sweep(context.Background())
	for file, want := range map[string]bool{stale: false, done: true, fresh: true} {
		if _, err := os.Stat(file); (err == nil) != want {
			t.Errorf("%s: kept=%v, want %v", file, err == nil, want)
		}
	}
}

func TestProgressSignature(t *testing.T) {
	s, err := signProgress(12345)
	if err != nil {
		t.Fatal(err)
	}
	t.Log(s)
	if n, ok := readProgress(s); !ok || n != 12345 {
		t.Fatal(n, ok)
	}
	if _, ok := readProgress("bm9wZQ=="); ok {
		t.Fatal("accepted junk")
	}
}

// The example of the AWS documentation for GET Object.
func TestSigningKey(t *testing.T) {
	key := signingKey("wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "20130524", "us-east-1", "s3")
	canonical := "GET\n/test.txt\n\nhost:examplebucket.s3.amazonaws.com\nrange:bytes=0-9\nx-amz-content-sha256:" + emptySHA256 +
		"\nx-amz-date:20130524T000000Z\n\nhost;range;x-amz-content-sha256;x-amz-date\n" + emptySHA256
	got := hex.EncodeToString(hmacSHA(key, stringToSign("20130524T000000Z", "20130524/us-east-1/s3/aws4_request", canonical)))
	if got != "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41" {
		t.Fatal(got)
	}
}
