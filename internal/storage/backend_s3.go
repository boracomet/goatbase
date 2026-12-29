package storage

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gobibase/internal/config"
)

// s3Backend keeps objects in an S3 compatible service.
type s3Backend struct {
	base                   string // address of the bucket, without a final slash
	access, secret, region string
	bucket                 string
	client                 *http.Client
}

func newS3Backend(cfg *config.Config) (*s3Backend, error) {
	if cfg.S3Key == "" || cfg.S3Secret == "" {
		return nil, errors.New("the s3 storage backend needs AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY")
	}
	b := &s3Backend{access: cfg.S3Key, secret: cfg.S3Secret, region: orDefault(cfg.Region, "us-east-1"), bucket: cfg.StorageBucket}
	endpoint := cfg.S3Endpoint
	if endpoint == "" {
		endpoint = "https://s3." + b.region + ".amazonaws.com"
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid GLOBAL_S3_ENDPOINT %q", endpoint)
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	if cfg.S3ForcePathStyle {
		b.base = u.Scheme + "://" + u.Host + path + "/" + b.bucket
	} else {
		b.base = u.Scheme + "://" + b.bucket + "." + u.Host + path
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 16
	t.DisableCompression = true // stored encodings must arrive untouched
	b.client = &http.Client{Transport: t}
	return b, nil
}

func escapeKey(k string) string {
	parts := strings.Split(k, "/")
	for i := range parts {
		parts[i] = rfc3986(parts[i])
	}
	return strings.Join(parts, "/")
}

type s3Failure struct {
	XMLName xml.Name
	Code    string
	Message string
	Status  int `xml:"-"`
}

func (e *s3Failure) Error() string {
	return fmt.Sprintf("s3: %d %s: %s", e.Status, e.Code, e.Message)
}

func (e *s3Failure) mapped(id string) error {
	switch {
	case e.Code == "NoSuchUpload":
		return errNoSuchUpload(id)
	case e.Status == 404:
		return errGone()
	case e.Status == 412:
		return errRenderPrecondition()
	case e.Status == 416:
		return errRange(0)
	case e.Status == 400 && e.Code == "InvalidKey":
		return newErr(400, e.Code, "", "Invalid key")
	case e.Status == 400 && (e.Code == "MissingPart" || e.Code == "InvalidPart" || e.Code == "InvalidPartOrder" || e.Code == "EntityTooSmall"):
		return newErr(400, e.Code, "", e.Message)
	}
	return e // reported as an internal error, details go to the log
}

const xmlLimit = 1 << 20

// do sends a request, retrying those whose body can be sent again.
func (b *s3Backend) do(ctx context.Context, method, key, query string, h http.Header, body io.Reader, size int64) (*http.Response, error) {
	addr := b.base + "/" + escapeKey(key)
	if query != "" {
		addr += "?" + query
	}
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, method, addr, body)
		if err != nil {
			return nil, err
		}
		for k, v := range h {
			req.Header[k] = v
		}
		payload := unsignedPayload
		if raw, ok := body.(*bytes.Reader); ok {
			sum := sha256.New()
			_, _ = raw.WriteTo(sum)
			_, _ = raw.Seek(0, io.SeekStart)
			payload = hex.EncodeToString(sum.Sum(nil))
		} else if body != nil {
			req.ContentLength = size
			if size == 0 {
				req.Body = http.NoBody
			}
		}
		signAWS(req, b.access, b.secret, b.region, payload, time.Now())
		res, err := b.client.Do(req)
		again := try < 2 && (body == nil || req.GetBody != nil) && ctx.Err() == nil
		if err == nil && res.StatusCode < 500 && res.StatusCode != 429 {
			if res.StatusCode < 400 {
				return res, nil
			}
			return nil, failure(res)
		}
		if !again {
			if err != nil {
				return nil, err
			}
			return nil, failure(res)
		}
		if err == nil {
			res.Body.Close()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(100<<try) * time.Millisecond):
		}
		if raw, ok := body.(*bytes.Reader); ok {
			_, _ = raw.Seek(0, io.SeekStart)
		}
	}
}

func failure(res *http.Response) *s3Failure {
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, xmlLimit))
	e := &s3Failure{}
	_ = xml.Unmarshal(raw, e)
	e.Status = res.StatusCode
	return e
}

// call is do for small XML answers. A copy may fail after the status was
// sent, so an <Error> with status 200 counts as well.
func (b *s3Backend) call(ctx context.Context, id, method, key, query string, h http.Header, body []byte, out any) (http.Header, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	res, err := b.do(ctx, method, key, query, h, r, int64(len(body)))
	if err != nil {
		return nil, mapS3(err, id)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, xmlLimit))
	if err != nil {
		return nil, err
	}
	if bytes.Contains(raw, []byte("<Error>")) && out != nil {
		e := &s3Failure{Status: 500}
		if xml.Unmarshal(raw, e) == nil && e.XMLName.Local == "Error" {
			return nil, e.mapped(id)
		}
	}
	if out != nil {
		if err := xml.Unmarshal(raw, out); err != nil {
			return nil, err
		}
	}
	return res.Header, nil
}

func mapS3(err error, id string) error {
	var e *s3Failure
	if errors.As(err, &e) {
		return e.mapped(id)
	}
	return err
}

func (m fileMeta) headers() http.Header {
	h := http.Header{}
	for k, v := range map[string]string{"Content-Type": m.mime, "Cache-Control": m.cacheControl, "Content-Encoding": m.encoding} {
		if v != "" {
			h.Set(k, v)
		}
	}
	return h
}

func metaOfResponse(h http.Header, size int64) fileMeta {
	m := fileMeta{mime: h.Get("Content-Type"), cacheControl: h.Get("Cache-Control"), encoding: normalizeEncoding(h.Get("Content-Encoding")),
		etag: h.Get("Etag"), size: size}
	m.modified, _ = http.ParseTime(h.Get("Last-Modified"))
	return m
}

// S3 wants parts of at least 5 MiB and at most 10000 of them.
func partSize(n int) int64 {
	if n <= 1000 {
		return 5 << 20
	}
	return 32 << 20
}

func (b *s3Backend) put(ctx context.Context, c content, body io.Reader, m fileMeta) (fileMeta, error) {
	if m.size > 0 && m.size <= maxPart {
		cr := &countReader{r: body}
		res, err := b.do(ctx, "PUT", c.path(), "", m.headers(), cr, m.size)
		if cr.err != nil { // the client's fault, not the backend's
			return m, cr.err
		}
		if err != nil {
			return m, mapS3(err, "")
		}
		res.Body.Close()
		m.etag, m.modified = res.Header.Get("Etag"), time.Now()
		return m, nil
	}
	// The length is unknown: small files go in one piece, others in parts.
	buf := &bytes.Buffer{}
	n, err := io.CopyN(buf, body, partSize(1))
	if err != nil && err != io.EOF {
		return m, err
	}
	if err == io.EOF {
		h, err := b.call(ctx, "", "PUT", c.path(), "", m.headers(), append([]byte{}, buf.Bytes()...), nil)
		if err != nil {
			return m, err
		}
		m.size, m.etag, m.modified = n, h.Get("Etag"), time.Now()
		return m, nil
	}
	id, err := b.createMultipart(ctx, c, m)
	if err != nil {
		return m, err
	}
	fail := func(err error) (fileMeta, error) {
		if e := b.abort(context.WithoutCancel(ctx), c, id); e != nil {
			slog.Warn("storage: multipart upload left behind", "err", e)
		}
		return m, err
	}
	var parts []partRef
	for n > 0 {
		num := len(parts) + 1
		h, err := b.call(ctx, id, "PUT", c.path(), partQuery(id, num), nil, buf.Bytes(), nil)
		if err != nil {
			return fail(err)
		}
		parts = append(parts, partRef{num, h.Get("Etag")})
		buf.Reset()
		if n, err = io.CopyN(buf, body, partSize(num+1)); err != nil && err != io.EOF {
			return fail(err)
		}
	}
	if _, err := b.complete(ctx, c, id, parts); err != nil {
		return fail(err)
	}
	return b.head(ctx, c)
}

type countReader struct {
	r   io.Reader
	err error
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err != nil && err != io.EOF {
		c.err = err
	}
	return n, err
}

func (b *s3Backend) get(ctx context.Context, c content, cond conditions) (*asset, error) {
	h := http.Header{}
	for k, v := range map[string]*string{"If-Match": cond.ifMatch, "If-None-Match": cond.ifNoneMatch,
		"If-Modified-Since": cond.ifModified, "If-Unmodified-Since": cond.ifUnmodified} {
		if v != nil && *v != "" {
			h.Set(k, *v)
		}
	}
	if cond.rng != "" {
		h.Set("Range", cond.rng)
	}
	res, err := b.do(ctx, "GET", c.path(), "", h, nil, 0)
	if err != nil {
		return nil, mapS3(err, "")
	}
	a := &asset{fileMeta: metaOfResponse(res.Header, max(res.ContentLength, 0)), status: res.StatusCode, body: res.Body,
		length: res.ContentLength, contentRange: res.Header.Get("Content-Range")}
	if a.status == 304 {
		res.Body.Close()
		a.body = nil
	}
	if _, total, ok := strings.Cut(a.contentRange, "/"); ok {
		if n, err := strconv.ParseInt(total, 10, 64); err == nil {
			a.size = n
		}
	}
	return a, nil
}

func (b *s3Backend) head(ctx context.Context, c content) (fileMeta, error) {
	res, err := b.do(ctx, "HEAD", c.path(), "", nil, nil, 0)
	if err != nil {
		return fileMeta{}, mapS3(err, "")
	}
	res.Body.Close()
	return metaOfResponse(res.Header, max(res.ContentLength, 0)), nil
}

func (b *s3Backend) source(c content) string { return rfc3986(b.bucket + "/" + c.path()) }

type copyResult struct {
	ETag         string
	LastModified time.Time
}

func (b *s3Backend) copy(ctx context.Context, src, dst content, m *fileMeta) (fileMeta, error) {
	h, directive := http.Header{}, "COPY"
	if m != nil {
		h, directive = m.headers(), "REPLACE"
	}
	h.Set("X-Amz-Copy-Source", b.source(src))
	h.Set("X-Amz-Metadata-Directive", directive)
	var res copyResult
	if _, err := b.call(ctx, "", "PUT", dst.path(), "", h, nil, &res); err != nil {
		return fileMeta{}, err
	}
	return fileMeta{etag: res.ETag, modified: res.LastModified}, nil
}

func (b *s3Backend) remove(ctx context.Context, list []content) error {
	type key struct{ Key string }
	for len(list) > 0 {
		n := min(len(list), 1000)
		req := struct {
			XMLName xml.Name `xml:"Delete"`
			Quiet   bool
			Object  []key
		}{Quiet: true}
		for _, c := range list[:n] {
			req.Object = append(req.Object, key{c.path()})
		}
		list = list[n:]
		raw, err := xml.Marshal(req)
		if err != nil {
			return err
		}
		sum := md5.Sum(raw)
		h := http.Header{"Content-Type": {"application/xml"}, "Content-Md5": {base64.StdEncoding.EncodeToString(sum[:])}}
		var res struct {
			Error []s3Failure
		}
		if _, err := b.call(ctx, "", "POST", "", "delete=", h, raw, &res); err != nil {
			return err
		}
		for _, e := range res.Error {
			if e.Code != "NoSuchKey" {
				return &e
			}
		}
	}
	return nil
}

func partQuery(id string, n int) string {
	return "partNumber=" + strconv.Itoa(n) + "&uploadId=" + rfc3986(id)
}

func (b *s3Backend) createMultipart(ctx context.Context, c content, m fileMeta) (string, error) {
	var res struct{ UploadId string }
	if _, err := b.call(ctx, "", "POST", c.path(), "uploads=", m.headers(), nil, &res); err != nil {
		return "", err
	}
	return res.UploadId, nil
}

func (b *s3Backend) putPart(ctx context.Context, c content, id string, n int, body io.Reader, size int64) (string, error) {
	cr := &countReader{r: body}
	res, err := b.do(ctx, "PUT", c.path(), partQuery(id, n), nil, cr, size)
	if cr.err != nil {
		return "", cr.err
	}
	if err != nil {
		return "", mapS3(err, id)
	}
	res.Body.Close()
	return res.Header.Get("Etag"), nil
}

func (b *s3Backend) copyPart(ctx context.Context, c content, id string, n int, src content, from, to int64) (string, time.Time, error) {
	h := http.Header{}
	h.Set("X-Amz-Copy-Source", b.source(src))
	if to >= from {
		h.Set("X-Amz-Copy-Source-Range", fmt.Sprintf("bytes=%d-%d", from, to))
	}
	var res copyResult
	_, err := b.call(ctx, id, "PUT", c.path(), partQuery(id, n), h, nil, &res)
	return res.ETag, res.LastModified, err
}

func (b *s3Backend) complete(ctx context.Context, c content, id string, parts []partRef) (string, error) {
	type part struct {
		PartNumber int
		ETag       string
	}
	req := struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Part    []part
	}{}
	for _, p := range parts {
		req.Part = append(req.Part, part{p.Number, p.ETag})
	}
	raw, err := xml.Marshal(req)
	if err != nil {
		return "", err
	}
	var res struct{ ETag string }
	_, err = b.call(ctx, id, "POST", c.path(), "uploadId="+rfc3986(id), http.Header{"Content-Type": {"application/xml"}}, raw, &res)
	return c.version, err
}

func (b *s3Backend) abort(ctx context.Context, c content, id string) error {
	_, err := b.call(ctx, id, "DELETE", c.path(), "uploadId="+rfc3986(id), nil, nil, nil)
	return err
}
