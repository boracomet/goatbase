package realtime

import (
	"context"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// cdc delivers postgres_changes. It polls a wal2json slot, and it does so
// only while there are subscriptions: the poller starts with the first one
// and ends a little after the last.
type cdc struct {
	s *server

	mu      sync.Mutex
	live    map[uuid.UUID]*binding
	gone    []uuid.UUID   // rows to delete
	running bool          // the poller goroutine lives
	isReady bool          // the slot exists
	ready   chan struct{} // closed when the slot exists
	emptied time.Time     // when the last subscription ended
	stopped chan struct{} // closed when the poller ended
}

const cdcLinger = 30 * time.Second

// lockClass is the first key of the advisory locks of this package. The
// second is 0 for migrations and otherwise the instance that holds it.
const lockClass = 0x676f7274

var errIdle = errors.New("no subscriptions left")

func newCDC(s *server) *cdc {
	return &cdc{s: s, live: map[uuid.UUID]*binding{}, ready: make(chan struct{})}
}

// subscribe writes the rows of the bindings and returns when changes flow.
func (d *cdc) subscribe(ctx context.Context, bs []*binding, claims string) error {
	if d.s.lite != nil {
		return d.liteSubscribe(bs, claims)
	}
	for _, b := range bs {
		if b.err != nil {
			return b.err
		}
	}
	d.mu.Lock()
	for _, b := range bs {
		b.claims = claims
		d.live[b.id] = b
	}
	if !d.running {
		d.running = true
		d.stopped = make(chan struct{})
		go d.run(d.stopped)
	}
	ready := d.ready
	d.mu.Unlock()

	select {
	case <-ready:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(15 * time.Second):
		return errors.New("the database is not ready")
	}
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	err := pgx.BeginFunc(ctx, d.s.pool, func(tx pgx.Tx) error { return insertBindings(ctx, tx, bs, claims) })

	d.mu.Lock()
	defer d.mu.Unlock()
	var bad *subscribeError
	for _, b := range bs {
		if errors.As(err, &bad) {
			d.drop(b.id)
		} else if d.live[b.id] == nil {
			d.gone = append(d.gone, b.id) // the channel ended meanwhile
		}
	}
	return err
}

func (d *cdc) unsubscribe(bs []*binding) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, b := range bs {
		if d.live[b.id] != nil {
			d.drop(b.id)
		}
	}
}

func (d *cdc) drop(id uuid.UUID) {
	delete(d.live, id)
	if d.s.lite != nil {
		return
	}
	d.gone = append(d.gone, id)
	if len(d.live) == 0 {
		d.emptied = time.Now()
	}
}

const insertSQL = `with candidates as (
	select pub.schemaname, pub.tablename from pg_publication_tables pub
	where pub.pubname = $1
	  and pub.schemaname like (case $2 when '*' then '%' else $2 end) escape ''
	  and pub.tablename like (case $3 when '*' then '%' else $3 end) escape ''
), sub_tables as (
	select format('%I.%I', c.schemaname, c.tablename)::regclass entity from candidates c
	-- An exact name selects only that table; otherwise _ and % are wildcards.
	where ($2 = '*' or c.schemaname = $2 or not exists (select 1 from candidates e where e.schemaname = $2))
	  and ($3 = '*' or c.tablename = $3 or not exists (select 1 from candidates e where e.tablename = $3))
)
insert into realtime.subscription as x (subscription_id, entity, filters, claims, action_filter, selected_columns)
select $4::text::uuid, sub_tables.entity,
	(select coalesce(array_agg(row(c, o::realtime.equality_op, v, n)::realtime.user_defined_filter), '{}'::realtime.user_defined_filter[])
	 from unnest($6::text[], $7::text[], $8::text[], $9::boolean[]) as f(c, o, v, n)),
	$5::text::jsonb, $10, $11
from sub_tables
on conflict (subscription_id, entity, realtime.filters_hash(filters), action_filter, coalesce(selected_columns, '{}'))
do update set claims = excluded.claims, created_at = now()`

func insertBindings(ctx context.Context, tx pgx.Tx, bs []*binding, claims string) error {
	const failed = "Unable to subscribe to changes with given parameters. "
	for _, b := range bs {
		n := len(b.filters)
		columns, ops, values, negates := make([]string, n), make([]string, n), make([]string, n), make([]bool, n)
		for i, f := range b.filters {
			columns[i], ops[i], values[i], negates[i] = f.column, f.op, f.value, f.negate
		}
		tag, err := tx.Exec(ctx, insertSQL, b.c.s.srv.lim.publication, b.schema, b.table, b.id.String(), claims,
			columns, ops, values, negates, b.action, b.columns)
		var pe *pgconn.PgError
		switch {
		case errors.As(err, &pe) && pe.Code != "57014" && !strings.HasPrefix(pe.Code, "08") && !strings.HasPrefix(pe.Code, "57P") && !strings.HasPrefix(pe.Code, "40"):
			return &subscribeError{failed + "An exception happened so please check your connect parameters: [" + b.describe() + "]. Exception: " + describePgError(pe)}
		case err != nil:
			return err
		case tag.RowsAffected() == 0:
			return &subscribeError{failed + "Please check Realtime is enabled for the given connect parameters: [" + b.describe() + "]"}
		}
	}
	return nil
}

// run keeps a polling session alive until the subscriptions are gone.
func (d *cdc) run(stopped chan struct{}) {
	defer close(stopped)
	backoff := time.Second
	for {
		started := time.Now()
		err := d.session()
		d.mu.Lock()
		if d.isReady {
			d.isReady, d.ready = false, make(chan struct{})
		}
		if d.s.ctx.Err() != nil || (errors.Is(err, errIdle) && len(d.live) == 0) {
			d.running = false
			d.mu.Unlock()
			return
		}
		d.mu.Unlock()
		if errors.Is(err, errIdle) {
			continue
		}
		d.s.log.Error("postgres_changes polling failed, retrying", "error", err)
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		select {
		case <-time.After(backoff):
		case <-d.s.ctx.Done():
		}
		backoff = min(2*backoff, 30*time.Second)
	}
}

func (d *cdc) session() error {
	ctx := d.s.ctx
	conn, err := pgx.Connect(ctx, d.s.dsn("realtime_rls"))
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if d.s.ctx.Err() != nil && !conn.IsClosed() {
			conn.Exec(ctx, deleteInstanceSQL, int64(d.s.instance))
		}
		conn.Close(ctx) // also drops the temporary slot
	}()
	// The lock shows other servers on this database that our rows are alive.
	if _, err := conn.Exec(ctx, "select pg_advisory_lock($1, $2)", int32(lockClass), int32(d.s.instance)); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, deleteStaleSQL, int64(lockClass)); err != nil {
		return err
	}
	slot := d.s.slotName("supabase_realtime_replication_slot")
	if _, err := conn.Exec(ctx, "select 1 from pg_create_logical_replication_slot(slot_name => $1, plugin => 'wal2json', temporary => true)", slot); err != nil {
		return err
	}
	var sync bool
	if err := conn.QueryRow(ctx, "select current_setting('synchronous_standby_names') <> ''").Scan(&sync); err != nil {
		return err
	}
	function := "realtime.list_changes"
	if sync {
		function = "realtime.list_changes_sync"
	}
	tables, err := d.tables(ctx, conn)
	if err != nil {
		return err
	}
	if err := d.restore(ctx, conn); err != nil {
		return err
	}
	d.mu.Lock()
	d.isReady = true
	close(d.ready)
	d.mu.Unlock()

	checked := time.Now()
	for {
		if err := d.deleteGone(ctx, conn); err != nil {
			return err
		}
		d.mu.Lock()
		idle := len(d.live) == 0 && time.Since(d.emptied) > cdcLinger
		d.mu.Unlock()
		if idle {
			return errIdle
		}
		if time.Since(checked) > time.Minute {
			checked = time.Now()
			now, err := d.tables(ctx, conn)
			if err != nil {
				return err
			}
			if now != tables {
				// Subscriptions to many tables may cover other ones now.
				tables = now
				if _, err := conn.Exec(ctx, deleteInstanceSQL, int64(d.s.instance)); err != nil {
					return err
				}
				if err := d.restore(ctx, conn); err != nil {
					return err
				}
				d.resubscribe()
			}
		}
		delivered, seen, err := d.poll(ctx, conn, function, slot)
		if err != nil {
			return err
		}
		var wait time.Duration
		switch {
		case delivered > 0 || seen >= int64(d.s.lim.maxChanges):
			continue
		case seen > 0:
			wait = d.s.lim.poll + 50*time.Millisecond + rand.N(50*time.Millisecond)
		default:
			wait = 5 * d.s.lim.poll
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

const (
	instanceOf        = `('x' || right(subscription_id::text, 8))::bit(32)::bigint`
	deleteInstanceSQL = `delete from realtime.subscription where ` + instanceOf + ` = $1 and subscription_id::text like '%-6762________'`
	// deleteStaleSQL deletes the rows of servers that are gone.
	deleteStaleSQL = `delete from realtime.subscription where not (subscription_id::text like '%-6762________' and exists (
		select 1 from pg_locks l where l.locktype = 'advisory' and l.classid::bigint = $1 and l.objid::bigint = ` + instanceOf + ` and l.granted
		and l.database = (select oid from pg_database where datname = current_database())))`
)

func (d *cdc) deleteGone(ctx context.Context, conn *pgx.Conn) error {
	d.mu.Lock()
	gone := d.gone
	d.gone = nil
	d.mu.Unlock()
	if len(gone) == 0 {
		return nil
	}
	ids := make([]string, len(gone))
	for i, id := range gone {
		ids[i] = id.String()
	}
	_, err := conn.Exec(ctx, "delete from realtime.subscription where subscription_id = any($1::text[]::uuid[])", ids)
	return err
}

// restore writes the rows of all subscriptions again after a reconnect.
func (d *cdc) restore(ctx context.Context, conn *pgx.Conn) error {
	type entry struct {
		b      *binding
		claims string
	}
	d.mu.Lock()
	list := make([]entry, 0, len(d.live))
	for _, b := range d.live {
		list = append(list, entry{b, b.claims})
	}
	d.mu.Unlock()
	for _, e := range list {
		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error { return insertBindings(ctx, tx, []*binding{e.b}, e.claims) })
		var bad *subscribeError
		if err != nil && !errors.As(err, &bad) {
			return err
		}
	}
	return nil
}

// resubscribe lets every channel find out what it is subscribed to now, and
// tell its client, like the original does.
func (d *cdc) resubscribe() {
	d.mu.Lock()
	defer d.mu.Unlock()
	channels := map[*channel]bool{}
	for _, b := range d.live {
		channels[b.c] = true
	}
	for c := range channels {
		c.post(func() {
			if !c.ended {
				c.subscribeChanges(time.Second + rand.N(2*time.Second))
			}
		})
	}
}

func (d *cdc) tables(ctx context.Context, conn *pgx.Conn) (s string, err error) {
	err = conn.QueryRow(ctx, `select coalesce(string_agg(format('%I.%I', schemaname, tablename)::regclass::oid::text, ',' order by schemaname, tablename), '')
		from pg_publication_tables where pubname = $1`, d.s.lim.publication).Scan(&s)
	return s, err
}

// poll reads the next changes and sends them to their channels.
func (d *cdc) poll(ctx context.Context, conn *pgx.Conn, function, slot string) (delivered int, seen int64, err error) {
	rows, err := conn.Query(ctx, `select wal->>'type', wal->>'schema', wal->>'table',
		coalesce(wal->>'columns', '[]'), coalesce(wal->>'record', '{}'), coalesce(wal->>'old_record', '{}'),
		wal->>'commit_timestamp', subscription_ids::text[], errors, slot_changes_count
		from `+function+`($1, $2, $3, $4)`, d.s.lim.publication, slot, d.s.lim.maxChanges, d.s.lim.maxRecordBytes)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var typ, schema, table, at *string
		var columns, record, old string
		var ids, problems []string
		var count *int64
		if err := rows.Scan(&typ, &schema, &table, &columns, &record, &old, &at, &ids, &problems, &count); err != nil {
			return delivered, seen, err
		}
		if count != nil {
			seen = max(seen, *count)
		}
		if typ == nil {
			continue
		}
		delivered++
		data := append([]byte(`{"schema":`), encode(schema)...)
		data = append(append(data, `,"table":`...), encode(table)...)
		data = append(append(data, `,"type":`...), quote(*typ)...)
		data = append(append(data, `,"commit_timestamp":`...), encode(at)...)
		data = append(append(data, `,"columns":`...), columns...)
		if *typ != "DELETE" {
			data = append(append(data, `,"record":`...), record...)
		}
		if *typ != "INSERT" {
			data = append(append(data, `,"old_record":`...), old...)
		}
		if len(problems) == 0 {
			problems = nil // null for the client
		}
		data = append(append(data, `,"errors":`...), encode(problems)...)
		data = append(data, '}')
		d.deliver(*typ, ids, data)
	}
	return delivered, seen, rows.Err()
}

func (d *cdc) deliver(typ string, ids []string, data []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	hashes := map[*channel][]uint32{}
	for _, s := range ids {
		id, err := uuid.Parse(s)
		if err != nil || binary.BigEndian.Uint32(id[12:]) != d.s.instance {
			continue
		}
		b := d.live[id]
		if b == nil {
			continue
		}
		if b.legacy {
			b.c.s.send(textFrame(b.c.s.v2, nil, nil, b.c.topic, typ, data))
			continue
		}
		hashes[b.c] = append(hashes[b.c], b.hash)
	}
	for c, h := range hashes {
		p := append([]byte(`{"ids":`), encode(h)...)
		p = append(append(append(p, `,"data":`...), data...), '}')
		c.s.send(textFrame(c.s.v2, nil, nil, c.topic, "postgres_changes", p))
	}
}
