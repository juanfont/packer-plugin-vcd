package console

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg" // decoder for TightPNG JPEG rectangles
	_ "image/png"  // decoder for TightPNG PNG rectangles
)

// maxSide bounds the screen size a server can make us allocate.
const maxSide = 8192

// framebuffer is the screen as received so far.
type framebuffer struct {
	img     *image.RGBA
	covered []bool // one per pixel, because rectangles overlap
	missing int
}

func newFramebuffer(w, h int) (*framebuffer, error) {
	if w < 1 || h < 1 || w > maxSide || h > maxSide {
		return nil, fmt.Errorf("unsupported screen size %dx%d", w, h)
	}
	fb := &framebuffer{
		img:     image.NewRGBA(image.Rect(0, 0, w, h)),
		covered: make([]bool, w*h),
		missing: w * h,
	}
	draw.Draw(fb.img, fb.img.Bounds(), image.Black, image.Point{}, draw.Src)
	return fb, nil
}

func (fb *framebuffer) complete() bool { return fb.missing == 0 }
func (fb *framebuffer) empty() bool    { return fb.missing == len(fb.covered) }

func (fb *framebuffer) check(r image.Rectangle) error {
	// Not Rectangle.In, which accepts any empty rectangle wherever it is.
	size := fb.img.Bounds().Max
	if r.Min.X < 0 || r.Min.Y < 0 || r.Max.X > size.X || r.Max.Y > size.Y {
		return fmt.Errorf("rectangle %v is outside the %v screen", r, size)
	}
	return nil
}

func (fb *framebuffer) markCovered(r image.Rectangle) {
	width := fb.img.Bounds().Dx()
	for y := r.Min.Y; y < r.Max.Y; y++ {
		row := fb.covered[y*width+r.Min.X : y*width+r.Max.X]
		for i, done := range row {
			if !done {
				row[i] = true
				fb.missing--
			}
		}
	}
}

func (fb *framebuffer) fill(r image.Rectangle, c color.Color) {
	draw.Draw(fb.img, r, image.NewUniform(c), image.Point{}, draw.Src)
	fb.markCovered(r)
}

// raw draws 32-bit pixels stored as blue, green, red, unused.
func (fb *framebuffer) raw(r image.Rectangle, data []byte) {
	for y := r.Min.Y; y < r.Max.Y; y++ {
		row := fb.img.Pix[fb.img.PixOffset(r.Min.X, y):]
		for x := 0; x < r.Dx(); x++ {
			row[4*x], row[4*x+1], row[4*x+2], row[4*x+3] = data[2], data[1], data[0], 255
			data = data[4:]
		}
	}
	fb.markCovered(r)
}

func (fb *framebuffer) copyRect(r image.Rectangle, from image.Point) error {
	if err := fb.check(image.Rectangle{Min: from, Max: from.Add(r.Size())}); err != nil {
		return fmt.Errorf("copy source: %w", err)
	}
	draw.Draw(fb.img, r, fb.img, from, draw.Src)
	fb.markCovered(r)
	return nil
}

// encoded draws a PNG or JPEG that must be exactly the size of r.
func (fb *framebuffer) encoded(r image.Rectangle, data []byte) error {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("decoding rectangle: %w", err)
	}
	if cfg.Width != r.Dx() || cfg.Height != r.Dy() {
		return fmt.Errorf("image is %dx%d but its rectangle is %dx%d", cfg.Width, cfg.Height, r.Dx(), r.Dy())
	}
	m, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("decoding rectangle: %w", err)
	}
	draw.Draw(fb.img, r, m, m.Bounds().Min, draw.Over)
	fb.markCovered(r)
	return nil
}
