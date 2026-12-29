package storage

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// AWS Signature Version 4: checking requests to /s3 and, for the S3 backend,
// signing our own.

const (
	sigAlgorithm    = "AWS4-HMAC-SHA256"
	unsignedPayload = "UNSIGNED-PAYLOAD"
	emptySHA256     = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	maxSkew         = 15 * time.Minute
	maxSignedChunk  = 8 << 20
	maxPart         = 5 << 30
	maxTrailer      = 8 << 10
	amzDate         = "20060102T150405Z"

	msgSigMismatch     = "The request signature we calculated does not match the signature you provided. Check your key and signing method."
	msgSessionMismatch = "The request signature we calculated does not match the signature you provided, Check your credentials. The session token should be a valid JWT token"
)

// amzSignature is what the client sent, from the header, the query or a form.
type amzSignature struct {
	access, day, region, service string
	signed                       []string
	signature, date, sha, token  string
	presigned                    bool
	policy                       string
	fields                       map[string]string
	key                          []byte // signing key that matched
}

func (a *amzSignature) signs(h string) bool { return slices.Contains(a.signed, h) }

func hmacSHA(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func signingKey(secret, day, region, service string) []byte {
	k := hmacSHA([]byte("AWS4"+secret), day)
	return hmacSHA(hmacSHA(hmacSHA(k, region), service), "aws4_request")
}

func stringToSign(date, scope, canonical string) string {
	sum := sha256.Sum256([]byte(canonical))
	return sigAlgorithm + "\n" + date + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
}

func (a *amzSignature) credentials(v string) error {
	p := strings.Split(v, "/")
	if len(p) != 5 {
		return errInvalidSignature("Invalid credentials")
	}
	a.access, a.day, a.region, a.service = p[0], p[1], p[2], p[3]
	return nil
}

func requestAge(date string) (time.Duration, error) {
	t, err := time.Parse(amzDate, date)
	if err != nil {
		return 0, errInvalidSignature("Invalid request date")
	}
	age := time.Since(t)
	if age < -maxSkew {
		return 0, errSkewed()
	}
	return age, nil
}

func errSkewed() *Error {
	return newErr(403, "RequestTimeTooSkewed", "", "The difference between the request time and the server's time is too large.")
}

func signatureFromHeader(h http.Header) (*amzSignature, error) {
	bad := errInvalidSignature("Invalid signature format")
	params := map[string]string{}
	for _, p := range strings.Split(strings.TrimPrefix(h.Get("Authorization"), sigAlgorithm+" "), ",") {
		k, v, _ := strings.Cut(p, "=")
		params[strings.TrimSpace(k)] = v
	}
	a := &amzSignature{signature: params["Signature"], date: h.Get("X-Amz-Date"), sha: h.Get("X-Amz-Content-Sha256"), token: h.Get("X-Amz-Security-Token")}
	if params["Credential"] == "" || params["SignedHeaders"] == "" || a.signature == "" || a.date == "" {
		return nil, bad
	}
	age, err := requestAge(a.date)
	if err != nil {
		return nil, err
	}
	if age > maxSkew {
		return nil, errSkewed()
	}
	a.signed = strings.Split(strings.ToLower(params["SignedHeaders"]), ";")
	return a, a.credentials(params["Credential"])
}

var expirySecondsRe = regexp.MustCompile(`^[1-9]\d{0,5}$`)

func signatureFromQuery(v url.Values) (*amzSignature, error) {
	a := &amzSignature{presigned: true, signature: v.Get("X-Amz-Signature"), date: v.Get("X-Amz-Date"), sha: v.Get("X-Amz-Content-Sha256"), token: v.Get("X-Amz-Security-Token")}
	if v.Get("X-Amz-Credential") == "" || v.Get("X-Amz-SignedHeaders") == "" || a.signature == "" || a.date == "" || !v.Has("X-Amz-Expires") {
		return nil, errInvalidSignature("Invalid signature format")
	}
	exp := v.Get("X-Amz-Expires")
	secs, _ := strconv.Atoi(exp)
	if !expirySecondsRe.MatchString(exp) || secs > 7*24*3600 {
		return nil, errInvalidSignature("Invalid expiration")
	}
	age, err := requestAge(a.date)
	if err != nil {
		return nil, err
	}
	if age > time.Duration(secs)*time.Second {
		return nil, errExpired()
	}
	a.signed = strings.Split(strings.ToLower(v.Get("X-Amz-SignedHeaders")), ";")
	return a, a.credentials(v.Get("X-Amz-Credential"))
}

// authS3 checks the signature and logs the caller in: the configured key
// pair acts as service_role, a session token as the user it was issued to.
func (q *request) authS3(form map[string]string) (*amzSignature, error) {
	query := q.r.URL.Query()
	var a *amzSignature
	var err error
	switch {
	case strings.HasPrefix(q.r.Header.Get("Authorization"), sigAlgorithm+" "):
		a, err = signatureFromHeader(q.r.Header)
	case query.Has("X-Amz-Credential"):
		a, err = signatureFromQuery(query)
	case form != nil:
		a, err = signatureFromForm(form)
	default:
		err = errAccessDenied("Missing signature")
	}
	if err != nil {
		return nil, err
	}
	access, secrets, mismatch := q.s.cfg.S3AccessKey, []string{q.s.cfg.S3SecretKey}, msgSigMismatch
	if a.token != "" {
		access, secrets, mismatch = q.s.cfg.StorageTenant, []string{q.s.cfg.StorageTenant}, msgSessionMismatch
		if q.s.cfg.AnonKey != "" {
			secrets = append(secrets, q.s.cfg.AnonKey)
		}
	} else if access == "" || secrets[0] == "" {
		return nil, errAccessDenied("Missing S3 Protocol Access Key ID or Secret Key Environment variables")
	}
	switch {
	case a.access != access:
		return nil, errAccessDenied("Invalid Access Key")
	case a.service != "s3":
		return nil, errAccessDenied("Invalid Service")
	case a.day != a.date[:8]:
		return nil, errInvalidSignature("Credential scope date does not match request date")
	}
	region := q.s.cfg.Region
	if slices.Contains([]string{"auto", "us-east-1", ""}, a.region) {
		region = a.region
	}
	var toSign []string
	if a.policy != "" {
		toSign = []string{a.policy}
	} else {
		scope := a.day + "/" + region + "/s3/aws4_request"
		for _, host := range q.hosts() {
			toSign = append(toSign, stringToSign(a.date, scope, q.canonical(a, query, host)))
		}
	}
	for _, secret := range secrets {
		key := signingKey(secret, a.day, region, "s3")
		for _, s := range toSign {
			if hmac.Equal([]byte(hex.EncodeToString(hmacSHA(key, s))), []byte(a.signature)) {
				a.key = key
			}
		}
	}
	if a.key == nil {
		return nil, newErr(403, "SignatureDoesNotMatch", "", mismatch)
	}
	if a.policy != "" {
		if err := checkPolicy(a, q.bucket); err != nil {
			return nil, err
		}
	}
	if a.token == "" {
		q.id = q.s.super
	} else if q.id, err = q.s.authenticate(a.token); err != nil {
		return nil, errAccessDenied(err.Error())
	}
	q.authed = true
	return a, nil
}

// hosts are the names a client may have signed for: the public address, and
// what the request itself says.
func (q *request) hosts() []string {
	var out []string
	if u, err := url.Parse(q.s.cfg.PublicURL); err == nil && u.Host != "" {
		out = append(out, u.Host)
	}
	h := q.r.Header
	if f := strings.ToLower(h.Get("X-Forwarded-Host")); f != "" {
		if p := h.Get("X-Forwarded-Port"); p != "" && p != "443" && p != "80" {
			name, _, _ := strings.Cut(f, ":")
			f = name + ":" + p
		}
		out = append(out, f)
	}
	return append(out, q.r.Host)
}

var unsignable = map[string]bool{"authorization": true, "connection": true, "expect": true, "from": true, "keep-alive": true,
	"max-forwards": true, "pragma": true, "referer": true, "te": true, "trailer": true, "transfer-encoding": true, "upgrade": true,
	"user-agent": true, "x-amzn-trace-id": true}

func canonicalQuery(query url.Values) string {
	keys := make([]string, 0, len(query))
	for k := range query {
		if k != "X-Amz-Signature" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for i, k := range keys {
		keys[i] = rfc3986(k) + "=" + rfc3986(strings.Join(query[k], ","))
	}
	return strings.Join(keys, "&")
}

func rfc3986(s string) string { return strings.ReplaceAll(encodeComponent(s, ""), "!", "%21") }

var spacesRe = regexp.MustCompile(`\s+`)

func (q *request) canonical(a *amzSignature, query url.Values, host string) string {
	h := q.r.Header
	names := slices.Clone(a.signed)
	sort.Strings(names)
	var lines strings.Builder
	first := true
	for _, n := range names {
		v, has := strings.Join(h.Values(n), ","), len(h.Values(n)) > 0
		switch n {
		case "host":
			v, has = host, true
		case "content-length":
			if has = len(q.r.TransferEncoding) == 0; has {
				v = strconv.FormatInt(max(q.r.ContentLength, 0), 10)
			}
		case "accept-encoding":
			if o := h.Get("X-Original-Accept-Encoding"); o != "" {
				v = o
			}
		}
		if !has || unsignable[n] {
			continue
		}
		if !first {
			lines.WriteByte('\n')
		}
		first = false
		lines.WriteString(n + ":" + spacesRe.ReplaceAllString(strings.TrimSpace(v), " "))
	}
	payload := a.sha
	if payload == "" || (q.r.Method == "GET" && query.Has("X-Amz-Signature")) {
		payload = unsignedPayload
	}
	path := strings.TrimRight(h.Get("X-Forwarded-Prefix"), "/") + q.r.URL.EscapedPath()
	return q.r.Method + "\n" + path + "\n" + canonicalQuery(query) + "\n" + lines.String() + "\n\n" + strings.Join(names, ";") + "\n" + payload
}

// Browser uploads with a signed POST policy.

type postPolicy struct {
	Expiration string `json:"expiration"`
	Conditions []any  `json:"conditions"`
}

func signatureFromForm(f map[string]string) (*amzSignature, error) {
	a := &amzSignature{signature: f["x-amz-signature"], date: f["x-amz-date"], sha: f["x-amz-content-sha256"], token: f["x-amz-security-token"],
		policy: f["policy"], fields: f}
	if f["x-amz-credential"] == "" || a.signature == "" || a.policy == "" || len(a.date) < 8 {
		return nil, errInvalidSignature("Invalid signature format")
	}
	return a, a.credentials(f["x-amz-credential"])
}

func (a *amzSignature) parsePolicy() (*postPolicy, error) {
	raw, err := base64.StdEncoding.DecodeString(a.policy)
	p := &postPolicy{}
	if err != nil || json.Unmarshal(raw, p) != nil {
		return nil, errInvalidSignature("Invalid POST policy")
	}
	return p, nil
}

// checkPolicy demands that every condition holds and that every field is
// covered by one.
func checkPolicy(a *amzSignature, bucket string) error {
	p, err := a.parsePolicy()
	if err != nil {
		return err
	}
	if p.Expiration == "" {
		return errInvalidSignature("Missing policy expiration")
	}
	exp, err := time.Parse(time.RFC3339Nano, p.Expiration)
	if err != nil {
		return errInvalidSignature("Invalid policy expiration")
	}
	if exp.Before(time.Now()) {
		return errExpired()
	}
	if p.Conditions == nil {
		return errInvalidSignature("Invalid policy conditions")
	}
	covered := map[string]bool{}
	value := func(f string) (string, bool) {
		if f == "bucket" {
			return bucket, true
		}
		v, ok := a.fields[f]
		return v, ok
	}
	equal := func(f string, want any) error {
		covered[f] = true
		if got, ok := value(f); !ok || got != scalar(want) {
			return errAccessDenied(`Policy condition failed: "` + f + `" does not match`)
		}
		return nil
	}
	for _, c := range p.Conditions {
		switch c := c.(type) {
		case map[string]any:
			if len(c) != 1 {
				return errInvalidSignature("Invalid policy condition")
			}
			for f, v := range c {
				if err := equal(strings.ToLower(f), v); err != nil {
					return err
				}
			}
			continue
		case []any:
			op, _ := first(c).(string)
			if strings.EqualFold(op, "content-length-range") {
				if _, _, err := lengthRange(c); err != nil {
					return err
				}
				continue
			}
			if len(c) < 2 || (op != "eq" && op != "starts-with") {
				break
			}
			target, _ := c[1].(string)
			if !strings.HasPrefix(target, "$") {
				return errInvalidSignature("Invalid policy condition")
			}
			f := strings.ToLower(target[1:])
			var want any
			if len(c) > 2 {
				want = c[2]
			}
			if op == "eq" {
				if err := equal(f, want); err != nil {
					return err
				}
				continue
			}
			covered[f] = true
			got, ok := value(f)
			list := []string{got}
			if f == "content-type" {
				list = strings.Split(strings.TrimRight(got, ","), ",")
			}
			for _, v := range list {
				if f == "content-type" {
					v = strings.TrimSpace(v)
				}
				if !ok || !strings.HasPrefix(v, scalar(want)) {
					return errAccessDenied(`Policy condition failed: "` + f + `" does not start with "` + scalar(want) + `"`)
				}
			}
			continue
		}
		return errInvalidSignature("Unsupported policy condition")
	}
	exempt := []string{"policy", "x-amz-signature", "x-amz-algorithm", "x-amz-credential", "x-amz-date", "x-amz-security-token"}
	for f := range a.fields {
		if !covered[f] && !slices.Contains(exempt, f) && !strings.HasPrefix(f, "x-ignore-") {
			return errAccessDenied(`Policy condition failed: field "` + f + `" is not covered by the policy`)
		}
	}
	if !covered["bucket"] {
		return errAccessDenied(`Policy condition failed: field "bucket" is not covered by the policy`)
	}
	return nil
}

func first(a []any) any {
	if len(a) == 0 {
		return nil
	}
	return a[0]
}

func scalar(v any) string {
	if v == nil {
		return ""
	}
	s, _ := coerce(v, "string")
	out, _ := s.(string)
	return out
}

func lengthRange(c []any) (lo, hi int64, err error) {
	bad := errInvalidSignature("Invalid content-length-range condition")
	if len(c) != 3 {
		return 0, 0, bad
	}
	var n [2]int64
	for i, v := range c[1:] {
		var ok bool
		if n[i], ok = metaInt(map[string]any{"n": v}, "n"); !ok {
			return 0, 0, bad
		}
	}
	if n[0] > n[1] {
		return 0, 0, bad
	}
	return n[0], n[1], nil
}

// sizeRange is the file size the policy allows; the last condition counts.
func (a *amzSignature) sizeRange() (lo, hi int64) {
	hi = 1 << 62
	if p, err := a.parsePolicy(); err == nil {
		for _, c := range p.Conditions {
			if l, ok := c.([]any); ok {
				if op, _ := first(l).(string); strings.EqualFold(op, "content-length-range") {
					lo, hi, _ = lengthRange(l)
				}
			}
		}
	}
	return lo, hi
}

// chunkReader decodes aws-chunked bodies and checks the signature of every
// chunk. Data is handed out before its signature is known to be right, so
// callers must not keep anything when Read fails.
type chunkReader struct {
	br       *bufio.Reader
	a        *amzSignature
	signed   bool
	trailers bool
	max      int64
	left     int64
	sum      hash.Hash
	sig      string // of the current chunk
	prev     string
	inChunk  bool
	done     bool
	err      error
}

func newChunkReader(r io.Reader, a *amzSignature, algorithm string) (*chunkReader, error) {
	c := &chunkReader{br: bufio.NewReaderSize(r, 32<<10), a: a, signed: true, max: maxSignedChunk, prev: a.signature}
	switch algorithm {
	case "STREAMING-UNSIGNED-PAYLOAD-TRAILER":
		c.signed, c.trailers, c.max = false, true, maxPart
	case "STREAMING-AWS4-HMAC-SHA256-PAYLOAD":
	case "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER":
		c.trailers = true
	default:
		return nil, errInvalidRequest("Invalid streaming algorithm: " + algorithm)
	}
	return c, nil
}

func (c *chunkReader) Read(p []byte) (int, error) {
	for c.err == nil {
		if c.done {
			c.err = io.EOF
			if _, err := c.br.ReadByte(); err == nil {
				c.err = errInvalidRequest("Unexpected data after final chunk")
			}
			break
		}
		if !c.inChunk {
			c.err = c.header()
			continue
		}
		if c.left == 0 {
			c.err = c.footer()
			continue
		}
		if len(p) == 0 {
			return 0, nil
		}
		n, err := c.br.Read(p[:min(int64(len(p)), c.left)])
		if n > 0 {
			c.left -= int64(n)
			if c.sum != nil {
				c.sum.Write(p[:n])
			}
			return n, nil
		}
		if err == io.EOF {
			err = errInvalidRequest("Unexpected end of chunk data")
		}
		c.err = err
	}
	return 0, c.err
}

var (
	chunkSizeRe = regexp.MustCompile(`^[0-9a-fA-F]{1,13}$`)
	chunkSigRe  = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

func errLargerThan(what string, n int64) *Error {
	return newErr(413, "EntityTooLarge", "Payload too large", fmt.Sprintf("The %s exceeded %d bytes", what, n))
}

func (c *chunkReader) line(limit int) (string, error) {
	var line []byte
	for {
		b, err := c.br.ReadByte()
		if err != nil {
			return string(line), err
		}
		if line = append(line, b); b == '\n' && bytes.HasSuffix(line, []byte("\r\n")) {
			return string(line[:len(line)-2]), nil
		}
		if len(line) > limit+1 {
			return "", errLargerThan("chunk header", int64(limit))
		}
	}
}

func (c *chunkReader) header() error {
	line, err := c.line(256)
	if err == io.EOF {
		if line == "" {
			return errInvalidRequest("Missing final chunk")
		}
		return errInvalidRequest("Incomplete chunk header")
	}
	if err != nil {
		return err
	}
	size, sig, has := strings.Cut(line, ";chunk-signature=")
	switch {
	case has && (!chunkSizeRe.MatchString(size) || !chunkSigRe.MatchString(sig)):
		return errInvalidRequest("Invalid chunk header")
	case !chunkSizeRe.MatchString(size):
		return errInvalidRequest("Invalid chunk size")
	case !has && c.signed:
		return errInvalidSignature("Missing chunk signature")
	}
	if c.left, err = strconv.ParseInt(size, 16, 64); err != nil {
		return errInvalidRequest("Invalid chunk size")
	}
	if c.left > c.max {
		return errLargerThan("chunk", c.max)
	}
	c.inChunk, c.sig, c.sum = true, sig, nil
	if c.signed {
		c.sum = sha256.New()
	}
	if c.left == 0 {
		c.done = true
		if err := c.verify(); err != nil || !c.trailers {
			if err == nil {
				err = c.crlf()
			}
			return err
		}
		return c.trailer()
	}
	return nil
}

func (c *chunkReader) footer() error {
	c.inChunk = false
	if err := c.crlf(); err != nil {
		return err
	}
	return c.verify()
}

func (c *chunkReader) crlf() error {
	var b [2]byte
	if _, err := io.ReadFull(c.br, b[:]); err != nil || string(b[:]) != "\r\n" {
		return errInvalidRequest("Missing CRLF after chunk data")
	}
	return nil
}

func (c *chunkReader) verify() error {
	if !c.signed {
		return nil
	}
	s := sigAlgorithm + "-PAYLOAD\n" + c.a.date + "\n" + c.a.day + "/" + c.a.region + "/" + c.a.service + "/aws4_request\n" +
		c.prev + "\n" + emptySHA256 + "\n" + hex.EncodeToString(c.sum.Sum(nil))
	got, _ := hex.DecodeString(c.sig)
	if !hmac.Equal(got, hmacSHA(c.a.key, s)) {
		return newErr(403, "SignatureDoesNotMatch", "", msgSigMismatch)
	}
	c.prev = c.sig
	return nil
}

func (c *chunkReader) trailer() error {
	for total := 0; ; {
		line, err := c.line(maxTrailer)
		if err != nil {
			if err == io.EOF {
				err = errInvalidRequest("Incomplete trailer section")
			}
			return err
		}
		if line == "" {
			return nil
		}
		if total += len(line) + 2; total > maxTrailer {
			return errLargerThan("chunk trailer", maxTrailer)
		}
	}
}

// exactReader demands the number of bytes the client announced.
type exactReader struct {
	r        io.Reader
	min, max int64
	n        int64
}

func (e *exactReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if e.n += int64(n); e.n > e.max {
		return 0, errTooLarge("object")
	}
	if err == io.EOF && e.n < e.min {
		return n, newErr(400, "EntityTooSmall", "Payload too small", "The object is smaller than the minimum allowed size")
	}
	return n, err
}

// signAWS signs an outgoing request with an unsigned payload hash.
func signAWS(r *http.Request, access, secret, region, payload string, now time.Time) {
	date := now.UTC().Format(amzDate)
	r.Header.Set("X-Amz-Date", date)
	r.Header.Set("X-Amz-Content-Sha256", payload)
	names := []string{"host"}
	for k := range r.Header {
		if k = strings.ToLower(k); strings.HasPrefix(k, "x-amz-") || k == "content-type" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	var lines strings.Builder
	for _, n := range names {
		v := r.Header.Get(n)
		if n == "host" {
			v = r.URL.Host
		}
		lines.WriteString(n + ":" + spacesRe.ReplaceAllString(strings.TrimSpace(v), " ") + "\n")
	}
	signed := strings.Join(names, ";")
	scope := date[:8] + "/" + region + "/s3/aws4_request"
	canonical := r.Method + "\n" + r.URL.EscapedPath() + "\n" + canonicalQuery(r.URL.Query()) + "\n" + lines.String() + "\n" + signed + "\n" + payload
	sig := hex.EncodeToString(hmacSHA(signingKey(secret, date[:8], region, "s3"), stringToSign(date, scope, canonical)))
	r.Header.Set("Authorization", sigAlgorithm+" Credential="+access+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
}
