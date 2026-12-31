package console

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	testEncRaw        = 0
	testEncCopyRect   = 1
	testEncTightPNG   = -260
	testEncDesktopSiz = -223
)

var testColor = color.RGBA{10, 20, 30, 255}

// fakeConsole is the server side of one console connection.
type fakeConsole struct {
	t    *testing.T
	conn *websocket.Conn
}

func (f *fakeConsole) send(b []byte) {
	// The client may already have what it needs and be gone.
	_ = f.conn.WriteMessage(websocket.BinaryMessage, b)
}

func (f *fakeConsole) read() []byte {
	_, b, err := f.conn.ReadMessage()
	if err != nil {
		return nil
	}
	return b
}

// waitClosed keeps the connection open and silent until the client leaves.
func (f *fakeConsole) waitClosed() {
	for f.read() != nil {
	}
}

func (f *fakeConsole) handshake(w, h uint16) {
	f.send([]byte("RFB 003.008\n"))
	if got := string(f.read()); got != "RFB 003.008\n" {
		f.t.Errorf("client version = %q", got)
	}
	f.send([]byte{1, 1})
	f.read()
	f.send([]byte{0, 0, 0, 0})
	f.read()
	init := u16(w, h)
	init = append(init, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0)
	init = append(init, 0, 0, 0, 2, 'v', 'm')
	f.send(init)
	if enc := f.read(); len(enc) != 28 || enc[0] != 2 {
		f.t.Errorf("SetEncodings = %v", enc)
	}
	if req := f.read(); !bytes.Equal(req, append([]byte{3, 0, 0, 0, 0, 0}, u16(w, h)...)) {
		f.t.Errorf("first update request = %v", req)
	}
}

func u16(vs ...uint16) []byte {
	var b []byte
	for _, v := range vs {
		b = binary.BigEndian.AppendUint16(b, v)
	}
	return b
}

func rect(x, y, w, h uint16, enc int32, body ...byte) []byte {
	b := binary.BigEndian.AppendUint32(u16(x, y, w, h), uint32(enc))
	return append(b, body...)
}

func fill(x, y, w, h uint16, c color.RGBA) []byte {
	return rect(x, y, w, h, testEncTightPNG, 0x80, c.R, c.G, c.B)
}

func update(rects ...[]byte) []byte {
	b := append([]byte{0, 0}, u16(uint16(len(rects)))...)
	return append(b, bytes.Join(rects, nil)...)
}

func compactLen(n int) []byte {
	switch {
	case n < 1<<7:
		return []byte{byte(n)}
	case n < 1<<14:
		return []byte{byte(n)&127 | 128, byte(n >> 7)}
	}
	return []byte{byte(n)&127 | 128, byte(n>>7)&127 | 128, byte(n >> 14)}
}

func solid(w, h int, c color.RGBA) *image.RGBA {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(m, m.Bounds(), image.NewUniform(c), image.Point{}, draw.Src)
	return m
}

func pngRect(x, y, w, h uint16, m image.Image) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, m)
	return rect(x, y, w, h, testEncTightPNG, append(append([]byte{0xA0}, compactLen(b.Len())...), b.Bytes()...)...)
}

func jpegRect(x, y, w, h uint16, m image.Image) []byte {
	var b bytes.Buffer
	_ = jpeg.Encode(&b, m, &jpeg.Options{Quality: 100})
	return rect(x, y, w, h, testEncTightPNG, append(append([]byte{0x90}, compactLen(b.Len())...), b.Bytes()...)...)
}

func serve(t *testing.T, script func(*fakeConsole)) Target {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }, Subprotocols: []string{"binary"}}
	done := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		script(&fakeConsole{t: t, conn: conn})
	}))
	t.Cleanup(func() { <-done; srv.Close() })
	return Target{URL: "wss" + strings.TrimPrefix(srv.URL, "https") + "/443;cst-SECRET", Origin: srv.URL, Insecure: true}
}

func capture(t *testing.T, limit time.Duration, script func(*fakeConsole)) (*Screenshot, error) {
	t.Helper()
	target := serve(t, script)
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	return Capture(ctx, target)
}

func mustCapture(t *testing.T, script func(*fakeConsole)) *Screenshot {
	t.Helper()
	s, err := capture(t, 5*time.Second, script)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func wantArea(t *testing.T, s *Screenshot, r image.Rectangle, c color.RGBA, tolerance int) {
	t.Helper()
	near := func(a, b uint8) bool { d := int(a) - int(b); return d <= tolerance && -d <= tolerance }
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			g := s.Image.RGBAAt(x, y)
			if !near(g.R, c.R) || !near(g.G, c.G) || !near(g.B, c.B) || g.A != 255 {
				t.Fatalf("pixel %d,%d = %v, want %v", x, y, g, c)
			}
		}
	}
}

func wantComplete(t *testing.T, s *Screenshot, want bool) {
	t.Helper()
	if s.Complete != want {
		t.Fatalf("Complete = %v, want %v", s.Complete, want)
	}
}

func TestCaptureFill(t *testing.T) {
	s := mustCapture(t, func(f *fakeConsole) {
		f.handshake(4, 2)
		f.send(update(fill(0, 0, 4, 2, testColor)))
		f.waitClosed()
	})
	wantComplete(t, s, true)
	wantArea(t, s, image.Rect(0, 0, 4, 2), testColor, 0)
}

func TestCaptureRawIsBGR(t *testing.T) {
	s := mustCapture(t, func(f *fakeConsole) {
		f.handshake(4, 2)
		f.send(update(rect(0, 0, 4, 2, testEncRaw, bytes.Repeat([]byte{30, 20, 10, 0}, 8)...)))
		f.waitClosed()
	})
	wantComplete(t, s, true)
	wantArea(t, s, image.Rect(0, 0, 4, 2), testColor, 0)
}

func TestCapturePNGAndJPEG(t *testing.T) {
	s := mustCapture(t, func(f *fakeConsole) {
		f.handshake(4, 2)
		f.send(update(pngRect(0, 0, 2, 2, solid(2, 2, testColor)), jpegRect(2, 0, 2, 2, solid(2, 2, testColor))))
		f.waitClosed()
	})
	wantComplete(t, s, true)
	wantArea(t, s, image.Rect(0, 0, 2, 2), testColor, 0)
	wantArea(t, s, image.Rect(2, 0, 4, 2), testColor, 8)
}

func TestCaptureCopyRect(t *testing.T) {
	s := mustCapture(t, func(f *fakeConsole) {
		f.handshake(4, 2)
		f.send(update(fill(0, 0, 2, 2, testColor), rect(2, 0, 2, 2, testEncCopyRect, 0, 0, 0, 0)))
		f.waitClosed()
	})
	wantComplete(t, s, true)
	wantArea(t, s, image.Rect(0, 0, 4, 2), testColor, 0)
}

func TestCaptureSplitFrames(t *testing.T) {
	s := mustCapture(t, func(f *fakeConsole) {
		f.handshake(4, 2)
		for _, b := range update(fill(0, 0, 4, 2, testColor)) {
			f.send([]byte{b})
		}
		f.waitClosed()
	})
	wantComplete(t, s, true)
	wantArea(t, s, image.Rect(0, 0, 4, 2), testColor, 0)
}

func TestCaptureOverlapIsNotComplete(t *testing.T) {
	s, err := capture(t, 200*time.Millisecond, func(f *fakeConsole) {
		f.handshake(4, 2)
		f.send(update(fill(0, 0, 2, 2, testColor), fill(0, 0, 2, 2, testColor)))
		f.waitClosed()
	})
	if err != nil {
		t.Fatal(err)
	}
	wantComplete(t, s, false)
	wantArea(t, s, image.Rect(0, 0, 2, 2), testColor, 0)
}

func TestCaptureAcks(t *testing.T) {
	s := mustCapture(t, func(f *fakeConsole) {
		f.handshake(4, 2)
		f.send([]byte{127, 0, 0, 8, 0, 0, 0, 0x20})
		f.send(update(fill(0, 0, 2, 2, testColor)))
		if got := f.read(); !bytes.Equal(got, []byte{127, 4, 0, 8, 1, 0, 0, 0}) {
			f.t.Errorf("ACK = %v", got)
		}
		if got := f.read(); !bytes.Equal(got, []byte{3, 1, 0, 0, 0, 0, 0, 4, 0, 2}) {
			f.t.Errorf("update request = %v", got)
		}
		f.send(update(fill(2, 0, 2, 2, testColor)))
		f.waitClosed()
	})
	wantComplete(t, s, true)
}

func TestCaptureServerClosesMidway(t *testing.T) {
	s := mustCapture(t, func(f *fakeConsole) {
		f.handshake(4, 2)
		f.send(update(fill(0, 0, 2, 2, testColor)))
	})
	wantComplete(t, s, false)
	wantArea(t, s, image.Rect(0, 0, 2, 2), testColor, 0)
}

func TestCaptureNoPixels(t *testing.T) {
	start := time.Now()
	_, err := capture(t, 200*time.Millisecond, func(f *fakeConsole) {
		f.handshake(4, 2)
		f.waitClosed()
	})
	if !errors.Is(err, ErrNoPixels) {
		t.Fatalf("err = %v, want ErrNoPixels", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %s", d)
	}
}

func TestCaptureResize(t *testing.T) {
	blue := color.RGBA{0, 0, 200, 255}
	s := mustCapture(t, func(f *fakeConsole) {
		f.handshake(4, 2)
		f.send(update(fill(0, 0, 4, 2, testColor), rect(0, 0, 2, 2, testEncDesktopSiz), fill(0, 0, 2, 2, blue)))
		f.waitClosed()
	})
	wantComplete(t, s, true)
	if got := s.Image.Bounds(); got != image.Rect(0, 0, 2, 2) {
		t.Fatalf("bounds = %v", got)
	}
	wantArea(t, s, image.Rect(0, 0, 2, 2), blue, 0)
}

func TestCaptureRejectsBadSizes(t *testing.T) {
	for name, msg := range map[string][]byte{
		"rectangle outside the screen": update(fill(3, 0, 2, 2, testColor)),
		"copy from outside the screen": update(rect(0, 0, 2, 2, testEncCopyRect, 0, 3, 0, 0)),
		"huge resize":                  update(rect(0, 0, 65535, 65535, testEncDesktopSiz)),
		"PNG larger than rectangle":    update(pngRect(0, 0, 2, 2, solid(4, 2, testColor))),
		"empty but outside, tall":      update(fill(0, 0, 0, 9, testColor)),
		"empty but outside, right":     update(rect(9, 0, 0, 1, testEncRaw)),
		"unknown encoding":             update(rect(0, 0, 2, 2, 12345)),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := capture(t, 5*time.Second, func(f *fakeConsole) {
				f.handshake(4, 2)
				f.send(msg)
				f.waitClosed()
			})
			if err == nil || errors.Is(err, ErrNoPixels) {
				t.Fatalf("err = %v, want a protocol error", err)
			}
		})
	}
}

func TestCaptureErrorHidesTicket(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	for _, url := range []string{
		"wss" + strings.TrimPrefix(srv.URL, "https") + "/443;cst-SECRET",
		"wss://bad host/443;cst-SECRET",
	} {
		_, err := Capture(context.Background(), Target{URL: url, Insecure: true})
		if err == nil {
			t.Fatal("want an error")
		}
		if strings.Contains(err.Error(), "cst-SECRET") {
			t.Fatalf("error leaks the ticket: %v", err)
		}
	}
}

// Data that has already arrived must not keep us busy past the time limit.
func TestCaptureStopsMidUpdate(t *testing.T) {
	const side = 4096
	rects := make([][]byte, 5000)
	for i := range rects {
		rects[i] = fill(0, 0, side, side-1, testColor)
	}
	start := time.Now()
	s, err := capture(t, 500*time.Millisecond, func(f *fakeConsole) {
		f.handshake(side, side)
		f.send(update(rects...))
		f.waitClosed()
	})
	if err != nil {
		t.Fatal(err)
	}
	wantComplete(t, s, false)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %s", d)
	}
}
