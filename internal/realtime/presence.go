package realtime

import (
	"strings"
)

func (c *channel) handlePresence(m message) {
	p, _ := decodeAny(m.payload).(map[string]any)
	event, _ := p["event"].(string)
	if event == "" {
		c.reply(m, "ok", struct{}{})
		return
	}
	lim := c.s.srv.lim
	if !c.presence.take(float64(lim.presenceCalls)/lim.presenceWindow.Seconds(), float64(lim.presenceCalls)) {
		c.shutdown("Client presence rate limit exceeded")
		return
	}
	hub := c.s.srv.hub
	switch strings.ToLower(event) {
	case "track":
		payload, isMap := p["payload"].(map[string]any)
		if _, has := p["payload"]; has && !isMap {
			c.reply(m, "error", map[string]string{"reason": "Presence track payload must be a map"})
			return
		}
		if !c.mayTrack() {
			c.reply(m, "error", struct{}{})
			return
		}
		if len(m.payload) > lim.maxPayload {
			c.shutdown("Track message size exceeded")
			return
		}
		if !c.presenceOn {
			// Tracking turns presence on; the client then needs the whole state.
			c.presenceOn = true
			if c.key.private {
				hub.setPresenceRead(c.key, c, c.presenceRead == allowed)
			}
			hub.track(c.key, c, c.presenceKey, payload)
			if !c.key.private || c.presenceRead == allowed {
				c.pushPresence()
			}
		} else {
			hub.track(c.key, c, c.presenceKey, payload)
		}
		c.reply(m, "ok", struct{}{})
	case "untrack":
		hub.untrack(c.key, c)
		c.reply(m, "ok", struct{}{})
	default:
		c.reply(m, "error", struct{}{})
	}
}

// mayTrack asks the presence policies of a private channel once per token.
func (c *channel) mayTrack() bool {
	if !c.key.private {
		return true
	}
	if c.presenceWrite == unchecked {
		var read []string
		if c.presenceRead == unchecked {
			read = []string{"presence"}
		}
		r, w, err := c.s.srv.authorize(c.s.ctx, c.id, c.s.headers, c.name, read, []string{"presence"})
		if err != nil {
			return false
		}
		if len(r) > 0 {
			c.presenceRead = r[0]
		}
		c.presenceWrite = w[0]
	}
	return c.presenceWrite == allowed
}
