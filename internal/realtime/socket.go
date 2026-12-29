package realtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// socket is one websocket connection. It has one goroutine that reads; the
// one that writes only lives while there is something to send.
type socket struct {
	srv     *server
	ws      *websocket.Conn
	v2      bool
	token   string // the apikey, used by channels that bring no token
	headers json.RawMessage
	ctx     context.Context
	cancel  context.CancelFunc
	idle    *time.Timer // closes a silent connection
	empty   *time.Timer // closes a connection without channels
	persist bucket

	mu       sync.Mutex
	channels map[string]*channel
	queue    []frame
	queued   int // bytes
	writing  bool
	closed   bool
}

func (s *server) serveWebsocket(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v2 := false
	switch vsn := q.Get("vsn"); {
	case strings.HasPrefix(vsn, "1.0."):
	case strings.HasPrefix(vsn, "2.0."):
		v2 = true
	default:
		w.Header()["Content-Type"] = nil
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if !headerHas(r.Header, "Connection", "upgrade") {
		b, _ := json.Marshal(r.Header.Values("Connection"))
		if len(r.Header.Values("Connection")) == 0 {
			b = []byte("[]")
		}
		w.Header()["Content-Type"] = nil
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "'connection' header must contain 'upgrade', got %s", b)
		return
	}
	token := r.Header.Get("X-Api-Key")
	if token == "" {
		token = q.Get("apikey")
	}
	if token == "" {
		token = r.Header.Get("Apikey")
	}
	fail := func(status int, msg string) {
		select {
		case <-time.After(s.lim.connectBackoff):
		case <-r.Context().Done():
		}
		writeJSON(w, status, map[string]string{"error": msg})
	}
	if token == "" {
		fail(http.StatusUnauthorized, "API key is missing")
		return
	}
	if _, err := s.verify(token); err != nil {
		msg := err.msg
		if strings.HasPrefix(msg, "Token has expired") {
			msg = "Token has expired"
		}
		fail(http.StatusUnauthorized, msg)
		return
	}
	if n := s.sockets.Add(1); int(n) > s.lim.maxUsers {
		s.sockets.Add(-1)
		fail(http.StatusTooManyRequests, "Too many connected users")
		return
	}
	c := &socket{srv: s, v2: v2, token: token, headers: xHeaders(r.Header)}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // the API is meant for other origins
		CompressionMode:    websocket.CompressionDisabled,
		OnPingReceived: func(context.Context, []byte) bool {
			c.idle.Reset(s.lim.idle)
			return true
		},
	})
	if err != nil {
		s.sockets.Add(-1)
		return
	}
	ws.SetReadLimit(int64(s.lim.maxFrame))
	c.ws = ws
	c.ctx, c.cancel = context.WithCancel(s.ctx)
	c.idle = time.AfterFunc(s.lim.idle, func() { ws.Close(websocket.StatusNormalClosure, "") })
	c.empty = time.AfterFunc(s.lim.noChannel, func() { ws.Close(websocket.StatusGoingAway, "No channels joined") })
	// Returning from the handler frees everything net/http and the router hold
	// for the request.
	go c.read()
}

func headerHas(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, p := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(p), token) {
				return true
			}
		}
	}
	return false
}

func (s *socket) read() {
	defer s.shutdown()
	for {
		typ, b, err := s.ws.Read(s.ctx)
		if err != nil {
			return
		}
		s.idle.Reset(s.srv.lim.idle)
		if m, ok := decode(s.v2, typ, b); ok {
			s.dispatch(m)
		}
	}
}

// shutdown closes the connection and ends its channels.
func (s *socket) shutdown() {
	s.cancel()
	s.idle.Stop()
	s.mu.Lock()
	s.closed, s.queue = true, nil
	s.empty.Stop()
	channels := s.channels
	s.channels = nil
	s.mu.Unlock()
	s.ws.CloseNow()
	for _, c := range channels {
		c.stop()
	}
	s.srv.sockets.Add(-1)
}

func (s *socket) dispatch(m message) {
	if m.topic == "phoenix" && m.event == "heartbeat" {
		s.reply(nil, m.ref, m.topic, "ok", []byte("{}"))
		return
	}
	s.mu.Lock()
	c := s.channels[m.topic]
	if m.event == "phx_join" && strings.HasPrefix(m.topic, "realtime:") && !s.closed {
		old := c
		c = newChannel(s, m)
		if s.channels == nil {
			s.channels = map[string]*channel{}
		}
		s.channels[m.topic] = c
		n := len(s.channels)
		s.empty.Stop()
		s.mu.Unlock()
		if old != nil {
			old.stop()
		}
		c.post(func() {
			if old != nil {
				<-old.done
			}
			c.join(m, n)
		})
		return
	}
	s.mu.Unlock()
	if c == nil {
		s.unmatched(m)
		return
	}
	if !isNull(m.joinRef) && string(m.joinRef) != string(orNull(c.joinRef)) {
		return // from an older join of the topic
	}
	if c.post(func() { c.handle(m) }) > 256 {
		// The client is faster than its channel: read on when it caught up.
		wait := make(chan struct{})
		c.post(func() { close(wait) })
		<-wait
	}
}

// unmatched answers a message for a topic that is not joined.
func (s *socket) unmatched(m message) {
	if m.event == "phx_leave" {
		s.reply(m.joinRef, m.ref, m.topic, "ok", []byte("{}"))
		return
	}
	s.reply(nil, m.ref, m.topic, "error", []byte(`{"reason":"unmatched topic"}`))
}

// forget removes an ended channel.
func (s *socket) forget(c *channel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.channels[c.topic] == c {
		delete(s.channels, c.topic)
	}
	if len(s.channels) == 0 && !s.closed {
		s.empty.Reset(s.srv.lim.noChannel)
	}
}

func (s *socket) reply(joinRef, ref json.RawMessage, topic, status string, response []byte) {
	s.send(replyFrame(s.v2, joinRef, ref, topic, status, response))
}

// send queues a frame and never blocks. A client that does not read fast
// enough to keep its queue within bounds is disconnected.
func (s *socket) send(f frame) {
	if len(f.data) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if len(s.queue) >= s.srv.lim.queueLen || (s.queued > 0 && s.queued+len(f.data) > s.srv.lim.queueBytes) {
		s.closed, s.queue = true, nil
		s.srv.log.Warn("realtime client is too slow, disconnecting it")
		s.cancel()
		return
	}
	s.queue = append(s.queue, f)
	s.queued += len(f.data)
	if !s.writing {
		s.writing = true
		go s.write()
	}
}

func (s *socket) write() {
	for {
		s.mu.Lock()
		batch := s.queue
		s.queue = nil
		if len(batch) == 0 {
			s.writing = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		for _, f := range batch {
			ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
			err := s.ws.Write(ctx, f.typ, f.data)
			cancel()
			if err != nil {
				s.cancel()
				return
			}
			s.mu.Lock()
			s.queued -= len(f.data)
			s.mu.Unlock()
		}
	}
}
