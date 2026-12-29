//go:build compat

package storage

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"strings"
	"testing"

	_ "github.com/gen2brain/avif"
	_ "golang.org/x/image/webp"
)

// maxDistance is how far, on average, a colour channel (0-255) may be off;
// encoders and resamplers are not the same.
const maxDistance = 6

func describe(b string) string {
	c, format, err := image.DecodeConfig(strings.NewReader(b))
	if err != nil {
		return fmt.Sprintf("no image: %v, %q", err, b[:min(len(b), 80)])
	}
	s := fmt.Sprintf("%s %dx%d", format, c.Width, c.Height)
	if format == "gif" {
		if g, err := gif.DecodeAll(strings.NewReader(b)); err == nil {
			s += fmt.Sprintf(" %d frames", len(g.Image))
		}
	}
	return s
}

func distance(a, b string) float64 {
	if a == b {
		return 0
	}
	x, _, err1 := image.Decode(strings.NewReader(a))
	y, _, err2 := image.Decode(strings.NewReader(b))
	if err1 != nil || err2 != nil {
		return math.Inf(1)
	}
	r := x.Bounds()
	p, q := image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy())), image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy()))
	draw.Draw(p, p.Rect, x, r.Min, draw.Src)
	draw.Draw(q, q.Rect, y, y.Bounds().Min, draw.Src)
	sum := 0.0
	for i := range p.Pix {
		sum += math.Abs(float64(p.Pix[i]) - float64(q.Pix[i]))
	}
	return sum / float64(len(p.Pix))
}

// picture has a gradient and a different colour in every corner.
func picture(w, h int, alpha bool) *image.NRGBA {
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := color.NRGBA{uint8(255 * x / w), uint8(255 * y / h), 90, 255}
			switch {
			case x < w/5 && y < h/5:
				c = color.NRGBA{250, 10, 10, 255}
			case x > w-w/5 && y > h-h/5:
				c = color.NRGBA{10, 10, 250, 255}
			case alpha && (x-w/2)*(x-w/2)+(y-h/2)*(y-h/2) < h*h/16:
				c = color.NRGBA{}
			}
			m.SetNRGBA(x, y, c)
		}
	}
	return m
}

func encode(f func(*bytes.Buffer) error) string {
	var b bytes.Buffer
	if err := f(&b); err != nil {
		panic(err)
	}
	return b.String()
}

// rotated adds an EXIF block that says the camera was turned.
func rotated(jpg string, orientation byte) string {
	tiff := "II*\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00" + string([]byte{orientation, 0, 0, 0}) + "\x00\x00\x00\x00"
	app := "Exif\x00\x00" + tiff
	n := len(app) + 2
	return jpg[:2] + "\xff\xe1" + string([]byte{byte(n >> 8), byte(n)}) + app + jpg[2:]
}

func TestImages(t *testing.T) {
	setup(t)
	jpg := encode(func(b *bytes.Buffer) error {
		return jpeg.Encode(b, picture(400, 300, false), &jpeg.Options{Quality: 95})
	})
	files := map[string][2]string{
		"p.jpg":    {"image/jpeg", jpg},
		"p.png":    {"image/png", encode(func(b *bytes.Buffer) error { return png.Encode(b, picture(400, 300, true)) })},
		"exif.jpg": {"image/jpeg", rotated(jpg, 6)},
		"text.jpg": {"image/jpeg", "this is not a picture"},
		"p.svg":    {"image/svg+xml", `<svg xmlns="http://www.w3.org/2000/svg" width="40" height="30"><rect width="40" height="30" fill="red"/></svg>`},
		"p.gif": {"image/gif", encode(func(b *bytes.Buffer) error {
			g := &gif.GIF{}
			for i := range 3 {
				f := image.NewPaletted(image.Rect(0, 0, 80, 60), color.Palette{color.Black, color.White, color.RGBA{255, 0, 0, 255}})
				for x := range 20 {
					for y := range 60 {
						f.SetColorIndex(x+i*20, y, uint8(1+i%2))
					}
				}
				g.Image, g.Delay = append(g.Image, f), append(g.Delay, 10)
			}
			return gif.EncodeAll(b, g)
		})},
	}
	steps := []call{bucket("st-img", `,"public":true`), bucket("st-priv", ``)}
	for _, n := range []string{"p.jpg", "p.png", "exif.jpg", "text.jpg", "p.svg", "p.gif"} {
		steps = append(steps, upload("st-img/"+n, service, files[n][1], map[string]string{"Content-Type": files[n][0]}))
	}
	steps = append(steps, upload("st-priv/p.jpg", service, jpg, map[string]string{"Content-Type": "image/jpeg"}))
	run(t, steps...)

	const pub = "/render/image/public/st-img/"
	get := func(path string, kv ...string) call {
		h := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			h[kv[i]] = kv[i+1]
		}
		c := call{method: "GET", path: path, head: h, image: true, skip: []string{"Content-Length"}}
		if len(kv) > 0 {
			c.name = path + " " + kv[0] + " " + kv[1]
		}
		return c
	}
	steps = nil
	for _, q := range []string{"width=100", "height=100", "width=100&height=100", "width=100&height=100&resize=contain", "width=100&height=100&resize=fill",
		"width=100&height=100&resize=cover", "width=800", "width=800&height=800", "width=350&height=350", "width=500&height=200", "width=200&height=500", "width=500&height=500&resize=fill", "width=500&height=500&resize=contain", "width=100&quality=30", "width=100&format=origin", "", "quality=50", "width=50&height=200&resize=cover",
		"width=0", "width=-1", "width=a", "width=100&resize=zoom", "quality=10", "quality=101", "format=png", "width=99999", "width=100&height=100&resize=cover&gravity=so"} {
		steps = append(steps, get(pub+"p.jpg?"+q))
	}
	for _, f := range []string{"p.png", "exif.jpg", "p.gif", "p.svg", "text.jpg", "none.jpg"} {
		steps = append(steps, get(pub+f+"?width=40"), get(pub+f+"?width=40&height=40&resize=contain"))
	}
	webp := []string{"Accept", "image/webp,*/*"}
	steps = append(steps,
		get(pub+"p.jpg?width=100", webp...), get(pub+"p.png?width=100", webp...), get(pub+"p.jpg?width=100&format=origin", webp...),
		get(pub+"p.jpg?width=100", "Accept", "image/avif,image/webp"), get(pub+"p.jpg?width=100&format=avif"),
		get(pub+"p.jpg?width=100&download=x.jpg"), get(pub+"p.jpg?width=100", "Range", "bytes=0-9"),
		get(pub+"p.jpg?width=100", "If-None-Match", "*"),
		get("/render/image/authenticated/st-priv/p.jpg?width=100"),
		get("/render/image/public/st-priv/p.jpg?width=100"),
		call{name: "authenticated", method: "GET", path: "/render/image/authenticated/st-priv/p.jpg?width=100", auth: service, image: true, skip: []string{"Content-Length"}},
		call{name: "anon", method: "GET", path: "/render/image/authenticated/st-priv/p.jpg?width=100", auth: anon},
		call{name: "sign", method: "POST", path: "/object/sign/st-priv/p.jpg", auth: service, body: `{"expiresIn":60,"transform":{"width":120,"height":60,"resize":"cover"}}`, save: map[string]string{"url": "signedURL"}},
		get("{{url}}"),
		call{name: "sign origin", method: "POST", path: "/object/sign/st-priv/p.jpg", auth: service, body: `{"expiresIn":60,"transform":{"width":120,"format":"origin","quality":40}}`, save: map[string]string{"url": "signedURL"}},
		get("{{url}}", webp...),
		get("/render/image/sign/st-priv/p.jpg?token=abc"),
	)
	run(t, steps...)
}
