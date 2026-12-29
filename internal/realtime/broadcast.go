package realtime

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
)

const maxTTL = 72 * 60 * 60 // seconds a stored broadcast is kept

func (c *channel) handleBroadcast(m message) {
	fail := func(code string) {
		if c.ack {
			c.reply(m, "error", map[string]string{"error": code})
		}
	}
	srv := c.s.srv
	store := 0
	if c.key.private {
		if m.user != nil {
			meta, _ := decodeAny(m.user.meta).(map[string]any)
			var ok bool
			if store, ok = parsePersist(meta["persist"]); !ok {
				fail("persistence_invalid_ttl")
				return
			}
		}
		if err := c.checkBroadcastWrite(store > 0); err != "" {
			fail(err)
			return
		}
	}
	msg := broadcast{json: m.payload}
	size := len(m.payload)
	if m.user != nil {
		u := *m.user
		size, u.meta = len(u.payload), nil
		msg = broadcast{user: &u}
	}
	if size > srv.lim.maxPayload {
		fail("payload_size_exceeded")
		return
	}
	from := c
	if c.self {
		from = nil
	}
	srv.hub.publish(c.key, msg, from)

	if store > 0 {
		switch {
		case c.broadcastStore != allowed:
			fail("persistence_unauthorized")
		case !c.s.persist.take(50, 500):
			fail("persistence_rate_limit")
		default:
			// The insert may take a while; the channel goes on meanwhile.
			go func() {
				id, err := srv.store(c.name, m.user, store)
				if err != nil {
					srv.log.Error("could not store a broadcast", "error", err)
				}
				c.post(func() {
					if c.ended {
						return
					}
					if err != nil {
						fail("persistence_failed")
					} else if c.ack {
						c.reply(m, "ok", map[string]string{"id": id})
					}
				})
			}()
		}
		return
	}
	if c.ack {
		c.reply(m, "ok", struct{}{})
	}
}

// checkBroadcastWrite asks the write policies once per token and returns the
// error code for the client.
func (c *channel) checkBroadcastWrite(store bool) string {
	var ext []string
	if c.broadcastWrite == unchecked {
		ext = append(ext, "broadcast")
	}
	if store && c.broadcastStore == unchecked {
		ext = append(ext, "persistence")
	}
	if len(ext) > 0 {
		_, w, err := c.s.srv.authorize(c.s.ctx, c.id, c.s.headers, c.name, nil, ext)
		if err != nil {
			return "unable_to_handle_broadcast"
		}
		for i, e := range ext {
			if e == "broadcast" {
				c.broadcastWrite = w[i]
			} else {
				c.broadcastStore = w[i]
			}
		}
	}
	if c.broadcastWrite != allowed {
		return "unauthorized"
	}
	return ""
}

// parsePersist returns for how many seconds to store a message, 0 for not.
func parsePersist(v any) (ttl int, ok bool) {
	switch v := v.(type) {
	case nil:
		return 0, true
	case bool:
		if v {
			return maxTTL, true
		}
		return 0, true
	case string:
		switch v {
		case "true":
			return maxTTL, true
		case "false":
			return 0, true
		}
	case map[string]any:
		var s string
		switch t := v["ttl"].(type) {
		case nil:
			return maxTTL, true
		case string:
			s = t
		case json.Number:
			s = t.String()
		}
		n, err := strconv.Atoi(s)
		return n, err == nil && n > 0 && n <= maxTTL
	}
	return 0, false
}

// store keeps a broadcast for replay. It was already delivered, so it must
// not come back through replication.
func (s *server) store(topic string, u *userBroadcast, ttl int) (string, error) {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	id := uuid.NewString()
	var text *string
	var bin []byte
	if u.isJSON {
		p := string(u.payload)
		text = &p
	} else if bin = u.payload; bin == nil {
		bin = []byte{}
	}
	_, err := s.pool.Exec(ctx, `insert into realtime.messages
		(id, topic, event, payload, binary_payload, expires_at, inserted_at, updated_at, extension, private, skip_broadcast)
		select $1::uuid, $2, $3, $4::text::jsonb, $5::bytea, n + make_interval(secs => $6), n, n, 'broadcast', true, true
		from (select timezone('utc', clock_timestamp()) as n) t`, id, topic, u.event, text, bin, float64(ttl))
	return id, err
}

// replay loads the stored messages that a join asks for.
func (c *channel) replay(cfg joinConfig) (frames []frame, ids map[string]bool, cerr *clientError) {
	if !cfg.hasReplay {
		return nil, nil, nil
	}
	const code = "UnableToReplayMessages"
	if !cfg.private {
		return nil, nil, &clientError{code, "Replay is not allowed for public channels"}
	}
	if c.broadcastRead != allowed {
		return nil, nil, &clientError{"Unauthorized", "You do not have permissions to read from this Channel topic: " + c.name}
	}
	integer := func(name string, def int64) (int64, bool) {
		v, has := cfg.replay[name]
		if !has || v == nil {
			return def, true
		}
		n, _ := v.(json.Number)
		i, err := n.Int64()
		return i, err == nil
	}
	since, ok1 := integer("since", 0)
	limit, ok2 := integer("limit", 25)
	if cfg.replay == nil || !ok1 || !ok2 || since > 253402300799999 || since < -62167219200000 {
		return nil, nil, &clientError{code, "Replay params are not valid"}
	}
	srv := c.s.srv
	if srv.lite != nil {
		return nil, nil, &clientError{code, "Replay is not supported in SQLite mode"}
	}
	ctx, cancel := context.WithTimeout(c.s.ctx, 5*time.Second)
	defer cancel()
	rows, err := srv.pool.Query(ctx, `select id::text, event, payload::text, binary_payload from realtime.messages
		where topic = $1 and private and extension = 'broadcast'
		  and inserted_at >= $2 and inserted_at < timezone('utc', now()) + interval '1 minute'
		  and coalesce(expires_at, 'infinity'::timestamp) > timezone('utc', now())
		order by inserted_at desc limit $3`, c.name, time.UnixMilli(since).UTC(), min(max(limit, 1), int64(srv.lim.replayMax)))
	if err == nil {
		defer rows.Close()
		ids = map[string]bool{}
		for rows.Next() {
			var id string
			var event, payload *string
			var bin []byte
			if err = rows.Scan(&id, &event, &payload, &bin); err != nil {
				break
			}
			ids[id] = true
			if event == nil {
				event = new(string)
			}
			p := []byte("null")
			if payload != nil {
				p = []byte(*payload)
			}
			meta := encode(map[string]any{"replayed": true, "id": id})
			if bin != nil {
				u := userBroadcast{event: *event, meta: meta, payload: bin}
				frames = append(frames, u.frame(c.s.v2, c.topic))
				continue
			}
			frames = append(frames, textFrame(c.s.v2, c.joinRef, nil, c.topic, "broadcast", broadcastPayload(*event, p, meta)))
		}
		if err == nil {
			err = rows.Err()
		}
	}
	if err != nil {
		srv.log.Error("could not replay messages", "error", err)
		return nil, nil, &clientError{code, "Realtime was unable to replay messages"}
	}
	slices.Reverse(frames)
	return frames, ids, nil
}
