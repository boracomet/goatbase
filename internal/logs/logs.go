// Package logs keeps the latest API requests in memory for the dashboard.
// Nothing is written to disk, and keys, tokens and bodies are never recorded.
package logs

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

type Entry struct {
	ID                                   uint64
	Time                                 time.Time
	Service                              string // rest, auth, storage, realtime, functions, graphql, pg
	Method, Path, Query, IP, Agent, Code string
	Status                               int
	Size                                 int
	Duration                             time.Duration
}

type Buffer struct {
	mu   sync.Mutex
	ring []Entry
	next uint64
}

// New keeps the last n requests; n <= 0 turns logging off (nil).
func New(n int) *Buffer {
	if n <= 0 {
		return nil
	}
	return &Buffer{ring: make([]Entry, 0, min(n, 1<<20))}
}

func (b *Buffer) add(e Entry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next++
	e.ID = b.next
	if len(b.ring) < cap(b.ring) {
		b.ring = append(b.ring, e)
	} else {
		b.ring[(b.next-1)%uint64(len(b.ring))] = e
	}
}

// List returns the newest entries first, at most max of those that match.
func (b *Buffer) List(max int, match func(*Entry) bool) []Entry {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Entry
	n := uint64(len(b.ring))
	for i := uint64(0); i < n && len(out) < max; i++ {
		if e := &b.ring[(b.next-1-i)%n]; match(e) {
			out = append(out, *e)
		}
	}
	return out
}

func clip(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "") + "…"
	}
	return s
}

// Middleware records requests to the services; the dashboard is left out.
func (b *Buffer) Middleware(c *gin.Context) {
	path := c.Request.URL.Path
	svc, rest, ok := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if b == nil || !ok && svc != "pg" || svc != "pg" && !strings.HasPrefix(rest, "v1") {
		return
	}
	e := Entry{Time: time.Now(), Service: svc, Method: c.Request.Method, Path: clip(path, 500), IP: c.ClientIP(), Agent: clip(c.Request.UserAgent(), 200)}
	if svc == "rest" { // filters help to find a slow request; elsewhere the query can hold tokens
		if q, err := url.ParseQuery(c.Request.URL.RawQuery); err == nil {
			q.Del("apikey")
			e.Query, _ = url.QueryUnescape(clip(q.Encode(), 500))
		}
	}
	defer func() {
		e.Duration, e.Status, e.Size = time.Since(e.Time), c.Writer.Status(), max(c.Writer.Size(), 0)
		if strings.EqualFold(c.GetHeader("Upgrade"), "websocket") && e.Status == http.StatusOK {
			e.Status = http.StatusSwitchingProtocols
		}
		h := c.Writer.Header()
		for _, k := range []string{"X-Sb-Error-Code", "Sb-Error-Code"} {
			if v := h.Get(k); v != "" {
				e.Code = clip(v, 80)
			}
		}
		b.add(e)
	}()
	c.Next()
}

func (e *Entry) Took() string {
	return strconv.FormatFloat(float64(e.Duration.Microseconds())/1000, 'f', 1, 64) + " ms"
}
