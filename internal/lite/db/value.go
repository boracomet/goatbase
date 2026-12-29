package litedb

import (
	"bytes"
	"cmp"
	"encoding/json"
	"strings"
)

// JSON writes a stored value as the API shows it.
func (c *Column) JSON(v any) json.RawMessage {
	if s := jsonOf(v, c.Type); json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	return json.RawMessage("null")
}

// Compare orders two stored values of the column that are not NULL.
func (c *Column) Compare(a, b any) int {
	if c.Type == JSON {
		n, _ := jsonCompare(a, b).(int64)
		return int(n)
	}
	switch x := a.(type) {
	case int64:
		if y, ok := b.(int64); ok {
			return cmp.Compare(x, y)
		}
	case []byte:
		if y, ok := b.([]byte); ok {
			return bytes.Compare(x, y)
		}
	}
	x, ok1 := float(a)
	y, ok2 := float(b)
	if ok1 && ok2 {
		return cmp.Compare(x, y)
	}
	s, _ := text(a)
	t, _ := text(b)
	return strings.Compare(s, t)
}

func float(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

// Like is LIKE, or ILIKE with fold.
func Like(s, pattern string, fold bool) bool { return like(s, pattern, fold) }
