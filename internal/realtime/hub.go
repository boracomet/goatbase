package realtime

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"sync"
)

// hub connects the channels that joined the same topic. Public and private
// channels of one name never hear each other.
type hub struct {
	mu     sync.RWMutex
	topics map[topicKey]*topic
}

type topicKey struct {
	name    string
	private bool
}

type topic struct {
	mu       sync.Mutex
	subs     map[*channel]*subscription
	presence map[string][]*meta // by presence key, in the order they came
}

type subscription struct {
	presence bool            // may see presence messages
	replayed map[string]bool // messages the client already has
}

// meta is what one channel tracks.
type meta struct {
	owner    *channel
	ref, old string
	payload  map[string]any
}

// broadcast is a message for a topic: json is the payload of a broadcast
// event, and user a broadcast in the binary format of V2.
type broadcast struct {
	id   string
	json []byte
	user *userBroadcast
}

func newHub() *hub { return &hub{topics: map[topicKey]*topic{}} }

// join subscribes the channel. joined runs before any message is delivered.
func (h *hub) join(k topicKey, c *channel, s *subscription, joined func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.topics[k]
	if t == nil {
		t = &topic{subs: map[*channel]*subscription{}}
		h.topics[k] = t
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.subs[c] = s
	joined()
}

func (h *hub) leave(k topicKey, c *channel) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.topics[k]
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.subs[c] == nil {
		return
	}
	delete(t.subs, c)
	t.untrack(k, c)
	if len(t.subs) == 0 {
		delete(h.topics, k)
	}
}

func (h *hub) topic(k topicKey) *topic {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.topics[k]
}

// publish sends to all channels of the topic except from.
func (h *hub) publish(k topicKey, m broadcast, from *channel) {
	t := h.topic(k)
	if t == nil {
		return
	}
	full := "realtime:" + k.name
	var cache [2]*frame // one encoding per protocol version
	t.mu.Lock()
	defer t.mu.Unlock()
	for c, s := range t.subs {
		if c == from || (m.id != "" && s.replayed[m.id]) {
			continue
		}
		v := 0
		if c.s.v2 {
			v = 1
		}
		if cache[v] == nil {
			var f frame
			if m.user != nil {
				f = m.user.frame(c.s.v2, full)
			} else {
				f = textFrame(c.s.v2, nil, nil, full, "broadcast", m.json)
			}
			cache[v] = &f
		}
		c.s.send(*cache[v])
	}
}

// presenceState lets the channel see presence and passes the current state
// to state while no change can slip in between.
func (h *hub) presenceState(k topicKey, c *channel, state func(json.RawMessage)) {
	t := h.topic(k)
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := t.subs[c]; s != nil {
		s.presence = true
		state(t.state())
	}
}

func (h *hub) setPresenceRead(k topicKey, c *channel, allowed bool) {
	if t := h.topic(k); t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		if s := t.subs[c]; s != nil {
			s.presence = allowed
		}
	}
}

// track adds or changes what the channel shows under key.
func (h *hub) track(k topicKey, c *channel, key string, payload map[string]any) {
	t := h.topic(k)
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.subs[c] == nil {
		return
	}
	for i, m := range t.presence[key] {
		if m.owner != c {
			continue
		}
		if reflect.DeepEqual(m.payload, payload) {
			return
		}
		n := &meta{owner: c, ref: newRef(), old: m.ref, payload: payload}
		t.presence[key][i] = n
		t.diff(k, metas{key: {n}}, metas{key: {m}})
		return
	}
	n := &meta{owner: c, ref: newRef(), payload: payload}
	if t.presence == nil {
		t.presence = map[string][]*meta{}
	}
	t.presence[key] = append(t.presence[key], n)
	t.diff(k, metas{key: {n}}, metas{})
}

func (h *hub) untrack(k topicKey, c *channel) {
	if t := h.topic(k); t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.untrack(k, c)
	}
}

func (t *topic) untrack(k topicKey, c *channel) {
	key := c.presenceKey
	for i, m := range t.presence[key] {
		if m.owner != c {
			continue
		}
		if len(t.presence[key]) == 1 {
			delete(t.presence, key)
		} else {
			t.presence[key] = append(t.presence[key][:i:i], t.presence[key][i+1:]...)
		}
		t.diff(k, metas{}, metas{key: {m}})
		return
	}
}

// metas is encoded like Phoenix.Presence: {"key": {"metas": [...]}}.
type metas map[string][]*meta

func (m metas) MarshalJSON() ([]byte, error) {
	type entry struct {
		Metas []*meta `json:"metas"`
	}
	out := make(map[string]entry, len(m))
	for k, v := range m {
		out[k] = entry{v}
	}
	return json.Marshal(out)
}

func (m *meta) MarshalJSON() ([]byte, error) {
	out := make(map[string]any, len(m.payload)+2)
	for k, v := range m.payload {
		out[k] = v
	}
	out["phx_ref"] = m.ref
	if m.old != "" {
		out["phx_ref_prev"] = m.old
	}
	return json.Marshal(out)
}

func (t *topic) state() json.RawMessage { return encode(metas(t.presence)) }

func (t *topic) diff(k topicKey, joins, leaves metas) {
	var cache [2]*frame
	for c, s := range t.subs {
		if !s.presence {
			continue
		}
		v := 0
		if c.s.v2 {
			v = 1
		}
		if cache[v] == nil {
			f := textFrame(c.s.v2, nil, nil, "realtime:"+k.name, "presence_diff",
				encode(map[string]metas{"joins": joins, "leaves": leaves}))
			cache[v] = &f
		}
		c.s.send(*cache[v])
	}
}

func newRef() string {
	var b [12]byte
	rand.Read(b[:])
	return base64.URLEncoding.EncodeToString(b[:])
}
