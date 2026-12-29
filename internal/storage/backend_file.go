package storage

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
)

// fileBackend keeps objects the way the original does:
//
//	<root>/<bucket>/<tenant>/<bucket id>/<name>/<version>
//
// with content type, cache control and encoding in extended attributes.
type fileBackend struct{ root, bucket string }

func newFileBackend(dir, bucket string) (*fileBackend, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return &fileBackend{root, bucket}, os.MkdirAll(root, 0o755)
}

// secure resolves a path below the root. Names come from clients: nothing
// that could leave the folder, or mean another file, gets through.
func (b *fileBackend) secure(rel string) (string, error) {
	bad := func(why string) (string, error) { return "", errInvalidKey(rel + " " + why) }
	if strings.ContainsRune(rel, 0) {
		return bad("contains null byte")
	}
	if strings.HasPrefix(rel, "/") || (len(rel) > 1 && rel[1] == ':') || strings.HasPrefix(rel, `\\`) {
		return bad("must be a relative path")
	}
	for _, seg := range strings.FieldsFunc(rel, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == "." || seg == ".." {
			return bad("contains dot path segment")
		}
	}
	p := filepath.Join(b.root, filepath.FromSlash(rel))
	if p == b.root || !strings.HasPrefix(p, b.root+string(filepath.Separator)) {
		return bad("resolves outside the storage folder")
	}
	return p, nil
}

func (b *fileBackend) path(c content) (string, error) { return b.secure(b.bucket + "/" + c.path()) }

// notStored maps a missing file to the answer for a missing object.
func notStored(err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return errGone()
	}
	return err
}

func errGone() *Error { return newErr(404, "NoSuchKey", "Not found", "The resource was not found") }

// Attributes are best effort: file systems without them rely on the row.
func setMeta(file string, m fileMeta) {
	setAttr(file, "content-type", m.mime)
	setAttr(file, "cache-control", m.cacheControl)
	if m.encoding != "" {
		setAttr(file, "content-encoding", m.encoding)
	}
}

const md5CacheMin = 64 << 10

func md5Stamp(fi os.FileInfo) string {
	return fmt.Sprintf("%x-%x-%x", inode(fi), fi.ModTime().UnixMilli(), fi.Size())
}

func cacheMD5(file, sum string) {
	if fi, err := os.Stat(file); err == nil && fi.Size() >= md5CacheMin {
		setAttr(file, "md5", md5Stamp(fi)+":"+sum)
	}
}

func fileMD5(ctx context.Context, file string, fi os.FileInfo) (string, error) {
	if fi.Size() >= md5CacheMin {
		if sum, ok := strings.CutPrefix(getAttr(file, "md5"), md5Stamp(fi)+":"); ok && len(sum) == 32 {
			return sum, nil
		}
	}
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, ctxReader{ctx, f}); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	cacheMD5(file, sum)
	return sum, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func readMeta(ctx context.Context, file string) (fileMeta, error) {
	fi, err := os.Stat(file)
	if err == nil && !fi.Mode().IsRegular() {
		err = fs.ErrNotExist
	}
	if err != nil {
		return fileMeta{}, notStored(err)
	}
	sum, err := fileMD5(ctx, file, fi)
	if err != nil {
		return fileMeta{}, notStored(err)
	}
	return fileMeta{mime: getAttr(file, "content-type"), cacheControl: getAttr(file, "cache-control"),
		encoding: getAttr(file, "content-encoding"), etag: `"` + sum + `"`, size: fi.Size(), modified: fi.ModTime()}, nil
}

// atomically writes a file next to its destination and renames it into
// place. A concurrent delete may remove the empty folder in between, hence
// the retries.
func atomically(file string, write func(*os.File) error) error {
	dir := filepath.Dir(file)
	tmp := filepath.Join(dir, "."+uuid.NewString()+".tmp")
	var f *os.File
	var err error
	for range 5 {
		if err = os.MkdirAll(dir, 0o755); err != nil {
			return tooLongKey(err)
		}
		if f, err = os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); !errors.Is(err, fs.ErrNotExist) {
			break
		}
	}
	if err != nil {
		return tooLongKey(err)
	}
	err = write(f)
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(tmp, file)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

func tooLongKey(err error) error {
	if errors.Is(err, syscall.ENAMETOOLONG) {
		return newErr(400, "InvalidKey", "", "The key is too long for the file system")
	}
	return err
}

func (b *fileBackend) put(ctx context.Context, c content, body io.Reader, m fileMeta) (fileMeta, error) {
	file, err := b.path(c)
	if err != nil {
		return m, err
	}
	h := md5.New()
	err = atomically(file, func(f *os.File) error {
		buf := make([]byte, 64<<10)
		n, err := io.CopyBuffer(struct{ io.Writer }{io.MultiWriter(f, h)}, ctxReader{ctx, body}, buf)
		if err != nil {
			return err
		}
		setMeta(f.Name(), m)
		m.size, m.etag = n, `"`+hex.EncodeToString(h.Sum(nil))+`"`
		return nil
	})
	if err != nil {
		return m, err
	}
	fi, err := os.Stat(file)
	if err != nil {
		return m, err
	}
	m.modified = fi.ModTime()
	cacheMD5(file, hex.EncodeToString(h.Sum(nil)))
	return m, nil
}

func (b *fileBackend) head(ctx context.Context, c content) (fileMeta, error) {
	file, err := b.path(c)
	if err != nil {
		return fileMeta{}, err
	}
	return readMeta(ctx, file)
}

type sectionFile struct {
	io.Reader
	io.Closer
}

func (b *fileBackend) get(ctx context.Context, c content, cond conditions) (*asset, error) {
	file, err := b.path(c)
	if err != nil {
		return nil, err
	}
	m, err := readMeta(ctx, file)
	if err != nil {
		return nil, err
	}
	status, from, to, err := cond.evaluate(m)
	if err != nil {
		return nil, err
	}
	a := &asset{fileMeta: m, status: status}
	if status == 304 {
		return a, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, notStored(err)
	}
	a.length, a.body = to-from+1, f
	if status == 206 {
		if _, err := f.Seek(from, io.SeekStart); err != nil {
			f.Close()
			return nil, err
		}
		a.contentRange = fmt.Sprintf("bytes %d-%d/%d", from, to, m.size)
		a.body = sectionFile{io.LimitReader(f, a.length), f}
	}
	return a, nil
}

func (b *fileBackend) copy(ctx context.Context, src, dst content, m *fileMeta) (fileMeta, error) {
	from, err := b.path(src)
	if err != nil {
		return fileMeta{}, err
	}
	f, err := os.Open(from)
	if err != nil {
		return fileMeta{}, notStored(err)
	}
	defer f.Close()
	if m == nil {
		m = &fileMeta{mime: getAttr(from, "content-type"), cacheControl: getAttr(from, "cache-control"), encoding: getAttr(from, "content-encoding")}
	}
	return b.put(ctx, dst, f, *m)
}

func (b *fileBackend) remove(_ context.Context, list []content) error {
	var first error
	for _, c := range list {
		file, err := b.path(c)
		if err == nil {
			err = os.Remove(file)
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.ENAMETOOLONG) {
				err = nil
			}
			_ = os.Remove(file + ".json") // left by a resumable upload
			b.prune(filepath.Dir(file))
		}
		if err != nil && first == nil {
			first = err
		}
	}
	return first
}

// prune removes empty folders up to the global bucket.
func (b *fileBackend) prune(dir string) {
	stop := filepath.Join(b.root, b.bucket)
	for strings.HasPrefix(dir, stop+string(filepath.Separator)) && os.Remove(dir) == nil {
		dir = filepath.Dir(dir)
	}
}

// Multipart uploads live in <root>/multiparts/<id>/<bucket>/<key>/<version>.

func (b *fileBackend) partDir(c content, id string) (string, error) {
	if uuid.Validate(id) != nil {
		return "", errNoSuchUpload(id)
	}
	return b.secure("multiparts/" + id + "/" + b.bucket + "/" + c.path())
}

type multipartInfo struct {
	ContentType     string `json:"contentType"`
	CacheControl    string `json:"cacheControl"`
	ContentEncoding string `json:"contentEncoding,omitempty"`
}

func (b *fileBackend) createMultipart(_ context.Context, c content, m fileMeta) (string, error) {
	id := uuid.NewString()
	dir, err := b.partDir(c, id)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", tooLongKey(err)
	}
	return id, os.WriteFile(filepath.Join(dir, "metadata.json"), encodeJSON(multipartInfo{m.mime, m.cacheControl, m.encoding}), 0o644)
}

func partName(dir string, n int) string { return filepath.Join(dir, "part-"+strconv.Itoa(n)) }

func (b *fileBackend) putPart(ctx context.Context, c content, id string, n int, body io.Reader, _ int64) (string, error) {
	dir, err := b.partDir(c, id)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(dir, "metadata.json")); err != nil {
		return "", errNoSuchUpload(id)
	}
	h := md5.New()
	err = atomically(partName(dir, n), func(f *os.File) error {
		_, err := io.CopyBuffer(struct{ io.Writer }{io.MultiWriter(f, h)}, ctxReader{ctx, body}, make([]byte, 64<<10))
		if err == nil {
			setAttr(f.Name(), "etag", hex.EncodeToString(h.Sum(nil)))
		}
		return err
	})
	return hex.EncodeToString(h.Sum(nil)), err
}

func (b *fileBackend) copyPart(ctx context.Context, c content, id string, n int, src content, from, to int64) (string, time.Time, error) {
	file, err := b.path(src)
	if err != nil {
		return "", time.Time{}, err
	}
	f, err := os.Open(file)
	if err != nil {
		return "", time.Time{}, notStored(err)
	}
	defer f.Close()
	etag, err := b.putPart(ctx, c, id, n, io.NewSectionReader(f, from, to-from+1), to-from+1)
	return etag, time.Now(), err
}

func (b *fileBackend) complete(ctx context.Context, c content, id string, parts []partRef) (string, error) {
	dir, err := b.partDir(c, id)
	if err != nil {
		return "", err
	}
	var info multipartInfo
	raw, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	if err != nil {
		return "", errNoSuchUpload(id)
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return "", err
	}
	parts = slices.Clone(parts)
	slices.SortFunc(parts, func(a, b partRef) int { return a.Number - b.Number })
	for _, p := range parts {
		file := partName(dir, p.Number)
		fi, err := os.Stat(file)
		if err != nil {
			return "", newErr(400, "MissingPart", "", fmt.Sprintf("Part %d is missing for upload id %s", p.Number, id))
		}
		etag := getAttr(file, "etag")
		if etag == "" {
			if etag, err = fileMD5(ctx, file, fi); err != nil {
				return "", err
			}
		}
		if unquoteETag(p.ETag) != etag {
			return "", newErr(400, "InvalidChecksum", "", fmt.Sprintf("Invalid ETag for part %d", p.Number))
		}
	}
	// A fresh version, so that concurrent completions cannot mix.
	version := uuid.NewString()
	merged := &partsReader{dir: dir, parts: parts}
	defer merged.Close()
	if _, err := b.put(ctx, content{c.key, version}, merged, fileMeta{mime: info.ContentType, cacheControl: info.CacheControl, encoding: info.ContentEncoding}); err != nil {
		return "", err
	}
	return version, b.abort(ctx, c, id)
}

type partsReader struct {
	dir   string
	parts []partRef
	cur   *os.File
}

func (r *partsReader) Read(p []byte) (int, error) {
	for {
		if r.cur == nil {
			if len(r.parts) == 0 {
				return 0, io.EOF
			}
			f, err := os.Open(partName(r.dir, r.parts[0].Number))
			if err != nil {
				return 0, err
			}
			r.cur, r.parts = f, r.parts[1:]
		}
		n, err := r.cur.Read(p)
		if n > 0 || err != io.EOF {
			return n, err
		}
		r.cur.Close()
		r.cur = nil
	}
}

func (r *partsReader) Close() {
	if r.cur != nil {
		r.cur.Close()
	}
}

func (b *fileBackend) abort(_ context.Context, _ content, id string) error {
	if uuid.Validate(id) != nil {
		return errNoSuchUpload(id)
	}
	dir, err := b.secure("multiparts/" + id)
	if err != nil {
		return err
	}
	return os.RemoveAll(dir)
}
