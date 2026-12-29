package meta

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	connectTimeout = 15 * time.Second
	queryTimeout   = 55 * time.Second
)

// failure is an error without a PostgreSQL report behind it.
type failure string

func (e failure) Error() string { return string(e) }

const (
	errTimeout = failure("Query read timeout")
	errConnect = failure("Connection terminated due to connection timeout")
)

// session is the connection one request works on. Upstream opens a new one for
// every request; here it goes back to the pool, cleaned when the request may
// have left something behind.
type session struct {
	conn    *pgxpool.Conn
	dirty   bool
	timeout time.Duration // 0 for none
}

func open(ctx context.Context, pool *pgxpool.Pool, app string) (*session, error) {
	cctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	conn, err := pool.Acquire(cctx)
	if err != nil {
		if cctx.Err() != nil && ctx.Err() == nil {
			return nil, errConnect
		}
		return nil, message(err)
	}
	s := &session{conn: conn, timeout: queryTimeout}
	if app != "" {
		s.dirty = true
		if _, err := s.exec(ctx, "SET application_name = "+literal(app)); err != nil {
			s.close()
			return nil, err
		}
	}
	return s, nil
}

func (s *session) close() {
	pg := s.conn.Conn().PgConn()
	if !pg.IsClosed() && (s.dirty || pg.TxStatus() != 'I') {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := error(nil)
		if pg.TxStatus() != 'I' {
			err = pg.Exec(ctx, "ROLLBACK").Close()
		}
		if err == nil && s.dirty {
			if err = pg.Exec(ctx, "DISCARD ALL").Close(); err == nil {
				err = s.conn.Conn().DeallocateAll(ctx)
			}
		}
		if err != nil {
			_ = s.conn.Conn().Close(ctx)
		}
	}
	s.conn.Release()
}

// message keeps the server's report and reduces anything else to its text.
func message(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe
	}
	return failure(err.Error())
}

func (s *session) context(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, s.timeout)
}

// exec runs one or more statements and returns the rows of the last one that
// has any.
func (s *session) exec(ctx context.Context, sql string) ([]*object, error) {
	qctx, cancel := s.context(ctx)
	defer cancel()
	rows := []*object{}
	mrr := s.conn.Conn().PgConn().Exec(qctx, sql)
	for mrr.NextResult() {
		if r := readRows(mrr.ResultReader()); len(r) > 0 {
			rows = r
		}
	}
	if err := mrr.Close(); err != nil {
		if qctx.Err() != nil && ctx.Err() == nil {
			err = errTimeout
		}
		return nil, message(err)
	}
	return rows, nil
}

// execParams runs one statement with parameters.
func (s *session) execParams(ctx context.Context, sql string, params []any) ([]*object, error) {
	qctx, cancel := s.context(ctx)
	defer cancel()
	args := make([][]byte, len(params))
	for i, p := range params {
		args[i] = param(p)
	}
	rr := s.conn.Conn().PgConn().ExecParams(qctx, sql, args, nil, nil, nil)
	rows := readRows(rr)
	if _, err := rr.Close(); err != nil {
		if qctx.Err() != nil && ctx.Err() == nil {
			err = errTimeout
		}
		return nil, message(err)
	}
	return rows, nil
}

func readRows(rr *pgconn.ResultReader) []*object {
	fields := rr.FieldDescriptions()
	rows := []*object{}
	for rr.NextRow() {
		row := &object{keys: make([]string, 0, len(fields)), vals: make([]any, 0, len(fields))}
		for i, v := range rr.Values() {
			if v == nil {
				row.set(fields[i].Name, nil)
			} else {
				row.set(fields[i].Name, decode(fields[i].DataTypeOID, string(v)))
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// param encodes a parameter the way node-postgres does.
func param(v any) []byte {
	switch x := v.(type) {
	case nil:
		return nil
	case []any:
		return []byte(arrayLiteral(x))
	case *object:
		return stringify(x)
	}
	return []byte(text(v))
}

func arrayLiteral(a []any) string {
	out := make([]string, len(a))
	for i, v := range a {
		switch x := v.(type) {
		case nil:
			out[i] = "NULL"
		case []any:
			out[i] = arrayLiteral(x)
		default:
			s := string(param(v))
			out[i] = `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
		}
	}
	return "{" + strings.Join(out, ",") + "}"
}

// describe is the error body of /query: node-postgres' DatabaseError plus a
// text like the one psql prints. skip is how much was put before the query.
func describe(err error, sql string, skip int) *object {
	out := &object{}
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		out.set("error", err.Error())
		out.set("message", err.Error())
		return out
	}
	position, line := "", ""
	if pe.Position != 0 {
		at := int(pe.Position) - 1 - skip
		position = strconv.Itoa(at + 1)
		line = pointAt(sql, at)
	}
	f := ""
	if pe.Severity != "" {
		f = pe.Severity + ":  "
	}
	if pe.Code != "" {
		f += pe.Code + ": "
	}
	f += pe.Message + "\n" + line
	for _, l := range [][2]string{{"DETAIL", pe.Detail}, {"HINT", pe.Hint}, {"QUERY", pe.InternalQuery}, {"CONTEXT", pe.Where}} {
		if l[1] != "" {
			f += l[0] + ":  " + l[1] + "\n"
		}
	}
	num := func(n int32) string {
		if n == 0 {
			return ""
		}
		return strconv.Itoa(int(n))
	}
	// The size of the ErrorResponse message on the wire.
	length := 5
	for _, v := range []string{pe.Severity, pe.SeverityUnlocalized, pe.Code, pe.Message, pe.Detail, pe.Hint,
		num(pe.Position), num(pe.InternalPosition), pe.InternalQuery, pe.Where, pe.SchemaName, pe.TableName,
		pe.ColumnName, pe.DataTypeName, pe.ConstraintName, pe.File, num(pe.Line), pe.Routine} {
		if v != "" {
			length += len(v) + 2
		}
	}
	out.set("error", f)
	out.set("length", length)
	out.set("name", "error")
	for _, p := range [][2]string{
		{"severity", pe.Severity}, {"code", pe.Code}, {"detail", pe.Detail}, {"hint", pe.Hint},
		{"position", position}, {"internalPosition", num(pe.InternalPosition)},
		{"internalQuery", pe.InternalQuery}, {"where", pe.Where}, {"schema", pe.SchemaName},
		{"table", pe.TableName}, {"column", pe.ColumnName}, {"dataType", pe.DataTypeName},
		{"constraint", pe.ConstraintName}, {"file", pe.File}, {"line", num(pe.Line)}, {"routine", pe.Routine},
	} {
		if p[1] != "" {
			out.set(p[0], p[1])
		}
	}
	out.set("message", pe.Message)
	out.set("formattedError", f)
	return out
}

// pointAt quotes the line with the error and marks the place below it. PostgreSQL
// counts characters, upstream counts UTF-16 units.
func pointAt(sql string, at int) string {
	n, line, offset, start := 0, "", 0, 0
	for i, l := range strings.Split(sql, "\n") {
		size := length16(l)
		if start+size > at {
			n, line, offset = i+1, l, at-start
			break
		}
		start += size + 1
	}
	no := strconv.Itoa(n)
	return "LINE " + no + ": " + line + "\n" + strings.Repeat(" ", max(5+len(no)+2+offset, 0)) + "^\n"
}
