package realtime

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
)

// janitor keeps the daily partitions of realtime.messages: it creates those
// of the next days and drops the ones older than three days.
func (s *server) janitor() {
	next := 10 * time.Minute
	for {
		select {
		case <-time.After(next):
		case <-s.ctx.Done():
			return
		}
		if err := s.partitions(s.ctx); err != nil && s.ctx.Err() == nil {
			s.log.Error("maintaining the partitions of realtime.messages failed", "error", err)
		}
		next = 4*time.Hour + time.Duration(1+rand.N(59))*time.Minute
	}
}

func (s *server) partitions(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	rows, _ := s.pool.Query(ctx, `select child.relname from pg_inherits
		join pg_class child on child.oid = inhrelid
		where inhparent = 'realtime.messages'::regclass`)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	have := map[string]bool{}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	for _, name := range names {
		have[name] = true
		day, err := time.Parse("messages_2006_01_02", name)
		if err != nil || !day.Before(today.AddDate(0, 0, -3)) {
			continue
		}
		if _, err := s.pool.Exec(ctx, "drop table if exists realtime."+pgx.Identifier{name}.Sanitize()); err != nil {
			return err
		}
	}
	for i := -1; i <= 3; i++ {
		day := today.AddDate(0, 0, i)
		name := day.Format("messages_2006_01_02")
		if have[name] {
			continue
		}
		_, err := s.pool.Exec(ctx, "create table if not exists realtime."+name+" partition of realtime.messages for values from ('"+
			day.Format(time.DateOnly)+"') to ('"+day.AddDate(0, 0, 1).Format(time.DateOnly)+"')")
		if err == nil {
			_, err = s.pool.Exec(ctx, "alter table realtime."+name+" owner to supabase_realtime_admin")
		}
		if err != nil {
			return err
		}
	}
	return nil
}
