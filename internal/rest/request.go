package rest

import (
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// rng is a range of rows with inclusive bounds. void is an empty range that
// came from an intersection, as opposed to an explicit limit=0.
type rng struct {
	lo, hi  int64
	bounded bool
	void    bool
}

var (
	allRows  = rng{}
	limit0   = rng{hi: -1, bounded: true}
	rangeRe  = regexp.MustCompile(`^([0-9]+)-([0-9]*)$`)
	voidRows = rng{void: true}
)

func (r rng) empty() bool { return r.void || r.bounded && r.hi < r.lo }
func (r rng) isLimit0() bool {
	return !r.void && r.bounded && r.hi == -1
}

func (r rng) and(o rng) rng {
	if r.empty() || o.empty() {
		return voidRows
	}
	r.lo = max(r.lo, o.lo)
	if o.bounded && (!r.bounded || o.hi < r.hi) {
		r.hi, r.bounded = o.hi, true
	}
	return r
}

func (r rng) limit() (int64, bool) { return 1 + r.hi - r.lo, r.bounded }

func (r rng) limited(n *int64) rng {
	if n == nil || r.void {
		return r
	}
	if hi := r.lo + *n - 1; !r.bounded || hi < r.hi {
		r.hi, r.bounded = hi, true
	}
	return r
}

func headerRange(h string) rng {
	m := rangeRe.FindStringSubmatch(h)
	if m == nil {
		return allRows
	}
	lo, _ := strconv.ParseInt(m[1], 10, 64)
	r := rng{lo: lo}
	if hi, err := strconv.ParseInt(m[2], 10, 64); err == nil {
		r.hi, r.bounded = hi, true
	}
	return r
}

// requestRanges merges the Range header into the top level limit.
func requestRanges(method string, q map[string]rng, h http.Header) (rng, *apiError) {
	hdr := allRows
	if v := h.Get("Range"); v != "" && method == http.MethodGet {
		hdr = headerRange(v)
	}
	lim, ok := q["limit"]
	if !ok {
		lim = allRows
	}
	top := hdr.and(lim)
	if lim.isLimit0() {
		top = limit0
	}
	q["limit"] = top
	switch {
	case top.empty() && !lim.isLimit0():
		if hdr.empty() {
			return top, errRange("The lower boundary must be lower than or equal to the upper boundary in the Range header.")
		}
		return top, errRange("Limit should be greater than or equal to zero.")
	case method == http.MethodPut && top != allRows:
		return top, &apiError{status: 400, Code: "PGRST114", Message: "limit/offset querystring parameters are not allowed for PUT"}
	}
	return top, nil
}

func contentRange(lo, hi int64, total *int64) string {
	r, t := "*", "*"
	if total != nil {
		t = strconv.FormatInt(*total, 10)
	}
	if (total == nil || *total != 0) && lo <= hi {
		r = strconv.FormatInt(lo, 10) + "-" + strconv.FormatInt(hi, 10)
	}
	return r + "/" + t
}

// preferences holds the recognised values of the Prefer headers, each in its
// "name=value" form.
type preferences struct {
	resolution, ret, count, tx, missing, handling string
	timezone                                      string
	maxAffected                                   *int64
	invalid                                       []string
}

func parsePrefer(h http.Header, txAllowed bool, validZone func(string) bool) (p preferences) {
	known := func(dst *string, v string, allowed ...string) bool {
		if !slices.Contains(allowed, v) {
			return false
		}
		if *dst == "" {
			*dst = v
		}
		return true
	}
	seenZone, seenMax := false, false
	for _, line := range h.Values("Prefer") {
		for _, v := range strings.Split(line, ",") {
			v = strings.TrimSpace(v)
			if known(&p.resolution, v, "resolution=merge-duplicates", "resolution=ignore-duplicates") ||
				known(&p.ret, v, "return=representation", "return=minimal", "return=headers-only") ||
				known(&p.count, v, "count=exact", "count=planned", "count=estimated") ||
				known(&p.tx, v, "tx=commit", "tx=rollback") ||
				known(&p.missing, v, "missing=default", "missing=null") ||
				known(&p.handling, v, "handling=strict", "handling=lenient") {
				continue
			}
			if z, ok := strings.CutPrefix(v, "timezone="); ok {
				good := validZone(z)
				if !seenZone && good {
					p.timezone = z
				}
				if seenZone = true; good {
					continue
				}
			}
			if n, ok := strings.CutPrefix(v, "max-affected="); ok {
				if i, ok := readInt(n); ok && !seenMax {
					p.maxAffected = &i
				}
				seenMax = true
				continue
			}
			p.invalid = append(p.invalid, v)
		}
	}
	if !txAllowed {
		p.tx = ""
	}
	return
}

func (p preferences) strict() bool  { return p.handling == "handling=strict" }
func (p preferences) counted() bool { return p.count == "count=exact" || p.count == "count=estimated" }
func (p preferences) full() bool    { return p.ret == "return=representation" }

func (p preferences) applied() string {
	var out []string
	for _, v := range []string{p.resolution, p.missing, p.ret, p.count, p.tx, p.handling} {
		if v != "" {
			out = append(out, v)
		}
	}
	if p.timezone != "" {
		out = append(out, "timezone="+p.timezone)
	}
	if p.maxAffected != nil && p.strict() {
		out = append(out, "max-affected="+strconv.FormatInt(*p.maxAffected, 10))
	}
	return strings.Join(out, ", ")
}

// mediaType is identified by its canonical name.
type mediaType struct {
	name    string
	charset bool
	single  bool // vnd.pgrst.object
	strip   bool // nulls=stripped
	plan    *planMedia
}

type planMedia struct {
	of   mediaType
	json bool
	opts []string // whitelisted EXPLAIN options
}

var (
	mtJSON    = mediaType{name: "application/json", charset: true}
	mtGeoJSON = mediaType{name: "application/geo+json", charset: true}
	mtCSV     = mediaType{name: "text/csv", charset: true}
	mtOpenAPI = mediaType{name: "application/openapi+json", charset: true}
	mtForm    = mediaType{name: "application/x-www-form-urlencoded", charset: true}
	mtOctet   = mediaType{name: "application/octet-stream"}
	mtArray   = mediaType{name: "application/vnd.pgrst.array+json;nulls=stripped", charset: true, strip: true}
	mtAny     = mediaType{name: "*/*", charset: true}

	mediaRe      = regexp.MustCompile(`^([\pL\pN.*]+)/([\pL\pN.*+-]+)((?:\s*;\s*[\pL\pN-]+\s*=\s*(?:"[^"]*"|[\pL\pN|-]+))*)`)
	mediaParamRe = regexp.MustCompile(`;\s*([\pL\pN-]+)\s*=\s*(?:"([^"]*)"|([\pL\pN|-]+))`)
)

func (m mediaType) contentType() string {
	if m.charset {
		return m.name + "; charset=utf-8"
	}
	return m.name
}

func parseMedia(s string) mediaType {
	other := mediaType{name: s}
	m := mediaRe.FindStringSubmatch(s)
	if m == nil {
		return other
	}
	params := map[string]string{}
	for _, p := range mediaParamRe.FindAllStringSubmatch(m[3], -1) {
		params[strings.ToLower(p[1])] = p[2] + p[3]
	}
	strip := params["nulls"] == "stripped"
	switch name := strings.ToLower(m[1] + "/" + m[2]); name {
	case "application/json", "application/geo+json", "text/csv", "text/plain", "text/xml", "application/openapi+json",
		"application/x-www-form-urlencoded", "*/*":
		return mediaType{name: name, charset: true}
	case "application/octet-stream":
		return mtOctet
	case "application/vnd.pgrst.object+json", "application/vnd.pgrst.object":
		o := mediaType{name: "application/vnd.pgrst.object+json", charset: true, single: true, strip: strip}
		if strip {
			o.name += ";nulls=stripped"
		}
		return o
	case "application/vnd.pgrst.array+json", "application/vnd.pgrst.array":
		if strip {
			return mtArray
		}
		return mtJSON
	case "application/vnd.pgrst.plan", "application/vnd.pgrst.plan+text", "application/vnd.pgrst.plan+json":
		p := &planMedia{of: mtJSON, json: strings.HasSuffix(name, "+json")}
		if f, ok := params["for"]; ok {
			p.of = parseMedia(f)
		}
		opts := strings.Split(params["options"], "|")
		for _, o := range []string{"analyze", "verbose", "settings", "buffers", "wal"} {
			if slices.Contains(opts, o) {
				p.opts = append(p.opts, o)
			}
		}
		format := "text"
		if p.json {
			format = "json"
		}
		n := "application/vnd.pgrst.plan+" + format + `; for="` + p.of.name + `"`
		if len(p.opts) > 0 {
			n += "; options=" + strings.Join(p.opts, "|")
		}
		return mediaType{name: n, charset: true, plan: p}
	}
	return other
}

// acceptedMedia sorts the Accept header by quality, then by specificity.
func acceptedMedia(h string) []mediaType {
	if h == "" {
		return []mediaType{mtAny}
	}
	type item struct {
		s    string
		q    float64
		spec int
	}
	var items []item
	for _, p := range strings.Split(strings.ReplaceAll(h, " ", ""), ",") {
		s, q, found := strings.Cut(p, ";q=")
		it := item{s: s, q: 1, spec: strings.Count(s, ";") - strings.Count(s, "*")}
		if found {
			q, _, _ = strings.Cut(q, ";")
			if f, err := strconv.ParseFloat(q, 64); err == nil {
				it.q = f
			}
		}
		items = append(items, it)
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].q != items[j].q {
			return items[i].q > items[j].q
		}
		return items[i].spec > items[j].spec
	})
	out := make([]mediaType, len(items))
	for i, it := range items {
		out[i] = parseMedia(it.s)
	}
	return out
}
