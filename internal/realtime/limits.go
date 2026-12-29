package realtime

import (
	"os"
	"strconv"
	"sync"
	"time"
)

// limits holds the self-hosting defaults of the original. Every value can be
// changed with the environment variable the original uses for it.
type limits struct {
	maxUsers, maxChannels, maxJoins      int
	maxPayload                           int
	presenceCalls                        int
	presenceWindow                       time.Duration
	replayMax                            int
	channelBackoff, connectBackoff       time.Duration
	tokenThrottle, idle, noChannel       time.Duration
	maxChanges, maxRecordBytes           int
	poll                                 time.Duration
	publication                          string
	maxFrame, maxPresenceKey, queueBytes int
	queueLen                             int
}

func loadLimits() limits {
	n := func(name string, def int) int {
		if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v >= 0 {
			return v
		}
		return def
	}
	ms := func(name string, def int) time.Duration { return time.Duration(n(name, def)) * time.Millisecond }
	return limits{
		maxUsers:       n("TENANT_MAX_CONCURRENT_USERS", 200),
		maxChannels:    n("TENANT_MAX_CHANNELS_PER_CLIENT", 100),
		maxJoins:       n("TENANT_MAX_JOINS_PER_SECOND", 100),
		maxPayload:     n("TENANT_MAX_PAYLOAD_SIZE_IN_KB", 3000)*1000 + 500,
		presenceCalls:  n("CLIENT_PRESENCE_MAX_CALLS", 5),
		presenceWindow: ms("CLIENT_PRESENCE_WINDOW_MS", 30_000),
		replayMax:      n("BROADCAST_REPLAY_MAX_MESSAGES", 100),
		channelBackoff: ms("CHANNEL_ERROR_BACKOFF_MS", 5000),
		connectBackoff: ms("CONNECT_ERROR_BACKOFF_MS", 2000),
		tokenThrottle:  ms("ACCESS_TOKEN_THROTTLE_MS", 10_000),
		idle:           60 * time.Second,
		noChannel:      ms("NO_CHANNEL_TIMEOUT_IN_MS", 600_000),
		maxChanges:     100,
		maxRecordBytes: 1 << 20,
		poll:           100 * time.Millisecond,
		publication:    "supabase_realtime",
		maxFrame:       5_000_000,
		maxPresenceKey: 1024,
		queueBytes:     32 << 20,
		queueLen:       10_000,
	}
}

// bucket is a token bucket.
type bucket struct {
	mu     sync.Mutex
	tokens float64
	last   time.Time
}

// take takes one token from a bucket that holds burst tokens and gets rate
// new ones per second.
func (b *bucket) take(rate, burst float64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if b.last.IsZero() {
		b.tokens = burst
	} else {
		b.tokens = min(burst, b.tokens+now.Sub(b.last).Seconds()*rate)
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
