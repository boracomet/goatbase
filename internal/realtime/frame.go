package realtime

import (
	"bytes"
	"encoding/json"
	"unicode/utf8"

	"github.com/coder/websocket"
)

// message is a frame from a client. Refs are kept as the JSON they came as.
type message struct {
	joinRef, ref json.RawMessage
	topic, event string
	payload      json.RawMessage
	user         *userBroadcast // set for the binary broadcasts of V2
}

// userBroadcast is a broadcast whose payload is passed on untouched.
type userBroadcast struct {
	event   string
	meta    []byte // JSON or empty
	isJSON  bool
	payload []byte
}

// frame is an encoded frame for a client. No data means nothing is sent.
type frame struct {
	typ  websocket.MessageType
	data []byte
}

var null = json.RawMessage("null")

func orNull(r json.RawMessage) json.RawMessage {
	if len(r) == 0 {
		return null
	}
	return r
}

func isNull(r json.RawMessage) bool { return len(r) == 0 || string(r) == "null" }

// decode parses a client frame; ok is false for malformed ones.
func decode(v2 bool, typ websocket.MessageType, b []byte) (m message, ok bool) {
	if typ == websocket.MessageBinary {
		if !v2 {
			return m, false
		}
		return decodeBinary(b)
	}
	if !utf8.Valid(b) {
		return m, false
	}
	if v2 {
		var parts []json.RawMessage
		if json.Unmarshal(b, &parts) != nil || len(parts) != 5 {
			return m, false
		}
		m.joinRef, m.ref, m.payload = parts[0], parts[1], parts[4]
		if !jsonString(parts[2], &m.topic) || !jsonString(parts[3], &m.event) {
			return m, false
		}
		return m, true
	}
	var o struct {
		JoinRef json.RawMessage `json:"join_ref"`
		Ref     json.RawMessage `json:"ref"`
		Topic   json.RawMessage `json:"topic"`
		Event   json.RawMessage `json:"event"`
		Payload json.RawMessage `json:"payload"`
	}
	if json.Unmarshal(b, &o) != nil || o.Ref == nil || o.Payload == nil {
		return m, false
	}
	m.joinRef, m.ref, m.payload = o.JoinRef, o.Ref, o.Payload
	return m, jsonString(o.Topic, &m.topic) && jsonString(o.Event, &m.event)
}

func jsonString(r json.RawMessage, s *string) bool {
	return len(r) > 0 && r[0] == '"' && json.Unmarshal(r, s) == nil
}

// decodeBinary parses the binary pushes of V2: kind 0 is a push of any event
// and kind 3 a user broadcast.
func decodeBinary(b []byte) (m message, ok bool) {
	var head int
	switch {
	case len(b) >= 5 && b[0] == 0:
		head = 5
	case len(b) >= 7 && b[0] == 3:
		head = 7
	default:
		return m, false
	}
	sizes, rest := b[1:head], b[head:]
	ok = true
	next := func(i int) []byte {
		n := int(sizes[i])
		if n > len(rest) {
			ok = false
			return nil
		}
		v := rest[:n]
		rest = rest[n:]
		return v
	}
	ref := func(v []byte) json.RawMessage {
		if len(v) == 0 {
			return null
		}
		return quote(string(v))
	}
	m.joinRef, m.ref = ref(next(0)), ref(next(1))
	m.topic, m.event = string(next(2)), string(next(3))
	if b[0] == 0 {
		m.user = &userBroadcast{event: m.event, payload: rest}
		return m, ok && utf8.ValidString(m.topic) && utf8.ValidString(m.event)
	}
	m.user = &userBroadcast{event: m.event, meta: next(4), isJSON: sizes[5] == 1, payload: rest}
	m.event = "broadcast"
	return m, ok && utf8.ValidString(m.topic) && utf8.ValidString(m.user.event)
}

// quote encodes a JSON string.
func quote(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

func encode(v any) json.RawMessage {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if e.Encode(v) != nil {
		return null
	}
	return bytes.TrimRight(b.Bytes(), "\n")
}

// textFrame encodes a message in the serializer of the client. V1 has no
// join_ref.
func textFrame(v2 bool, joinRef, ref json.RawMessage, topic, event string, payload []byte) frame {
	t, e := quote(topic), quote(event)
	joinRef, ref = orNull(joinRef), orNull(ref)
	b := make([]byte, 0, len(payload)+len(t)+len(e)+len(joinRef)+len(ref)+48)
	if v2 {
		b = append(b, '[')
		b = append(append(b, joinRef...), ',')
		b = append(append(b, ref...), ',')
		b = append(append(b, t...), ',')
		b = append(append(b, e...), ',')
		b = append(append(b, payload...), ']')
	} else {
		b = append(append(b, `{"ref":`...), ref...)
		b = append(append(b, `,"topic":`...), t...)
		b = append(append(b, `,"event":`...), e...)
		b = append(append(b, `,"payload":`...), payload...)
		b = append(b, '}')
	}
	return frame{websocket.MessageText, b}
}

func replyFrame(v2 bool, joinRef, ref json.RawMessage, topic, status string, response []byte) frame {
	p := append([]byte(`{"status":"`+status+`","response":`), response...)
	return textFrame(v2, joinRef, ref, topic, "phx_reply", append(p, '}'))
}

// frame encodes the broadcast. Some cannot be sent to every client: V1 has no
// binary payloads and V2 has one byte for the length of each field.
func (u *userBroadcast) frame(v2 bool, topic string) frame {
	if v2 {
		if len(topic) > 255 || len(u.event) > 255 || len(u.meta) > 255 {
			return frame{}
		}
		enc := byte(0)
		if u.isJSON {
			enc = 1
		}
		b := make([]byte, 0, 5+len(topic)+len(u.event)+len(u.meta)+len(u.payload))
		b = append(b, 4, byte(len(topic)), byte(len(u.event)), byte(len(u.meta)), enc)
		b = append(append(append(append(b, topic...), u.event...), u.meta...), u.payload...)
		return frame{websocket.MessageBinary, b}
	}
	if !u.isJSON || !utf8.Valid(u.payload) || !json.Valid(u.payload) {
		return frame{}
	}
	return textFrame(false, nil, nil, topic, "broadcast", broadcastPayload(u.event, u.payload, u.meta))
}

// broadcastPayload is the payload of the broadcast event.
func broadcastPayload(event string, payload, meta []byte) []byte {
	b := append([]byte(`{"type":"broadcast","event":`), quote(event)...)
	b = append(append(b, `,"payload":`...), payload...)
	if len(meta) > 0 {
		b = append(append(b, `,"meta":`...), meta...)
	}
	return append(b, '}')
}
