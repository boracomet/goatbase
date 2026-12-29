package litedb

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// Type is what a declared column type means to the API.
type Type uint8

const (
	Unknown Type = iota // an untyped literal
	Text
	UUID
	Int
	Num
	Bool
	JSON
	TSTZ
	TS
	Date
	Time
	Blob
)

// Errorf builds the error PostgreSQL would have raised.
func pgErr(code, msg string) *pgconn.PgError {
	return &pgconn.PgError{Severity: "ERROR", Code: code, Message: msg}
}

var typeNames = map[string]struct {
	t  Type
	pg string
}{
	"bool": {Bool, "boolean"}, "boolean": {Bool, "boolean"},
	"uuid": {UUID, "uuid"},
	"json": {JSON, "json"}, "jsonb": {JSON, "jsonb"},
	"int2": {Int, "smallint"}, "smallint": {Int, "smallint"}, "tinyint": {Int, "smallint"}, "smallserial": {Int, "smallint"},
	"int": {Int, "integer"}, "int4": {Int, "integer"}, "mediumint": {Int, "integer"}, "serial": {Int, "integer"},
	// SQLite's INTEGER has 64 bits and is what identity columns become.
	"integer": {Int, "bigint"}, "int8": {Int, "bigint"}, "bigint": {Int, "bigint"}, "bigserial": {Int, "bigint"},
	"real": {Num, "real"}, "float4": {Num, "real"}, "float": {Num, "double precision"}, "float8": {Num, "double precision"},
	"double": {Num, "double precision"}, "double precision": {Num, "double precision"},
	"numeric": {Num, "numeric"}, "decimal": {Num, "numeric"},
	"timestamptz": {TSTZ, "timestamp with time zone"}, "timestamp with time zone": {TSTZ, "timestamp with time zone"},
	"timestamp": {TS, "timestamp without time zone"}, "timestamp without time zone": {TS, "timestamp without time zone"},
	"datetime": {TS, "timestamp without time zone"},
	"date":     {Date, "date"},
	"time":     {Time, "time without time zone"}, "time without time zone": {Time, "time without time zone"},
	"blob": {Blob, "bytea"}, "bytea": {Blob, "bytea"},
	"text": {Text, "text"}, "citext": {Text, "citext"}, "clob": {Text, "text"}, "": {Text, "text"},
	"varchar": {Text, "character varying"}, "character varying": {Text, "character varying"},
	"char": {Text, "character"}, "character": {Text, "character"}, "bpchar": {Text, "character"},
	"nvarchar": {Text, "character varying"}, "nchar": {Text, "character"},
}

var lengthRe = regexp.MustCompile(`\(\s*(\d+)\s*(?:,\s*\d+\s*)?\)`)

// typeOf reads a declared type. known is false for names it has to guess.
func typeOf(decl string) (t Type, pg string, length int, known bool) {
	d := strings.ToLower(strings.TrimSpace(decl))
	if m := lengthRe.FindStringSubmatchIndex(d); m != nil {
		length, _ = strconv.Atoi(d[m[2]:m[3]])
		d = d[:m[0]] + d[m[1]:]
	}
	d = strings.Join(strings.Fields(d), " ")
	if x, ok := typeNames[d]; ok {
		if x.pg != "character varying" && x.pg != "character" {
			length = 0
		}
		return x.t, x.pg, length, true
	}
	return Text, "text", 0, false
}

// CastType returns the type of a ::cast in a select list.
func CastType(name string) (Type, error) {
	t, _, _, known := typeOf(name)
	if !known || t == Blob {
		return 0, pgErr("42704", `type "`+asciiLower(name)+`" does not exist`)
	}
	return t, nil
}

// Column describes a table column.
type Column struct {
	Name      string
	Decl      string
	Type      Type
	PGType    string
	MaxLen    int
	NotNull   bool
	Default   *string
	Generated bool // computed, cannot be written
	Virtual   bool // computed and not stored
	known     bool
}

func badInput(pg, s string) error {
	return pgErr("22P02", "invalid input syntax for type "+pg+": "+`"`+s+`"`)
}

// FromText reads a value in PostgreSQL's text form. What it returns is the
// canonical form that is stored, so that equal values compare equal.
func (c *Column) FromText(s string) (any, error) {
	if strings.ContainsRune(s, 0) || !utf8.ValidString(s) {
		return nil, pgErr("22021", `invalid byte sequence for encoding "UTF8"`)
	}
	bad := badInput(c.PGType, s)
	switch v := strings.TrimSpace(s); c.Type {
	case Int:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			if errorsIsRange(err) {
				return nil, pgErr("22003", `value "`+s+`" is out of range for type `+c.PGType)
			}
			return nil, bad
		}
		if c.PGType == "integer" && n != int64(int32(n)) || c.PGType == "smallint" && n != int64(int16(n)) {
			return nil, pgErr("22003", `value "`+s+`" is out of range for type `+c.PGType)
		}
		return n, nil
	case Num:
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n, nil
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || strings.ContainsAny(v, "xX_pP") {
			if errorsIsRange(err) {
				return nil, pgErr("22003", `"`+s+`" is out of range for type `+c.PGType)
			}
			return nil, bad
		}
		return f, nil
	case Bool:
		switch strings.ToLower(v) {
		case "t", "tr", "tru", "true", "y", "ye", "yes", "on", "1":
			return int64(1), nil
		case "f", "fa", "fal", "fals", "false", "n", "no", "of", "off", "0":
			return int64(0), nil
		}
		return nil, bad
	case UUID:
		u, err := uuid.Parse(v)
		if err != nil || strings.HasPrefix(v, "urn:") {
			return nil, bad
		}
		return u.String(), nil
	case JSON:
		if !json.Valid([]byte(s)) {
			return nil, &pgconn.PgError{Severity: "ERROR", Code: "22P02", Message: "invalid input syntax for type json"}
		}
		return s, nil
	case TSTZ, TS, Date, Time:
		return parseTime(c.Type, c.PGType, s)
	case Blob:
		if h, ok := strings.CutPrefix(s, `\x`); ok {
			b, err := hex.DecodeString(h)
			if err != nil {
				return nil, pgErr("22023", "invalid hexadecimal data")
			}
			return b, nil
		}
		return []byte(s), nil
	}
	if c.MaxLen > 0 && utf8.RuneCountInString(s) > c.MaxLen {
		return nil, pgErr("22001", "value too long for type "+c.PGType+"("+strconv.Itoa(c.MaxLen)+")")
	}
	return s, nil
}

func errorsIsRange(err error) bool {
	e, ok := err.(*strconv.NumError)
	return ok && e.Err == strconv.ErrRange
}

// FromJSON converts like json_populate_record.
func (c *Column) FromJSON(raw json.RawMessage) (any, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	if c.Type == JSON {
		var b bytes.Buffer
		if err := json.Compact(&b, raw); err != nil {
			return nil, badInput("json", string(raw))
		}
		return b.String(), nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, badInput("json", string(raw))
		}
		return c.FromText(s)
	}
	return c.FromText(string(raw))
}

// canonical checks a value that SQL wrote and brings it into stored form.
func (c *Column) canonical(v any) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case []byte:
		if c.Type == Blob || c.Decl == "" {
			return x, nil
		}
		return nil, badInput(c.PGType, string(x))
	case int64:
		if c.Type == Int || c.Type == Num {
			return x, nil
		}
		return c.FromText(strconv.FormatInt(x, 10))
	case float64:
		if c.Type == Num {
			return x, nil
		}
		return c.FromText(strconv.FormatFloat(x, 'g', -1, 64))
	case string:
		if c.Type == Blob {
			return x, nil
		}
		return c.FromText(x)
	}
	return v, nil
}

const (
	dateForm = "2006-01-02"
	timeForm = "15:04:05.999999"
	tsForm   = dateForm + "T" + timeForm
)

var timeRe = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})(?:[T ]\s*(\d{2}:\d{2})(:\d{2}(?:\.\d+)?)?\s*(Z|z|UTC|[+-]\d{2}(?::?\d{2})?)?)?$`)
var clockRe = regexp.MustCompile(`^(\d{2}:\d{2})(:\d{2}(?:\.\d+)?)?$`)

func formatTime(t Type, x time.Time) string {
	x = x.UTC()
	switch t {
	case TSTZ:
		return x.Format(tsForm) + "+00:00"
	case Date:
		return x.Format(dateForm)
	case Time:
		return x.Format(timeForm)
	}
	return x.Format(tsForm)
}

func parseTime(t Type, pg, s string) (any, error) {
	v := strings.TrimSpace(s)
	if strings.EqualFold(v, "now") {
		return formatTime(t, time.Now()), nil
	}
	fail := pgErr("22007", "invalid input syntax for type "+pg+`: "`+s+`"`)
	outOfRange := pgErr("22008", `date/time field value out of range: "`+s+`"`)
	if t == Time {
		m := clockRe.FindStringSubmatch(v)
		if m == nil {
			return nil, fail
		}
		if m[2] == "" {
			m[2] = ":00"
		}
		x, err := time.Parse("15:04:05", m[1]+m[2])
		if err != nil {
			return nil, outOfRange
		}
		return x.Round(time.Microsecond).Format(timeForm), nil
	}
	m := timeRe.FindStringSubmatch(v)
	if m == nil {
		return nil, fail
	}
	if m[2] == "" {
		m[2] = "00:00"
	}
	if m[3] == "" {
		m[3] = ":00"
	}
	zone := m[4]
	switch {
	case t != TSTZ || zone == "" || strings.EqualFold(zone, "z") || zone == "UTC":
		zone = "+00:00"
	case len(zone) == 3:
		zone += ":00"
	case len(zone) == 5:
		zone = zone[:3] + ":" + zone[3:]
	}
	x, err := time.Parse("2006-01-02 15:04:05-07:00", m[1]+" "+m[2]+m[3]+zone)
	if err != nil {
		return nil, outOfRange
	}
	return formatTime(t, x.Round(time.Microsecond)), nil
}
