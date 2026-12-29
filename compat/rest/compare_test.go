//go:build compat

// Package rest compares internal/rest with the official PostgREST v14.18:
// the same requests go to both, and status, headers and body must be equal.
package rest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

type header = [2]string

type testCase struct {
	Spec    string          `json:"spec"`
	Name    string          `json:"name"`
	Config  string          `json:"config"`
	Method  string          `json:"method"`
	Path    string          `json:"path"`
	Headers []header        `json:"headers"`
	Body    json.RawMessage `json:"body"` // a string, or {"file": name}
}

func (c testCase) String() string {
	s := c.Spec + "/" + c.Name + ": " + c.Method + " " + c.Path
	for _, h := range c.Headers {
		v := h[1]
		if len(v) > 80 {
			v = v[:80] + "…"
		}
		s += "\n    " + h[0] + ": " + v
	}
	if len(c.Body) > 2 {
		s += "\n    " + clip(string(c.Body), 300)
	}
	return s
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

type answer struct {
	status int
	header http.Header
	body   []byte
}

var client = &http.Client{
	Timeout:       30 * time.Second,
	Transport:     &http.Transport{DisableCompression: true, MaxIdleConnsPerHost: 4},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func send(base string, c testCase, extra ...header) (answer, error) {
	var body []byte
	var text string
	var file struct{ File string }
	switch {
	case len(c.Body) == 0:
	case json.Unmarshal(c.Body, &text) == nil:
		body = []byte(text)
	case json.Unmarshal(c.Body, &file) == nil:
		var err error
		if body, err = os.ReadFile("testdata/" + file.File); err != nil {
			return answer{}, err
		}
	}
	req, err := http.NewRequest(c.Method, base+escape(c.Path), bytes.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("User-Agent", "compat")
	for _, h := range append(c.Headers, extra...) {
		req.Header.Add(h[0], h[1])
	}
	res, err := client.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return answer{res.StatusCode, res.Header, b}, err
}

// escape encodes what a URL cannot carry but the specs contain.
func escape(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if c := p[i]; c <= ' ' || c >= 127 || strings.IndexByte("\"<>\\^`{|}#", c) >= 0 {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// Headers that belong to the server, the gateway or the moment.
var ignored = map[string]bool{"Date": true, "Server": true, "Connection": true, "Transfer-Encoding": true, "Server-Timing": true,
	"X-Envoy-Upstream-Service-Time": true, "Content-Security-Policy": true, "Retry-After": true, "Vary": true}

func headers(h http.Header, gateway bool) map[string]string {
	out := map[string]string{}
	for k, v := range h {
		if ignored[k] || gateway && strings.HasPrefix(k, "Access-Control-") {
			continue
		}
		v = append([]string(nil), v...)
		sort.Strings(v)
		out[k] = strings.Join(v, " | ")
	}
	return out
}

func diff(want, got answer, gateway bool) string {
	var d []string
	if want.status != got.status {
		d = append(d, fmt.Sprintf("status: official %d, ours %d", want.status, got.status))
	}
	same := sameBody(want.body, got.body)
	if !same {
		d = append(d, "body: official "+clip(string(want.body), 900)+"\n        ours     "+clip(string(got.body), 900))
	}
	if !same {
		if x, ok := decode(want.body); ok {
			if y, ok := decode(got.body); ok {
				d = append(d, jsonDiff("$", x, y, nil)...)
			}
		}
	}
	w, g := headers(want.header, gateway), headers(got.header, gateway)
	if same && !bytes.Equal(want.body, got.body) {
		// Equal JSON in another notation has another length.
		delete(w, "Content-Length")
		delete(g, "Content-Length")
	}
	if len(want.body)+len(got.body) == 0 && w["Content-Length"] == "" && g["Content-Length"] == "0" {
		delete(g, "Content-Length") // official: an empty chunked body
	}
	if !reflect.DeepEqual(w, g) {
		names := map[string]bool{}
		for k := range w {
			names[k] = true
		}
		for k := range g {
			names[k] = true
		}
		for k := range names {
			if w[k] != g[k] {
				d = append(d, fmt.Sprintf("%s: official %q, ours %q", k, w[k], g[k]))
			}
		}
	}
	return strings.Join(d, "\n      ")
}

func sameBody(a, b []byte) bool {
	if bytes.Equal(a, b) {
		return true
	}
	x, okx := decode(a)
	y, oky := decode(b)
	return okx && oky && reflect.DeepEqual(x, y)
}

// jsonDiff lists the first few places where two documents differ.
func jsonDiff(at string, a, b any, out []string) []string {
	if len(out) >= 8 || reflect.DeepEqual(a, b) {
		return out
	}
	if x, ok := a.(map[string]any); ok {
		if y, ok := b.(map[string]any); ok {
			for k := range x {
				out = jsonDiff(at+"."+k, x[k], y[k], out)
			}
			for k := range y {
				if _, ok := x[k]; !ok {
					out = jsonDiff(at+"."+k, nil, y[k], out)
				}
			}
			return out
		}
	}
	if x, ok := a.([]any); ok {
		if y, ok := b.([]any); ok && len(x) == len(y) {
			for i := range x {
				out = jsonDiff(fmt.Sprintf("%s[%d]", at, i), x[i], y[i], out)
			}
			return out
		}
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return append(out, at+": official "+clip(string(x), 200)+", ours "+clip(string(y), 200))
}

func decode(b []byte) (v any, ok bool) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return v, d.Decode(&v) == nil
}

// tally reports how many cases agree, by group.
type tally struct{ pass, fail map[string]int }

func newTally() *tally { return &tally{map[string]int{}, map[string]int{}} }

func (y *tally) check(t *testing.T, c testCase, official, ours string, gateway bool, normalise func(*answer), extra ...header) {
	t.Helper()
	want, err := send(official, c, extra...)
	if err != nil {
		t.Fatalf("official: %v", err)
	}
	got, err := send(ours, c, extra...)
	if err != nil {
		t.Fatalf("ours: %v", err)
	}
	if normalise != nil {
		normalise(&want)
		normalise(&got)
	}
	if d := diff(want, got, gateway); d != "" {
		y.fail[c.Spec]++
		t.Errorf("%s\n      %s", c, d)
		return
	}
	y.pass[c.Spec]++
}

func (y *tally) report(t *testing.T) {
	names := map[string]bool{}
	pass, fail := 0, 0
	for k, n := range y.pass {
		names[k] = true
		pass += n
	}
	for k, n := range y.fail {
		names[k] = true
		fail += n
	}
	var ks []string
	for k := range names {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	for _, k := range ks {
		t.Logf("%-28s %4d equal %4d different", k, y.pass[k], y.fail[k])
	}
	t.Logf("%-28s %4d equal %4d different", "total", pass, fail)
}
