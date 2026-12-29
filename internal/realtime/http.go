package realtime

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxBody = 8_000_000

// bearer checks the token of an HTTP request and answers 401 without one.
func (s *server) bearer(w http.ResponseWriter, r *http.Request) *identity {
	token := r.Header.Get("Apikey")
	if scheme, t, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "bearer") {
		token = strings.TrimSpace(t)
	}
	id, err := s.verify(token)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Unauthorized"})
		return nil
	}
	return id
}

// body reads the request; without a known type it is empty.
func body(w http.ResponseWriter, r *http.Request) (data []byte, typ string, ok bool) {
	typ, _, _ = mime.ParseMediaType(r.Header.Get("Content-Type"))
	if strings.HasSuffix(typ, "+json") {
		typ = "application/json"
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeText(w, http.StatusRequestEntityTooLarge)
		return nil, "", false
	}
	if typ == "application/json" {
		if len(bytes.TrimSpace(data)) == 0 {
			data = []byte("{}")
		} else if !json.Valid(data) || !utf8.Valid(data) {
			writeText(w, http.StatusBadRequest)
			return nil, "", false
		}
	}
	return data, typ, true
}

func invalid(w http.ResponseWriter, errors any) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"errors": errors})
}

// serveBatch handles POST /api/broadcast.
func (s *server) serveBatch(w http.ResponseWriter, r *http.Request) {
	data, typ, ok := body(w, r)
	if !ok {
		return
	}
	id := s.bearer(w, r)
	if id == nil {
		return
	}
	var in struct {
		Messages *json.RawMessage `json:"messages"`
	}
	if typ == "application/json" {
		var fields map[string]json.RawMessage
		json.Unmarshal(data, &fields)
		if m, has := fields["messages"]; has {
			in.Messages = &m
		}
	}
	list, problem := messageList(in.Messages)
	if problem != "" {
		invalid(w, map[string][]string{"messages": {problem}})
		return
	}
	type item struct {
		key topicKey
		msg broadcast
	}
	var items []item
	problems, bad := make([]map[string][]string, len(list)), false
	for i, m := range list {
		problems[i] = map[string][]string{}
		add := func(field, msg string) {
			problems[i][field] = append(problems[i][field], msg)
			bad = true
		}
		text := func(field string) string {
			var v string
			switch raw := m[field]; {
			case isNull(raw):
				add(field, "can't be blank")
			case !jsonString(raw, &v):
				add(field, "is invalid")
			case strings.TrimSpace(v) == "":
				add(field, "can't be blank")
			}
			return v
		}
		topic, event := text("topic"), text("event")
		payload := bytes.TrimSpace(m["payload"])
		switch {
		case isNull(payload):
			add("payload", "can't be blank")
		case payload[0] != '{':
			add("payload", "is invalid")
		case len(payload) > s.lim.maxPayload:
			add("payload", "Payload size exceeds tenant limit")
		}
		private := false
		switch strings.Trim(string(m["private"]), `"`) {
		case "true", "1":
			private = true
		case "", "null", "false", "0":
		default:
			add("private", "is invalid")
		}
		var meta []byte
		if raw := m["id"]; !isNull(raw) {
			var v string
			if jsonString(raw, &v) {
				meta = encode(map[string]string{"id": v})
			}
		}
		items = append(items, item{topicKey{topic, private}, broadcast{json: broadcastPayload(event, payload, meta)}})
	}
	if bad {
		invalid(w, map[string]any{"messages": problems})
		return
	}
	// A private topic without permission is dropped silently.
	may := map[string]bool{}
	headers := xHeaders(r.Header)
	for _, it := range items {
		if it.key.private {
			ok, checked := may[it.key.name]
			if !checked {
				_, write, err := s.authorize(r.Context(), id, headers, it.key.name, nil, []string{"broadcast"})
				ok = err == nil && write[0] == allowed
				may[it.key.name] = ok
			}
			if !ok {
				continue
			}
		}
		s.hub.publish(it.key, it.msg, nil)
	}
	accepted(w)
}

func accepted(w http.ResponseWriter) {
	w.Header()["Content-Type"] = nil
	w.WriteHeader(http.StatusAccepted)
}

// messageList accepts a list or, like Ecto, an object with indexes as keys.
func messageList(raw *json.RawMessage) ([]map[string]json.RawMessage, string) {
	const blank, wrong = "can't be blank", "is invalid"
	if raw == nil {
		return nil, blank
	}
	var list []map[string]json.RawMessage
	var object map[string]map[string]json.RawMessage
	switch {
	case isNull(*raw):
		return nil, wrong
	case json.Unmarshal(*raw, &list) == nil:
	case json.Unmarshal(*raw, &object) == nil:
		for i := range len(object) {
			m, ok := object[strconv.Itoa(i)]
			if !ok {
				return nil, wrong
			}
			list = append(list, m)
		}
	default:
		return nil, wrong
	}
	for _, m := range list {
		if m == nil {
			return nil, wrong
		}
	}
	if len(list) == 0 {
		return nil, blank
	}
	return list, ""
}

// serveSingle handles POST /api/broadcast/:topic/events/:event.
func (s *server) serveSingle(w http.ResponseWriter, r *http.Request) {
	data, typ, ok := body(w, r)
	if !ok {
		return
	}
	id := s.bearer(w, r)
	if id == nil {
		return
	}
	if typ != "application/json" && typ != "application/octet-stream" {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "Unsupported Media Type. Use application/json or application/octet-stream"})
		return
	}
	q := r.URL.Query()
	var option any
	if q.Has("persist") {
		option = q.Get("persist")
	}
	if q.Has("persist[ttl]") {
		option = map[string]any{"ttl": q.Get("persist[ttl]")}
	}
	ttl, valid := parsePersist(option)
	if !valid {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "persist ttl must be a positive integer of seconds from 1 to " + strconv.Itoa(maxTTL)})
		return
	}
	u := &userBroadcast{event: r.PathValue("event"), isJSON: typ == "application/json", payload: data}
	key := topicKey{r.PathValue("topic"), q.Get("private") == "true"}
	problems := map[string][]string{}
	if strings.TrimSpace(key.name) == "" {
		problems["topic"] = []string{"can't be blank"}
	}
	if strings.TrimSpace(u.event) == "" {
		problems["event"] = []string{"can't be blank"}
	}
	if len(data) > s.lim.maxPayload {
		problems["payload"] = []string{"Payload size exceeds tenant limit"}
	}
	if ttl > 0 && !key.private {
		problems["persist"] = []string{"can only be used on private channels"}
	}
	if len(problems) > 0 {
		invalid(w, problems)
		return
	}
	mayStore := false
	if key.private {
		ext := []string{"broadcast"}
		if ttl > 0 {
			ext = append(ext, "persistence")
		}
		_, write, err := s.authorize(r.Context(), id, xHeaders(r.Header), key.name, nil, ext)
		if err != nil {
			status, msg := http.StatusUnprocessableEntity, "Tenant database unavailable"
			switch {
			case err == errPool:
				status, msg = http.StatusTooManyRequests, "Connection pool exhausted"
			case err == errPolicy:
				msg = "RLS policy error"
			case err == errPartition:
				msg = "Missing messages partition"
			case err.code == "QueryCanceled":
				msg = "Query canceled"
			}
			writeJSON(w, status, map[string]string{"message": msg})
			return
		}
		if write[0] != allowed {
			writeJSON(w, http.StatusForbidden, map[string]string{"message": "Unauthorized"})
			return
		}
		mayStore = ttl > 0 && write[1] == allowed
	}
	s.hub.publish(key, broadcast{user: u}, nil)
	if mayStore {
		go func() {
			if _, err := s.store(key.name, u, ttl); err != nil {
				s.log.Error("could not store a broadcast", "error", err)
			}
		}()
	}
	accepted(w)
}
