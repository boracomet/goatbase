package realtime

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
)

// stream delivers what is written to realtime.messages, by realtime.send for
// example. It follows the table through logical replication, but only while
// there are channels that could receive something.
type stream struct {
	s *server

	mu      sync.Mutex
	users   int
	freed   time.Time // when the last channel ended
	running bool
	isReady bool
	ready   chan struct{}
}

const (
	streamLinger      = 5 * time.Minute
	streamPublication = "supabase_realtime_messages_publication"
)

func newStream(s *server) *stream { return &stream{s: s, ready: make(chan struct{})} }

// acquire counts a channel and waits up to d for the replication to run, so
// that no message sent after the join is lost.
func (r *stream) acquire(quit <-chan struct{}, d time.Duration) bool {
	r.mu.Lock()
	r.users++
	if !r.running {
		r.running = true
		go r.run()
	}
	r.mu.Unlock()
	return r.wait(quit, d)
}

func (r *stream) wait(quit <-chan struct{}, d time.Duration) bool {
	r.mu.Lock()
	ready, ok := r.ready, r.isReady
	r.mu.Unlock()
	if ok {
		return true
	}
	select {
	case <-ready:
		return true
	case <-time.After(d):
	case <-quit:
	}
	return false
}

func (r *stream) release() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.users--
	r.freed = time.Now()
}

func (r *stream) idle() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.users == 0 && time.Since(r.freed) > streamLinger
}

func (r *stream) run() {
	backoff := time.Second
	for {
		started := time.Now()
		err := r.session()
		r.mu.Lock()
		if r.isReady {
			r.isReady, r.ready = false, make(chan struct{})
		}
		if r.s.ctx.Err() != nil || (errors.Is(err, errIdle) && r.users == 0) {
			r.running = false
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
		if errors.Is(err, errIdle) {
			continue
		}
		r.s.log.Error("following realtime.messages failed, retrying", "error", err)
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		select {
		case <-time.After(backoff):
		case <-r.s.ctx.Done():
		}
		backoff = min(2*backoff, 30*time.Second)
	}
}

// ensurePublication creates the publication, or replaces one that would send
// other rows.
func (s *server) ensurePublication(ctx context.Context) error {
	var valid bool
	err := s.pool.QueryRow(ctx, `select count(*) = 1 and coalesce(bool_and(t.schemaname = 'realtime' and t.tablename = 'messages'
			and p.pubinsert and not p.pubupdate and not p.pubdelete and not p.pubtruncate and p.pubviaroot
			and t.rowfilter is not distinct from '(NOT skip_broadcast)'), false)
		from pg_publication_tables t join pg_publication p on p.pubname = t.pubname where t.pubname = $1`, streamPublication).Scan(&valid)
	if err != nil || valid {
		return err
	}
	_, err = s.pool.Exec(ctx, "drop publication if exists "+streamPublication)
	if err == nil {
		_, err = s.pool.Exec(ctx, "create publication "+streamPublication+" for table realtime.messages where (not skip_broadcast) with (publish = 'insert', publish_via_partition_root = true)")
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "42710" {
		return nil // another server was faster
	}
	return err
}

func (r *stream) session() error {
	ctx := r.s.ctx
	if err := r.s.ensurePublication(ctx); err != nil {
		return err
	}
	cfg, err := pgconn.ParseConfig(r.s.dsn("realtime_replication_connection"))
	if err != nil {
		return err
	}
	cfg.RuntimeParams["replication"] = "database"
	conn, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		conn.Close(ctx) // also drops the temporary slot
	}()
	slot := r.s.slotName("supabase_realtime_messages_replication_slot")
	if _, err := conn.Exec(ctx, "CREATE_REPLICATION_SLOT "+slot+" TEMPORARY LOGICAL pgoutput NOEXPORT_SNAPSHOT").ReadAll(); err != nil {
		return err
	}
	conn.Frontend().Send(&pgproto3.Query{String: "START_REPLICATION SLOT " + slot + " LOGICAL 0/0 (proto_version '2', publication_names '" + streamPublication + "')"})
	if err := conn.Frontend().Flush(); err != nil {
		return err
	}

	relations := map[uint32][]string{}
	var position uint64
	next := time.Now().Add(10 * time.Second)
	for {
		if !time.Now().Before(next) {
			if r.idle() {
				return errIdle
			}
			if err := confirm(conn, position); err != nil {
				return err
			}
			next = time.Now().Add(10 * time.Second)
		}
		wait, cancel := context.WithDeadline(ctx, next)
		msg, err := conn.ReceiveMessage(wait)
		cancel()
		if err != nil {
			if pgconn.Timeout(err) && ctx.Err() == nil {
				continue
			}
			return err
		}
		switch msg := msg.(type) {
		case *pgproto3.CopyBothResponse:
			r.mu.Lock()
			r.isReady = true
			close(r.ready)
			r.mu.Unlock()
		case *pgproto3.ErrorResponse:
			return pgconn.ErrorResponseToPgError(msg)
		case *pgproto3.CopyData:
			d := msg.Data
			switch {
			case len(d) >= 18 && d[0] == 'k': // keepalive
				position = max(position, binary.BigEndian.Uint64(d[1:]))
				if d[17] == 1 {
					next = time.Now()
				}
			case len(d) > 25 && d[0] == 'w': // data
				position = max(position, binary.BigEndian.Uint64(d[1:]))
				if err := r.change(relations, d[25:]); err != nil {
					return err
				}
			}
		}
	}
}

// confirm reports what was received, so the server can recycle its log.
func confirm(conn *pgconn.PgConn, position uint64) error {
	b := make([]byte, 0, 34)
	b = append(b, 'r')
	for range 3 {
		b = binary.BigEndian.AppendUint64(b, position)
	}
	epoch := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	b = binary.BigEndian.AppendUint64(b, uint64(time.Since(epoch).Microseconds()))
	b = append(b, 0)
	conn.Frontend().Send(&pgproto3.CopyData{Data: b})
	return conn.Frontend().Flush()
}

// reader reads pgoutput messages.
type reader struct {
	b   []byte
	bad bool
}

func (r *reader) take(n int) []byte {
	if n < 0 || n > len(r.b) {
		r.bad = true
		return make([]byte, max(0, min(n, 8)))
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

func (r *reader) byte() byte     { return r.take(1)[0] }
func (r *reader) uint16() int    { return int(binary.BigEndian.Uint16(r.take(2))) }
func (r *reader) uint32() uint32 { return binary.BigEndian.Uint32(r.take(4)) }

func (r *reader) string() string {
	i := strings.IndexByte(string(r.b), 0)
	if i < 0 {
		r.bad = true
		return ""
	}
	s := string(r.b[:i])
	r.b = r.b[i+1:]
	return s
}

// change handles one pgoutput message: relations describe the columns of the
// inserts that follow them.
func (r *stream) change(relations map[uint32][]string, data []byte) error {
	in := &reader{b: data[1:]}
	switch data[0] {
	case 'R':
		id := in.uint32()
		in.string()
		in.string()
		in.byte()
		columns := make([]string, in.uint16())
		for i := range columns {
			in.byte()
			columns[i] = in.string()
			in.take(8)
		}
		if in.bad {
			return errors.New("malformed relation message")
		}
		relations[id] = columns
	case 'I':
		columns := relations[in.uint32()]
		in.byte()
		n := in.uint16()
		row := make(map[string]string, n)
		for i := 0; i < n && !in.bad; i++ {
			if in.byte() != 't' {
				continue // null
			}
			v := in.take(int(in.uint32()))
			if i < len(columns) {
				row[columns[i]] = string(v)
			}
		}
		if in.bad || columns == nil {
			return fmt.Errorf("malformed insert message")
		}
		r.deliver(row)
	}
	return nil
}

func (r *stream) deliver(row map[string]string) {
	event, hasEvent := row["event"]
	payload, isJSON := row["payload"]
	bin, isBinary := row["binary_payload"]
	if row["skip_broadcast"] == "t" || !hasEvent || !(isJSON || isBinary) {
		return
	}
	u := &userBroadcast{event: event, meta: encode(map[string]string{"id": row["id"]}), isJSON: isJSON, payload: []byte(payload)}
	if !isJSON {
		u.payload, _ = hex.DecodeString(strings.TrimPrefix(bin, `\x`))
	}
	r.s.hub.publish(topicKey{row["topic"], row["private"] == "t"}, broadcast{id: row["id"], user: u}, nil)
}
