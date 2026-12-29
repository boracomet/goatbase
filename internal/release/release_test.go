package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"v1.0.0", "v0.9.9", true}, {"v0.10.0", "v0.9.0", true}, {"v1.0.0", "v1.0.0", false}, {"v0.9.0", "v1.0.0", false},
		{"v1.0.0", "dev", true}, {"v1.0.0", "v1.0.0-rc.1", true}, {"v1.0.0-rc.1", "v1.0.0", false}, {"nope", "v1.0.0", false}} {
		if Newer(c.a, c.b) != c.want {
			t.Errorf("Newer(%s, %s) is not %v", c.a, c.b, c.want)
		}
	}
}

func TestInstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake program is a shell script")
	}
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	program := "#!/bin/sh\necho goatbase v9.0.0\n"
	w.WriteHeader(&tar.Header{Name: "goatbase", Mode: 0o755, Size: int64(len(program)), Typeflag: tar.TypeReg})
	w.Write([]byte(program))
	w.Close()
	z.Close()
	sum, tag := fmt.Sprintf("%x", sha256.Sum256(b.Bytes())), "v9.0.0"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			fmt.Fprintf(w, `{"tag_name":%q,"assets":[{"name":%q,"browser_download_url":"%s/file"},{"name":"checksums.txt","browser_download_url":"%s/sums"}]}`, tag, Asset(), srv.URL, srv.URL)
		case "/file":
			w.Write(b.Bytes())
		case "/sums":
			fmt.Fprintf(w, "%s  other.tar.gz\n%s  %s\n", sum, sum, Asset())
		}
	}))
	defer srv.Close()
	defer func(old string) { api = old }(api)
	api = srv.URL
	path := filepath.Join(t.TempDir(), "goatbase")
	os.WriteFile(path, []byte("old"), 0o755)
	install := func() error {
		r, err := Latest(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return Install(context.Background(), r, path)
	}
	is := func(want string) {
		t.Helper()
		if got, _ := os.ReadFile(path); string(got) != want {
			t.Errorf("the file holds %q", got)
		}
		if l, _ := os.ReadDir(filepath.Dir(path)); len(l) != 1 {
			t.Errorf("files were left behind: %v", l)
		}
	}
	good := sum
	sum = "00" + good[2:]
	if install() == nil {
		t.Error("a wrong checksum was accepted")
	}
	is("old")
	sum, tag = good, "v9.0.1"
	if install() == nil {
		t.Error("a program of another version was accepted")
	}
	is("old")
	tag = "v9.0.0"
	if err := install(); err != nil {
		t.Fatal(err)
	}
	is(program)
}
