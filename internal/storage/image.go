package storage

import (
	"bufio"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/gen2brain/avif"
	"github.com/gen2brain/webp"
	"golang.org/x/image/bmp"
	"golang.org/x/image/tiff"
	xwebp "golang.org/x/image/webp"
)

// Limits of the official setup.
const (
	maxImageBytes  = 50 << 20
	maxImagePixels = 16_800_000
	bigImage       = 4_000_000 // decoded one at a time
	maxImageSide   = 2000
	maxFrames      = 150
)

const (
	msgBadImage  = "The source image is invalid or unsupported for rendering"
	msgBigImage  = "The source image resolution is too large to process"
	msgHeavyFile = "The source image file is too large to process"
)

var errNoImage = errors.New("not an image")

type transform struct {
	width, height, quality  int
	resize, format, gravity string
	x, y                    *float64
}

func transformFrom(v values) transform {
	t := transform{width: int(clampInt32(v.int("width", 0))), height: int(clampInt32(v.int("height", 0))), quality: int(v.int("quality", 0)),
		resize: v.str("resize"), format: v.str("format"), gravity: v.str("gravity")}
	for k, p := range map[string]**float64{"x_offset": &t.x, "y_offset": &t.y} {
		if f, ok := v[k].(float64); ok {
			*p = &f
		}
	}
	return t
}

// parseTransform reads the transformations claim of a signed URL.
func parseTransform(s string) transform {
	var t transform
	for _, p := range strings.Split(s, ",") {
		f := strings.Split(p, ":")
		if len(f) < 2 || f[1] == "" {
			continue
		}
		n, _ := strconv.Atoi(f[1])
		switch f[0] {
		case "height":
			t.height = n
		case "width":
			t.width = n
		case "quality":
			t.quality = n
		case "resize":
			t.resize = f[1]
		case "format":
			t.format = f[1]
		case "gravity":
			t.gravity = f[1]
			for i, p := range []**float64{&t.x, &t.y} {
				if len(f) > i+2 {
					if v, err := strconv.ParseFloat(f[i+2], 64); err == nil {
						*p = &v
					}
				}
			}
		}
	}
	return t
}

func (t transform) size() (w, h int) {
	w, h = t.width, t.height
	limit := func(v float64) int { return int(min(max(v, 1), maxImageSide)) }
	if w > 0 && h > 0 && t.resize != "contain" {
		if w > maxImageSide || h > maxImageSide {
			if w >= h {
				return maxImageSide, limit(math.Round(maxImageSide * (float64(h) / float64(w))))
			}
			return limit(math.Round(maxImageSide * (float64(w) / float64(h)))), maxImageSide
		}
		return w, h
	}
	return min(w, maxImageSide), min(h, maxImageSide)
}

func jsNum(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// segments spells the transformation as imgproxy options; signed keeps the
// client's resize mode, which is what goes into tokens.
func (t transform) segments(signed bool) ([]string, error) {
	var s []string
	w, h := t.size()
	if h > 0 {
		s = append(s, "height:"+strconv.Itoa(h))
	}
	if w > 0 {
		s = append(s, "width:"+strconv.Itoa(w))
	}
	if w > 0 || h > 0 {
		if signed {
			s = append(s, "resize:"+orDefault(t.resize, "undefined"))
		} else {
			s = append(s, "resizing_type:"+t.mode())
		}
	}
	if t.quality > 0 {
		s = append(s, "quality:"+strconv.Itoa(t.quality))
	}
	if t.format != "" && t.format != "origin" {
		s = append(s, "format:"+t.format)
	}
	switch {
	case t.gravity == "":
	case t.gravity == "sm":
		s = append(s, "gravity:sm")
	case t.gravity == "fp":
		if t.x == nil || t.y == nil || *t.x < 0 || *t.x > 1 || *t.y < 0 || *t.y > 1 {
			return nil, errInvalidParam("gravity", "Focal point requires x and y coordinates within 0-1 range")
		}
		s = append(s, "gravity:fp:"+jsNum(*t.x)+":"+jsNum(*t.y))
	case t.x == nil && t.y == nil:
		s = append(s, "gravity:"+t.gravity)
	default:
		var x, y float64
		if t.x != nil {
			x = *t.x
		}
		if t.y != nil {
			y = *t.y
		}
		s = append(s, "gravity:"+t.gravity+":"+jsNum(x)+":"+jsNum(y))
	}
	return s, nil
}

func (t transform) mode() string {
	w, h := t.size()
	switch {
	case w == 0 || h == 0 || t.resize == "contain":
		return "fit"
	case t.resize == "fill":
		return "force"
	}
	return "fill"
}

func (q *request) renderPublic() error {
	o, err := q.publicObject()
	if err != nil {
		return err
	}
	return q.renderImage(o, transformFrom(q.query), "")
}

func (q *request) renderAuthenticated() error {
	o, err := q.find(q.id, q.bucket, q.key, q.query.opt("versionId"))
	if err != nil {
		return err
	}
	return q.renderImage(o, transformFrom(q.query), "")
}

func (q *request) renderSigned() error {
	o, t, err := q.signedObject()
	if err != nil {
		return err
	}
	tr := parseTransform(t.transformations)
	if t.format == "origin" {
		tr.format = "origin"
	}
	return q.renderImage(o, tr, httpDate(t.exp))
}

func (q *request) renderImage(o *object, t transform, expires string) error {
	segs, err := t.segments(false)
	if err != nil {
		return err
	}
	row, h := o.meta(), q.r.Header
	c := q.s.contentOf(o.BucketID, o.Name, o.version())
	src := fileMeta{etag: metaString(row, "eTag"), cacheControl: metaString(row, "cacheControl"), encoding: normalizeEncoding(metaString(row, "contentEncoding"))}
	ifMatch, unmodified := headerPtr(h, "If-Match"), headerPtr(h, "If-Unmodified-Since")
	if src.etag == "" || (ifMatch == nil && unmodified != nil) {
		m, err := q.s.files.head(q.r.Context(), c)
		if err != nil {
			return err
		}
		if src.etag == "" {
			src = m
			src.orStored(row)
		}
		src.modified = m.modified
	}
	if src.encoding != "" {
		return errImage(400, "Cannot transform a content-encoded object")
	}
	accept, vary, formats := h.Get("Accept"), "", "o"
	if t.format != "origin" {
		vary, formats = "Accept", ""
		for _, f := range [][2]string{{"image/avif", "a"}, {"image/webp", "w"}, {"image/jxl", "j"}} {
			if strings.Contains(accept, f[0]) {
				formats += f[1]
			}
		}
	}
	etag := ""
	if e := unquoteETag(src.etag); e != "" {
		sum := sha1.Sum([]byte(strings.Join(append(append([]string{}, segs...), formats, ""), "\x00")))
		etag = `W/"` + e + "-" + b64.EncodeToString(sum[:])[:16] + `"`
	}
	if ifMatch != nil {
		if strings.TrimSpace(*ifMatch) != "*" {
			return errRenderPrecondition()
		}
	} else if at, ok := headerDate(unmodified); ok && !src.modified.IsZero() && src.modified.Unix() > at.Unix() {
		return errRenderPrecondition()
	}
	out := fileMeta{etag: etag, cacheControl: orDefault(src.cacheControl, "no-cache")}
	inm := h.Get("If-None-Match")
	if inm != "" && etag != "" && matchesETag(inm, etag, false, false) {
		q.assetHeaders(o, out, 304, expires, vary, segs)
		return q.send(304, 0, nil)
	}

	select {
	case q.s.images <- struct{}{}:
		defer func() { <-q.s.images }()
	case <-q.r.Context().Done():
		return q.r.Context().Err()
	}
	a, err := q.s.files.get(q.r.Context(), c, conditions{})
	if err != nil {
		if isCode(err, "NoSuchKey") {
			q.w.Header().Set("Cache-Control", "no-store")
		}
		return err
	}
	defer a.body.Close()
	if a.size > maxImageBytes {
		return errImage(400, msgHeavyFile)
	}
	webpOK := q.s.cfg.ImgAutoWebP && t.format == "" && strings.Contains(accept, "image/webp")
	tmp, mime, err := q.s.process(a.body, t, webpOK)
	if err != nil {
		var e *Error
		if errors.As(err, &e) || q.r.Context().Err() != nil {
			return err
		}
		return errImage(400, msgBadImage)
	}
	defer tmp.Close()
	out.mime, out.modified = mime, a.modified
	status := 200
	if strings.TrimSpace(inm) == "*" {
		out.mime, status = "", 304
	}
	q.assetHeaders(o, out, status, expires, vary, segs)
	q.disposition()
	if status == 304 {
		return q.send(304, 0, nil)
	}
	n, err := tmp.Seek(0, io.SeekEnd)
	if err == nil {
		_, err = tmp.Seek(0, io.SeekStart)
	}
	if err != nil {
		return err
	}
	return q.send(200, n, tmp)
}

// scratch is an unnamed temporary file: results are streamed from disk.
func scratch() (*os.File, error) {
	f, err := os.CreateTemp("", "goatbase-img-*")
	if err == nil {
		_ = os.Remove(f.Name())
	}
	return f, err
}

func sniff(b []byte) string {
	has := func(p string) bool { return strings.HasPrefix(string(b), p) }
	switch {
	case has("\xff\xd8\xff"):
		return "jpeg"
	case has("\x89PNG\r\n\x1a\n"):
		return "png"
	case has("GIF8"):
		return "gif"
	case has("RIFF") && len(b) >= 12 && string(b[8:12]) == "WEBP":
		return "webp"
	case has("BM"):
		return "bmp"
	case has("II*\x00"), has("MM\x00*"):
		return "tiff"
	case len(b) >= 12 && string(b[4:8]) == "ftyp" && strings.HasPrefix(string(b[8:12]), "avi"):
		return "avif"
	}
	if s := strings.TrimLeft(strings.TrimPrefix(string(b), "\ufeff"), " \t\r\n"); strings.HasPrefix(s, "<svg") || (strings.HasPrefix(s, "<") && strings.Contains(s, "<svg")) {
		return "svg"
	}
	return ""
}

func decodeConfig(kind string, r io.Reader) (image.Config, error) {
	switch kind {
	case "jpeg":
		return jpeg.DecodeConfig(r)
	case "png":
		return png.DecodeConfig(r)
	case "gif":
		return gif.DecodeConfig(r)
	case "webp":
		return xwebp.DecodeConfig(r)
	case "bmp":
		return bmp.DecodeConfig(r)
	case "tiff":
		return tiff.DecodeConfig(r)
	case "avif":
		return avif.DecodeConfig(r)
	}
	return image.Config{}, errNoImage
}

func decodeImage(kind string, r io.Reader) (image.Image, error) {
	switch kind {
	case "jpeg":
		return jpeg.Decode(r)
	case "png":
		return png.Decode(r)
	case "webp":
		return xwebp.Decode(r)
	case "bmp":
		return bmp.Decode(r)
	case "tiff":
		return tiff.Decode(r)
	case "avif":
		return avif.Decode(r)
	}
	return nil, errNoImage
}

// bigLock keeps two large images from being decoded at the same time.
var bigLock = make(chan struct{}, 1)

func (s *Server) process(body io.Reader, t transform, webpOK bool) (*os.File, string, error) {
	// The size is known before anything is decoded, which needs two passes.
	src, seekable := body.(io.ReadSeeker)
	if _, isFile := body.(*os.File); !isFile || !seekable {
		f, err := scratch()
		if err != nil {
			return nil, "", err
		}
		defer f.Close()
		if _, err := io.Copy(f, body); err != nil {
			return nil, "", err
		}
		src = f
	}
	rewind := func() io.Reader { _, _ = src.Seek(0, io.SeekStart); return bufio.NewReaderSize(src, 64<<10) }
	head := make([]byte, 1024)
	n, _ := io.ReadFull(rewind(), head)
	kind := sniff(head[:n])
	if kind == "" {
		return nil, "", errNoImage
	}
	out, err := scratch()
	if err != nil {
		return nil, "", err
	}
	mime, err := func() (string, error) {
		if kind == "svg" {
			// Scalable anyway: handed out unchanged.
			_, err := io.Copy(out, rewind())
			return "image/svg+xml", err
		}
		cfg, err := decodeConfig(kind, rewind())
		if err != nil {
			return "", err
		}
		pixels := cfg.Width * cfg.Height
		if cfg.Width <= 0 || cfg.Height <= 0 {
			return "", errNoImage
		}
		if pixels > maxImagePixels {
			return "", errImage(400, msgBigImage)
		}
		if pixels > bigImage {
			bigLock <- struct{}{}
			defer func() { debug.FreeOSMemory(); <-bigLock }()
		}
		if kind == "gif" {
			return resizeGIF(rewind(), out, t, webpOK, pixels)
		}
		orient := 1
		if kind == "jpeg" {
			orient = exifOrientation(rewind())
		}
		img, err := decodeImage(kind, rewind())
		if err != nil {
			return "", err
		}
		res := t.apply(img, orient)
		img = nil
		return encodeImage(out, res, kind, t, webpOK)
	}()
	if err != nil {
		out.Close()
		return nil, "", err
	}
	return out, mime, nil
}

func encodeImage(w io.Writer, img *image.NRGBA, kind string, t transform, webpOK bool) (string, error) {
	format := kind
	switch {
	case t.format == "webp" || t.format == "avif":
		format = t.format
	case webpOK:
		format = "webp"
	case kind == "bmp" || kind == "tiff":
		format = "jpeg"
		if !img.Opaque() {
			format = "png"
		}
	}
	quality := func(def int) int {
		if t.quality > 0 {
			return t.quality
		}
		return def
	}
	bw := bufio.NewWriter(w)
	var err error
	switch format {
	case "webp":
		err = webp.Encode(bw, img, webp.Options{Quality: quality(80), Method: 4})
	case "avif":
		err = avif.Encode(bw, img, avif.Options{Quality: quality(62), QualityAlpha: quality(62), Speed: 8})
	case "png":
		err = png.Encode(bw, img)
	case "gif":
		err = gif.Encode(bw, img, nil)
	default:
		format = "jpeg"
		err = jpeg.Encode(bw, onWhite(img), &jpeg.Options{Quality: quality(80)})
	}
	if err == nil {
		err = bw.Flush()
	}
	return "image/" + format, err
}

func onWhite(img *image.NRGBA) image.Image {
	if img.Opaque() {
		return img
	}
	dst := image.NewRGBA(img.Bounds())
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), img, img.Bounds().Min, draw.Over)
	return dst
}

// plan is what to do with a source of the given (already upright) size:
// scale all of it to rw x rh and cut cw x ch out of the result.
func (t transform) plan(sw, sh int) (rw, rh, cw, ch int) {
	w, h := t.size()
	if w == 0 && h == 0 {
		return sw, sh, sw, sh
	}
	fw, fh := float64(sw), float64(sh)
	sx, sy := float64(w)/fw, float64(h)/fh
	round := func(f float64) int { return max(1, int(math.Round(f))) }
	switch t.mode() {
	case "force":
		// Never enlarged, but the requested proportions stay.
		if m := max(sx, sy); m > 1 {
			sx, sy = sx/m, sy/m
		}
		rw, rh = round(fw*sx), round(fh*sy)
		return rw, rh, rw, rh
	case "fit":
		switch {
		case w == 0:
			sx = sy
		case h != 0:
			sx = min(sx, sy)
		}
		sx = min(sx, 1)
		rw, rh = round(fw*sx), round(fh*sx)
		return rw, rh, rw, rh
	}
	s := min(max(sx, sy), 1)
	rw, rh = round(fw*s), round(fh*s)
	return rw, rh, min(rw, w), min(rh, h)
}

// offset places the cut. dx and dy are the room left on each axis.
func (t transform) offset(img *image.NRGBA, cw, ch int) (x, y int) {
	b := img.Bounds()
	dx, dy := b.Dx()-cw, b.Dy()-ch
	x, y = dx/2, dy/2
	if dx == 0 && dy == 0 {
		return 0, 0
	}
	var ox, oy float64
	if t.x != nil {
		ox = *t.x
	}
	if t.y != nil {
		oy = *t.y
	}
	if t.gravity == "fp" {
		return min(max(int(float64(b.Dx())*ox-float64(cw)/2), 0), dx), min(max(int(float64(b.Dy())*oy-float64(ch)/2), 0), dy)
	}
	if t.gravity == "sm" {
		return busiest(img, cw, ch)
	}
	if math.Abs(ox) < 1 {
		ox *= float64(cw)
	}
	if math.Abs(oy) < 1 {
		oy *= float64(ch)
	}
	g := t.gravity
	switch {
	case strings.Contains(g, "ea"):
		x = dx - int(ox)
	case strings.Contains(g, "we"):
		x = int(ox)
	default:
		x += int(ox)
	}
	switch {
	case strings.HasPrefix(g, "no"):
		y = int(oy)
	case strings.HasPrefix(g, "so"):
		y = dy - int(oy)
	default:
		y += int(oy)
	}
	return min(max(x, 0), dx), min(max(y, 0), dy)
}

// busiest finds the cut with the most detail, for smart gravity.
func busiest(img *image.NRGBA, cw, ch int) (int, int) {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	cols, rows := make([]int, w), make([]int, h)
	luma := func(x, y int) int {
		p := img.Pix[y*img.Stride+x*4:]
		return (int(p[0])*3 + int(p[1])*6 + int(p[2])) / 10 * int(p[3]) / 255
	}
	for y := 0; y+1 < h; y++ {
		for x := 0; x+1 < w; x++ {
			v := luma(x, y)
			d := max(v-luma(x+1, y), luma(x+1, y)-v) + max(v-luma(x, y+1), luma(x, y+1)-v)
			cols[x] += d
			rows[y] += d
		}
	}
	best := func(sum []int, n int) int {
		cur := 0
		for _, v := range sum[:n] {
			cur += v
		}
		top, at := cur, 0
		for i := n; i < len(sum); i++ {
			if cur += sum[i] - sum[i-n]; cur > top {
				top, at = cur, i-n+1
			}
		}
		return at
	}
	return best(cols, cw), best(rows, ch)
}

func (t transform) apply(img image.Image, orient int) *image.NRGBA {
	b := img.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if orient >= 5 {
		sw, sh = sh, sw
	}
	rw, rh, cw, ch := t.plan(sw, sh)
	w, h := rw, rh
	if orient >= 5 {
		w, h = rh, rw
	}
	out := upright(resample(img, w, h), orient)
	x, y := t.offset(out, cw, ch)
	if cw == rw && ch == rh {
		return out
	}
	cut := image.NewNRGBA(image.Rect(0, 0, cw, ch))
	draw.Draw(cut, cut.Bounds(), out, image.Pt(x, y), draw.Src)
	return cut
}

// upright undoes the EXIF orientation.
func upright(m *image.NRGBA, orient int) *image.NRGBA {
	if orient < 2 || orient > 8 {
		return m
	}
	w, h := m.Bounds().Dx(), m.Bounds().Dy()
	ow, oh := w, h
	if orient >= 5 {
		ow, oh = h, w
	}
	out := image.NewNRGBA(image.Rect(0, 0, ow, oh))
	for y := range h {
		for x := range w {
			var ox, oy int
			switch orient {
			case 2:
				ox, oy = w-1-x, y
			case 3:
				ox, oy = w-1-x, h-1-y
			case 4:
				ox, oy = x, h-1-y
			case 5:
				ox, oy = y, x
			case 6:
				ox, oy = h-1-y, x
			case 7:
				ox, oy = h-1-y, w-1-x
			case 8:
				ox, oy = y, w-1-x
			}
			copy(out.Pix[oy*out.Stride+ox*4:][:4], m.Pix[y*m.Stride+x*4:][:4])
		}
	}
	return out
}

func exifOrientation(r io.Reader) int {
	br := bufio.NewReader(r)
	var b [4]byte
	if _, err := io.ReadFull(br, b[:2]); err != nil {
		return 1
	}
	for {
		if _, err := io.ReadFull(br, b[:4]); err != nil || b[0] != 0xff || b[1] == 0xda {
			return 1
		}
		size := int(b[2])<<8 | int(b[3]) - 2
		if size < 0 {
			return 1
		}
		if b[1] != 0xe1 {
			if _, err := br.Discard(size); err != nil {
				return 1
			}
			continue
		}
		d := make([]byte, size)
		if _, err := io.ReadFull(br, d); err != nil {
			return 1
		}
		if len(d) < 14 || string(d[:6]) != "Exif\x00\x00" {
			continue
		}
		d = d[6:]
		var o binary.ByteOrder = binary.LittleEndian
		if d[0] == 'M' {
			o = binary.BigEndian
		}
		at := int(o.Uint32(d[4:]))
		if at < 8 || at+2 > len(d) {
			return 1
		}
		for i, n := 0, int(o.Uint16(d[at:])); i < n; i++ {
			e := at + 2 + i*12
			if e+12 > len(d) {
				return 1
			}
			if o.Uint16(d[e:]) == 0x0112 {
				if v := int(o.Uint16(d[e+8:])); v >= 1 && v <= 8 {
					return v
				}
				return 1
			}
		}
		return 1
	}
}

// resample scales with a Lanczos filter one source row at a time, so beyond
// source and result it only needs a few rows of memory.
func resample(src image.Image, dw, dh int) *image.NRGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	if sw == dw && sh == dh {
		draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
		return dst
	}
	xs, ys := lanczos(sw, dw), lanczos(sh, dh)
	line := image.NewRGBA(image.Rect(0, 0, sw, 1))
	acc := map[int][]float32{}
	var free [][]float32
	cur := make([]float32, dw*4)
	first := 0 // first unfinished output row
	for y := range sh {
		draw.Draw(line, line.Bounds(), src, image.Pt(b.Min.X, b.Min.Y+y), draw.Src)
		for x, w := range xs {
			var r, g, bl, a float32
			p := line.Pix[w.from*4:]
			for i, f := range w.w {
				q := p[i*4 : i*4+4]
				r += f * float32(q[0])
				g += f * float32(q[1])
				bl += f * float32(q[2])
				a += f * float32(q[3])
			}
			cur[x*4], cur[x*4+1], cur[x*4+2], cur[x*4+3] = r, g, bl, a
		}
		for o := first; o < dh && ys[o].from <= y; o++ {
			w := ys[o]
			i := y - w.from
			if i >= len(w.w) {
				continue
			}
			row := acc[o]
			if row == nil {
				if n := len(free); n > 0 {
					row, free = free[n-1], free[:n-1]
					clear(row)
				} else {
					row = make([]float32, dw*4)
				}
				acc[o] = row
			}
			f := w.w[i]
			for k, v := range cur {
				row[k] += f * v
			}
			if i == len(w.w)-1 {
				store(dst.Pix[o*dst.Stride:], row)
				delete(acc, o)
				free = append(free, row)
				if o == first {
					first++
				}
			}
		}
		for first < dh && acc[first] == nil && ys[first].from+len(ys[first].w) <= y+1 {
			first++
		}
	}
	return dst
}

// store converts premultiplied sums to straight alpha.
func store(pix []uint8, row []float32) {
	clip := func(f float32) uint8 { return uint8(min(max(f+0.5, 0), 255)) }
	for i := 0; i < len(row); i += 4 {
		a := row[i+3]
		if a <= 0.5 {
			continue
		}
		k := float32(1)
		if a < 254.5 {
			k = 255 / a
		}
		pix[i], pix[i+1], pix[i+2], pix[i+3] = clip(row[i]*k), clip(row[i+1]*k), clip(row[i+2]*k), clip(a)
	}
}

type weights struct {
	from int
	w    []float32
}

func lanczos(src, dst int) []weights {
	scale := float64(src) / float64(dst)
	fs := max(scale, 1)
	support := 3 * fs
	sinc := func(x float64) float64 {
		if x == 0 {
			return 1
		}
		return math.Sin(math.Pi*x) / (math.Pi * x)
	}
	out := make([]weights, dst)
	for i := range out {
		c := (float64(i)+0.5)*scale - 0.5
		from, to := max(0, int(math.Ceil(c-support))), min(src-1, int(math.Floor(c+support)))
		w, sum := make([]float32, to-from+1), 0.0
		for j := range w {
			x := (float64(from+j) - c) / fs
			v := 0.0
			if math.Abs(x) < 3 {
				v = sinc(x) * sinc(x/3)
			}
			w[j] = float32(v)
			sum += v
		}
		for j := range w {
			w[j] /= float32(sum)
		}
		out[i] = weights{from, w}
	}
	return out
}

// resizeGIF keeps animations; a single frame is handled like any image.
func resizeGIF(r io.Reader, w io.Writer, t transform, webpOK bool, pixels int) (string, error) {
	g, err := gif.DecodeAll(r)
	if err != nil {
		return "", err
	}
	bounds := image.Rect(0, 0, g.Config.Width, g.Config.Height)
	canvas := image.NewNRGBA(bounds)
	if len(g.Image) > maxFrames {
		g.Image = g.Image[:maxFrames]
	}
	if len(g.Image) == 1 {
		draw.Draw(canvas, bounds, g.Image[0], image.Point{}, draw.Src)
		return encodeImage(w, t.apply(canvas, 1), "gif", t, webpOK)
	}
	if pixels*len(g.Image) > 10*maxImagePixels {
		return "", errImage(400, msgBigImage)
	}
	out := &gif.GIF{LoopCount: g.LoopCount}
	for i, frame := range g.Image {
		var before *image.NRGBA
		if i < len(g.Disposal) && g.Disposal[i] == gif.DisposalPrevious {
			before = image.NewNRGBA(bounds)
			copy(before.Pix, canvas.Pix)
		}
		draw.Draw(canvas, frame.Bounds(), frame, frame.Bounds().Min, draw.Over)
		small := t.apply(canvas, 1)
		pal := frame.Palette
		if !small.Opaque() {
			pal = append(color.Palette{color.Transparent}, pal[:min(len(pal), 255)]...)
		}
		p := image.NewPaletted(small.Bounds(), pal)
		draw.Draw(p, p.Rect, small, image.Point{}, draw.Src)
		out.Image, out.Delay, out.Disposal = append(out.Image, p), append(out.Delay, g.Delay[i]), append(out.Disposal, gif.DisposalBackground)
		switch {
		case before != nil:
			canvas = before
		case i < len(g.Disposal) && g.Disposal[i] == gif.DisposalBackground:
			draw.Draw(canvas, frame.Bounds(), image.Transparent, image.Point{}, draw.Src)
		}
	}
	return "image/gif", gif.EncodeAll(w, out)
}
