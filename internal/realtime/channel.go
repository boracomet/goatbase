package realtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// channel is one joined topic of a socket. Everything it does runs in order
// on a goroutine that only lives while there is work, so the fields below the
// mailbox need no lock.
type channel struct {
	s       *socket
	topic   string // with the realtime: prefix
	name    string
	joinRef json.RawMessage
	quit    chan struct{} // closed when the channel has to end
	done    chan struct{} // closed when it ended
	once    sync.Once

	mu      sync.Mutex
	mailbox []func()
	running bool

	ended           bool
	key             topicKey
	id              *identity
	token           string
	ack, self       bool
	presenceKey     string
	presenceOn      bool
	presence        bucket
	broadcastRead   policy
	broadcastWrite  policy
	broadcastStore  policy
	presenceRead    policy
	presenceWrite   policy
	expiry          *time.Timer
	refreshed       time.Time
	pending         string // a token that waits for the throttle window
	bindings        []*binding
	subscribeCancel context.CancelFunc
	holdsStream     bool
}

func newChannel(s *socket, m message) *channel {
	return &channel{s: s, topic: m.topic, name: strings.TrimPrefix(m.topic, "realtime:"), joinRef: m.joinRef,
		quit: make(chan struct{}), done: make(chan struct{})}
}

// post runs f after everything that was posted before and returns the number
// of waiting functions.
func (c *channel) post(f func()) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mailbox = append(c.mailbox, f)
	if !c.running {
		c.running = true
		go c.run()
	}
	return len(c.mailbox)
}

func (c *channel) run() {
	for {
		c.mu.Lock()
		work := c.mailbox
		c.mailbox = nil
		if len(work) == 0 {
			c.running = false
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()
		for _, f := range work {
			f()
		}
	}
}

// stop ends the channel from outside.
func (c *channel) stop() {
	c.once.Do(func() { close(c.quit) })
	c.post(func() { c.end(true) })
}

// end frees what the channel holds. An error reply to a join is not followed
// by a close event.
func (c *channel) end(closeEvent bool) {
	if c.ended {
		return
	}
	c.ended = true
	c.once.Do(func() { close(c.quit) })
	srv := c.s.srv
	srv.hub.leave(c.key, c)
	if c.subscribeCancel != nil {
		c.subscribeCancel()
	}
	if len(c.bindings) > 0 {
		srv.cdc.unsubscribe(c.bindings)
	}
	if c.expiry != nil {
		c.expiry.Stop()
	}
	if c.holdsStream {
		srv.stream.release()
	}
	if closeEvent {
		c.s.send(textFrame(c.s.v2, c.joinRef, c.joinRef, c.topic, "phx_close", []byte("{}")))
	}
	c.s.forget(c)
	close(c.done)
}

func (c *channel) push(event string, payload []byte) {
	c.s.send(textFrame(c.s.v2, c.joinRef, nil, c.topic, event, payload))
}

func (c *channel) system(extension, status, msg string) {
	c.push("system", encode(map[string]string{"extension": extension, "status": status, "message": msg, "channel": c.name}))
}

// shutdown tells the client why the channel ends.
func (c *channel) shutdown(msg string) {
	c.system("system", "error", msg)
	c.end(true)
}

func (c *channel) reply(m message, status string, response any) {
	c.s.reply(c.joinRef, m.ref, c.topic, status, encode(response))
}

// joinConfig is what a client asks for. Wrong types fall back to the defaults.
type joinConfig struct {
	legacy      bool // no config: the topic names the table to listen to
	ack, self   bool
	private     bool
	presenceKey string
	presenceOn  bool
	replay      map[string]any
	hasReplay   bool
	streamReady bool
	changes     []map[string]any
	wait        time.Duration
}

func parseJoin(payload json.RawMessage) (cfg joinConfig, token string, ok bool) {
	p, _ := decodeAny(payload).(map[string]any)
	if token, _ = p["user_token"].(string); token == "" {
		token, _ = p["access_token"].(string)
	}
	raw, has := p["config"]
	if !has {
		cfg.legacy = true
		return cfg, token, true
	}
	c, isMap := raw.(map[string]any)
	if !isMap && raw != nil {
		return cfg, token, false
	}
	b, _ := c["broadcast"].(map[string]any)
	cfg.ack, cfg.self = flexBool(b["ack"]), flexBool(b["self"])
	cfg.streamReady = flexBool(b["replication_ready"])
	if r, has := b["replay"]; has && r != nil {
		cfg.replay, cfg.hasReplay = nil, true
		cfg.replay, _ = r.(map[string]any)
	}
	pr, _ := c["presence"].(map[string]any)
	switch k := pr["key"].(type) {
	case string:
		cfg.presenceKey = k
	case json.Number:
		cfg.presenceKey = k.String()
	case bool:
		cfg.presenceKey = strconv.FormatBool(k)
	}
	cfg.presenceOn = flexBool(pr["enabled"])
	cfg.private = flexBool(c["private"])
	list, _ := c["postgres_changes"].([]any)
	for _, v := range list {
		if m, ok := v.(map[string]any); ok {
			cfg.changes = append(cfg.changes, m)
		}
	}
	if o, _ := c["postgres_changes_options"].(map[string]any); flexBool(o["wait"]) {
		cfg.wait = 15 * time.Second
		if n, ok := number(o["timeout"]); ok && n > 0 {
			cfg.wait = min(time.Duration(n)*time.Millisecond, time.Minute)
		}
	}
	return cfg, token, true
}

func decodeAny(b []byte) any {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return nil
	}
	return v
}

func flexBool(v any) bool {
	switch v := v.(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true")
	}
	return false
}

// join handles phx_join. count is the number of channels of the socket.
func (c *channel) join(m message, count int) {
	select {
	case <-c.quit:
		return
	default:
	}
	err := c.tryJoin(m, count)
	if err == nil {
		return
	}
	// The delay keeps broken clients from joining in a tight loop.
	select {
	case <-time.After(c.s.srv.lim.channelBackoff):
	case <-c.quit:
		return
	}
	c.reply(m, "error", map[string]string{"reason": err.Error()})
	c.end(false)
}

func (c *channel) tryJoin(m message, count int) *clientError {
	srv := c.s.srv
	if c.name == "" {
		return &clientError{"TopicNameRequired", "You must provide a topic name"}
	}
	cfg, token, ok := parseJoin(m.payload)
	if !ok {
		return errUnknown
	}
	c.ack, c.self = cfg.ack, cfg.self
	c.presenceOn, c.presenceKey = cfg.presenceOn, cfg.presenceKey
	c.key = topicKey{c.name, cfg.private}
	if c.presenceKey == "" {
		c.presenceKey = uuid.Must(uuid.NewUUID()).String()
	}
	if n := len(c.presenceKey); n > srv.lim.maxPresenceKey {
		return &clientError{"PresenceKeyTooLarge", fmt.Sprintf("Presence key is %d bytes, the maximum is %d bytes", n, srv.lim.maxPresenceKey)}
	}
	rate := float64(max(srv.lim.maxJoins, int(srv.sockets.Load())))
	if !srv.joins.take(rate, 60*rate) {
		return &clientError{"JoinsRateLimitReached", "Too many joins per second"}
	}
	if count > srv.lim.maxChannels {
		return &clientError{"ChannelRateLimitReached", "Too many channels"}
	}
	if token == "" || strings.HasPrefix(token, "sb_") {
		token = c.s.token
	}
	id, cerr := srv.verify(token)
	if cerr != nil {
		return cerr
	}
	c.id, c.token = id, token
	if cerr := c.checkRead(); cerr != nil {
		return cerr
	}
	replay, ids, cerr := c.replay(cfg)
	if cerr != nil {
		return cerr
	}

	if cfg.legacy {
		if p := legacyChange(c.name); p != nil {
			cfg.changes = []map[string]any{p}
		}
	}
	response := make([]map[string]any, 0, len(cfg.changes))
	for _, p := range cfg.changes {
		b := newBinding(srv, c, p, cfg.legacy)
		c.bindings = append(c.bindings, b)
		p := cloneMap(p)
		p["id"] = b.hash
		response = append(response, p)
	}
	if cfg.wait > 0 && len(c.bindings) > 0 {
		if cerr := c.waitForChanges(cfg.wait); cerr != nil {
			return cerr
		}
	}
	// Messages sent from the database arrive through logical replication,
	// which only runs while there are channels.
	c.holdsStream = true
	ready := srv.stream.acquire(c.quit, 2*time.Second)

	srv.hub.join(c.key, c, &subscription{presence: c.presenceRead != denied, replayed: ids}, func() {
		c.reply(m, "ok", map[string]any{"postgres_changes": response})
	})
	if c.presenceOn && c.presenceRead != denied {
		c.pushPresence()
	}
	for _, f := range replay {
		c.s.send(f)
	}
	c.watchExpiry()
	if cfg.streamReady {
		if !ready {
			ready = srv.stream.wait(c.quit, 15*time.Second)
		}
		if !ready {
			c.shutdown("Replication connection was not established in time")
			return nil
		}
		c.system("system", "ok", "Replication connection established")
	}
	if len(c.bindings) > 0 {
		if cfg.wait > 0 {
			c.system("postgres_changes", "ok", "Subscribed to PostgreSQL")
		} else {
			c.subscribeChanges(0)
		}
	}
	return nil
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (c *channel) pushPresence() {
	c.s.srv.hub.presenceState(c.key, c, func(state json.RawMessage) { c.push("presence_state", state) })
}

// checkRead fails when a private channel may not be read with the token.
func (c *channel) checkRead() *clientError {
	c.broadcastRead, c.presenceRead = unchecked, unchecked
	c.broadcastWrite, c.presenceWrite, c.broadcastStore = unchecked, unchecked, unchecked
	if !c.key.private {
		return nil
	}
	ext := []string{"broadcast"}
	if c.presenceOn {
		ext = append(ext, "presence")
	}
	r, _, err := c.s.srv.authorize(c.s.ctx, c.id, c.s.headers, c.name, ext, nil)
	if err == errPolicy {
		r, err = make([]policy, len(ext)), nil // a role or policy that fails allows nothing
	}
	if err != nil {
		return err
	}
	c.broadcastRead = r[0]
	if len(r) > 1 {
		c.presenceRead = r[1]
	}
	if c.broadcastRead != allowed && c.presenceRead != allowed {
		return &clientError{"Unauthorized", "You do not have permissions to read from this Channel topic: " + c.name}
	}
	return nil
}

// watchExpiry ends the channel when its token expires.
func (c *channel) watchExpiry() {
	if c.expiry != nil {
		c.expiry.Stop()
	}
	id := c.id
	d := time.Until(id.exp)
	c.expiry = time.AfterFunc(max(d, 0), func() {
		c.post(func() {
			if !c.ended && c.id == id {
				c.shutdown(fmt.Sprintf("Token has expired %d seconds ago", max(0, time.Now().Unix()-id.exp.Unix())))
			}
		})
	})
}

func (c *channel) handle(m message) {
	if c.ended {
		c.s.unmatched(m)
		return
	}
	switch m.event {
	case "phx_leave":
		c.reply(m, "ok", struct{}{})
		c.end(true)
	case "broadcast":
		c.handleBroadcast(m)
	case "presence":
		c.handlePresence(m)
	case "access_token":
		c.handleToken(m)
	}
}

// handleToken takes a fresh token. The first one is applied at once, later
// ones at most once per throttle window.
func (c *channel) handleToken(m message) {
	p, _ := decodeAny(m.payload).(map[string]any)
	token, _ := p["access_token"].(string)
	if token == "" || strings.HasPrefix(token, "sb_") || token == c.token || token == c.pending {
		return
	}
	throttle := c.s.srv.lim.tokenThrottle
	wait := throttle - time.Since(c.refreshed)
	if c.refreshed.IsZero() || wait <= 0 {
		c.applyToken(token)
		return
	}
	if c.pending == "" {
		time.AfterFunc(wait, func() {
			c.post(func() {
				if !c.ended && c.pending != "" {
					c.applyToken(c.pending)
				}
			})
		})
	}
	c.pending = token
}

func (c *channel) applyToken(token string) {
	c.token, c.pending, c.refreshed = token, "", time.Now()
	id, err := c.s.srv.verify(token)
	if err != nil {
		c.shutdown(err.msg)
		return
	}
	hadBroadcast, hadPresence := c.broadcastRead, c.presenceRead
	c.id = id
	if err := c.checkRead(); err != nil {
		c.shutdown(err.msg)
		return
	}
	if (hadBroadcast == allowed && c.broadcastRead == denied) || (hadPresence == allowed && c.presenceRead == denied) {
		c.shutdown("You do not have permissions to read from this Channel topic: " + c.name)
		return
	}
	if hadPresence == denied && c.presenceRead == allowed {
		c.pushPresence()
	}
	c.watchExpiry()
	if len(c.bindings) > 0 {
		c.subscribeChanges(time.Second + rand.N(2*time.Second))
	}
}

// subscribeChanges registers the postgres_changes bindings after the delay,
// with retries, and tells the client the result.
func (c *channel) subscribeChanges(delay time.Duration) {
	if c.subscribeCancel != nil {
		c.subscribeCancel()
	}
	ctx, cancel := context.WithCancel(c.s.ctx)
	c.subscribeCancel = cancel
	claims := string(encode(c.id.claims))
	bindings := c.bindings
	go func() {
		for {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return
			}
			err := c.s.srv.cdc.subscribe(ctx, bindings, claims)
			var bad *subscribeError
			permanent := errors.As(err, &bad)
			if err != nil && !permanent {
				if ctx.Err() == nil {
					c.s.srv.log.Warn("postgres_changes subscribe failed, retrying", "error", err)
				}
				delay = 5*time.Second + rand.N(5*time.Second)
				continue
			}
			c.post(func() {
				if c.ended || ctx.Err() != nil {
					return
				}
				if permanent {
					c.system("postgres_changes", "error", bad.Error())
				} else {
					c.system("postgres_changes", "ok", "Subscribed to PostgreSQL")
				}
			})
			return
		}
	}()
}

// waitForChanges subscribes before the join is answered.
func (c *channel) waitForChanges(timeout time.Duration) *clientError {
	ctx, cancel := context.WithTimeout(c.s.ctx, timeout)
	defer cancel()
	claims := string(encode(c.id.claims))
	for {
		err := c.s.srv.cdc.subscribe(ctx, c.bindings, claims)
		var bad *subscribeError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &bad):
			return &clientError{"RealtimeDisabledForConfiguration", bad.Error()}
		}
		select {
		case <-ctx.Done():
			return &clientError{"PostgresChangesSubscribeTimeout", fmt.Sprintf("Timed out after %dms waiting for the postgres_changes subscription", timeout.Milliseconds())}
		case <-c.quit:
			return errUnknown
		case <-time.After(100*time.Millisecond + rand.N(900*time.Millisecond)):
		}
	}
}
