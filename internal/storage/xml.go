package storage

import (
	"encoding/xml"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// node is one XML element; value is text, children or nil.
type node struct {
	name  string
	value any
}

type nodes []node

// add appends an element; nil pointers are left out.
func (n *nodes) add(name string, v any) {
	switch x := v.(type) {
	case *string:
		if x == nil {
			return
		}
		v = *x
	case *jsTime:
		if x == nil {
			return
		}
		v = iso(x.Time)
	case time.Time:
		v = iso(x)
	}
	*n = append(*n, node{name, v})
}

const (
	xmlHead = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`
	s3NS    = ` xmlns="http://s3.amazonaws.com/doc/2006-03-01/"`
)

var xmlEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\r", "&#xD;")

func (n node) write(b *strings.Builder, attr string) {
	text, kids := "", nodes(nil)
	switch v := n.value.(type) {
	case nodes:
		kids = v
	case string:
		text = v
	case bool:
		text = strconv.FormatBool(v)
	case int:
		text = strconv.Itoa(v)
	case int64:
		text = strconv.FormatInt(v, 10)
	}
	b.WriteString("<" + n.name + attr)
	if text == "" && len(kids) == 0 {
		b.WriteString("/>")
		return
	}
	b.WriteByte('>')
	b.WriteString(xmlEscape.Replace(strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' || r == 0xfffe || r == 0xffff {
			return 0xfffd
		}
		return r
	}, text)))
	for _, k := range kids {
		k.write(b, "")
	}
	b.WriteString("</" + n.name + ">")
}

func writeXML(w http.ResponseWriter, status int, root node) {
	var b strings.Builder
	b.WriteString(xmlHead)
	attr := s3NS
	if root.name == "Error" {
		attr = ""
	}
	root.write(&b, attr)
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(b.Len()))
	w.WriteHeader(status)
	_, _ = io.WriteString(w, b.String())
}

const maxXMLBody = 4 << 20

func readXML(r io.Reader, v any) error {
	b, err := io.ReadAll(io.LimitReader(r, maxXMLBody+1))
	if err != nil {
		return err
	}
	if len(b) > maxXMLBody {
		return newErr(413, "InvalidRequest", "", "Request body is too large")
	}
	if len(b) == 0 {
		return nil
	}
	if err := xml.Unmarshal(b, v); err != nil {
		return newErr(400, "MalformedXML", "", "Invalid XML payload: "+err.Error())
	}
	return nil
}
