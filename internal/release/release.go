// Package release knows the version of this program and replaces it with a
// newer one from GitHub.
package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Version is set by the linker.
var Version = "dev"

// api is a variable for the tests.
var api = "https://api.github.com/repos/boracomet/goatbase/releases"

const maxSize = 300 << 20

type Release struct {
	Tag    string `json:"tag_name"`
	URL    string `json:"html_url"`
	Notes  string `json:"body"`
	Assets []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

// Latest reads the newest published release.
func Latest(ctx context.Context) (*Release, error) { return find(ctx, "/latest") }

// Tagged reads one release.
func Tagged(ctx context.Context, tag string) (*Release, error) {
	if _, ok := parse(tag); !ok {
		return nil, fmt.Errorf("%q is not a version like v1.2.3", tag)
	}
	return find(ctx, "/tags/"+tag)
}

func find(ctx context.Context, path string) (*Release, error) {
	b, err := get(ctx, api+path, 4<<20)
	if err != nil {
		return nil, fmt.Errorf("could not read the releases on GitHub: %w", err)
	}
	r := &Release{}
	if err := json.Unmarshal(b, r); err != nil || r.Tag == "" {
		return nil, errors.New("GitHub sent an unreadable answer")
	}
	return r, nil
}

func get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "goatbase")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		if res.StatusCode == http.StatusNotFound {
			return nil, errors.New("not found")
		}
		return nil, errors.New(res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = errors.New("the file is too large")
	}
	return b, err
}

func parse(v string) (n [3]int, ok bool) {
	v, _, _ = strings.Cut(strings.TrimPrefix(v, "v"), "-")
	p := strings.Split(v, ".")
	if len(p) != 3 {
		return n, false
	}
	for i := range p {
		var err error
		if n[i], err = strconv.Atoi(p[i]); err != nil || n[i] < 0 {
			return n, false
		}
	}
	return n, true
}

// Newer compares versions; a build without a version is older than any release.
func Newer(a, b string) bool {
	x, ok := parse(a)
	y, known := parse(b)
	if !ok || !known {
		return ok
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return strings.Contains(b, "-") && !strings.Contains(a, "-")
}

// InContainer tells whether an image, and not a file, has to be updated.
func InContainer() bool {
	_, err := os.Stat("/.dockerenv")
	return err == nil
}

// Asset is the name of the archive for this computer.
func Asset() string { return "goatbase_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz" }

// Install downloads r, compares its checksum, tries the new program and only
// then puts it in the place of path.
func Install(ctx context.Context, r *Release, path string) error {
	urls := map[string]string{}
	for _, a := range r.Assets {
		urls[a.Name] = a.URL
	}
	if urls[Asset()] == "" || urls["checksums.txt"] == "" {
		return fmt.Errorf("release %s has no build for %s/%s", r.Tag, runtime.GOOS, runtime.GOARCH)
	}
	sums, err := get(ctx, urls["checksums.txt"], 1<<20)
	if err != nil {
		return fmt.Errorf("checksums.txt: %w", err)
	}
	want := ""
	for _, l := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(l); len(f) == 2 && strings.TrimPrefix(f[1], "*") == Asset() {
			want = f[0]
		}
	}
	archive, err := get(ctx, urls[Asset()], maxSize)
	if err != nil {
		return fmt.Errorf("%s: %w", Asset(), err)
	}
	if sum := sha256.Sum256(archive); want == "" || !strings.EqualFold(want, hex.EncodeToString(sum[:])) {
		return errors.New("the checksum of the download is wrong; nothing was changed")
	}
	program, err := extract(archive)
	if err != nil {
		return err
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".goatbase-*"+filepath.Ext(path))
	if err != nil {
		return fmt.Errorf("cannot write next to %s: %w", path, err)
	}
	defer os.Remove(f.Name())
	_, err = f.Write(program)
	if err = errors.Join(err, f.Chmod(0o755), f.Close()); err != nil {
		return err
	}
	try, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(try, f.Name(), "-version").Output()
	if err != nil || !strings.Contains(string(out), r.Tag) {
		return fmt.Errorf("the new program does not start here; nothing was changed (%v)", err)
	}
	if runtime.GOOS == "windows" { // a running program can be renamed there, but not replaced
		old := path + ".old"
		os.Remove(old)
		if err := os.Rename(path, old); err != nil {
			return err
		}
		if err := os.Rename(f.Name(), path); err != nil {
			return errors.Join(err, os.Rename(old, path))
		}
		return nil
	}
	return os.Rename(f.Name(), path)
}

func extract(archive []byte) ([]byte, error) {
	z, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	for t := tar.NewReader(z); ; {
		h, err := t.Next()
		if err != nil {
			return nil, errors.New("the archive does not hold the program")
		}
		if h.Typeflag == tar.TypeReg && (h.Name == "goatbase" || h.Name == "goatbase.exe") {
			return io.ReadAll(io.LimitReader(t, maxSize))
		}
	}
}
