// Package console takes screenshots of VMware Cloud Director VM consoles.
//
// The console speaks RFB (VNC) with VMware extensions over a WebSocket.
package console

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// Target says how to reach a console.
type Target struct {
	URL      string // wss URL. It contains the ticket, so it must never be logged.
	Origin   string
	Insecure bool // accept invalid TLS certificates
}

// Screenshot is the console screen at one moment.
type Screenshot struct {
	Image    *image.RGBA
	Complete bool // every pixel was received; missing ones are black
}

// ErrNoPixels means the console was reached but sent no picture.
var ErrNoPixels = errors.New("console sent no image data")

// maxData bounds a single rectangle or WebSocket message.
const maxData = 32 << 20

const (
	encRaw         = 0
	encCopyRect    = 1
	encTightPNG    = -260
	encDesktopSize = -223

	serverCapUpdateAck = 0x20
)

// clientEncodings are the encodings we announce. Without the VMware ones the
// server closes the connection. VMware's FrameStamp is left out on purpose: it
// adds a rectangle type that is of no use here.
var clientEncodings = []int32{
	encCopyRect,
	encTightPNG,
	encDesktopSize,
	1464686203, // VMware ServerPush2
	1464686202, // VMware ServerCaps
	-23,        // JPEG quality 10
}

// Capture connects to a console and returns its screen. It returns when every
// pixel has arrived or ctx ends; in the latter case, or if the connection
// drops, the picture may be partial.
func Capture(ctx context.Context, t Target) (*Screenshot, error) {
	conn, err := dial(ctx, t)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetReadLimit(maxData)

	// Closing the connection is what unblocks a pending read. Read deadlines
	// don't work here: they permanently break a gorilla/websocket connection.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	s := &session{ctx: ctx, conn: conn}
	if err := s.handshake(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("console handshake failed: %w", err)
	}

	for !s.fb.complete() {
		if err := s.readMessage(); err != nil {
			var broken *connError
			if !errors.As(err, &broken) {
				return nil, fmt.Errorf("invalid console data: %w", err)
			}
			if s.fb.empty() {
				return nil, fmt.Errorf("%w: %v", ErrNoPixels, broken.err)
			}
			break
		}
	}
	return &Screenshot{Image: s.fb.img, Complete: s.fb.complete()}, nil
}

func dial(ctx context.Context, t Target) (*websocket.Conn, error) {
	d := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		Subprotocols:     []string{"binary"},
		HandshakeTimeout: 30 * time.Second,
		TLSClientConfig:  &tls.Config{InsecureSkipVerify: t.Insecure},
	}
	header := http.Header{}
	if t.Origin != "" {
		header.Set("Origin", t.Origin)
	}
	conn, resp, err := d.DialContext(ctx, t.URL, header)
	if err == nil {
		return conn, nil
	}
	if resp != nil {
		return nil, fmt.Errorf("failed to connect to console: HTTP status %d", resp.StatusCode)
	}
	// url.Error quotes the URL, and with it the ticket.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return nil, fmt.Errorf("failed to connect to console: %s", strings.ReplaceAll(err.Error(), t.URL, "<redacted>"))
}

// connError is a failed or closed connection, as opposed to invalid data.
type connError struct{ err error }

func (e *connError) Error() string { return e.err.Error() }
func (e *connError) Unwrap() error { return e.err }

type session struct {
	ctx     context.Context
	conn    *websocket.Conn
	pending []byte // rest of the last WebSocket frame
	fb      *framebuffer
	bpp     byte
	useAck  bool
	ackSeq  uint16
}

// Read joins WebSocket frames into a byte stream, since frame boundaries say
// nothing about RFB message boundaries.
func (s *session) Read(p []byte) (int, error) {
	// Closing the connection doesn't stop us from working through data that
	// has already arrived, which can be a lot of drawing.
	if err := s.ctx.Err(); err != nil {
		return 0, &connError{err}
	}
	for len(s.pending) == 0 {
		_, data, err := s.conn.ReadMessage()
		if err != nil {
			return 0, &connError{err}
		}
		s.pending = data
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

func (s *session) read(n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := io.ReadFull(s, b)
	return b, err
}

func (s *session) skip(n int64) error {
	if n > maxData {
		return fmt.Errorf("message of %d bytes is too large", n)
	}
	_, err := io.CopyN(io.Discard, s, n)
	return err
}

func (s *session) write(b []byte) error {
	if err := s.conn.WriteMessage(websocket.BinaryMessage, b); err != nil {
		return &connError{err}
	}
	return nil
}

func (s *session) handshake() error {
	version, err := s.read(12)
	if err != nil {
		return err
	}
	if string(version[:4]) != "RFB " {
		return errors.New("server does not speak RFB")
	}
	if err := s.write(version); err != nil {
		return err
	}

	count, err := s.read(1)
	if err != nil {
		return err
	}
	if count[0] == 0 {
		return errors.New("server refused the connection")
	}
	if _, err := s.read(int(count[0])); err != nil {
		return err
	}
	// Security type 1 is "none": the ticket in the URL is the authentication.
	if err := s.write([]byte{1}); err != nil {
		return err
	}
	result, err := s.read(4)
	if err != nil {
		return err
	}
	if code := binary.BigEndian.Uint32(result); code != 0 {
		return fmt.Errorf("authentication failed (result %d)", code)
	}

	// ClientInit: share the console with other sessions.
	if err := s.write([]byte{1}); err != nil {
		return err
	}
	init, err := s.read(24)
	if err != nil {
		return err
	}
	if err := s.skip(int64(binary.BigEndian.Uint32(init[20:]))); err != nil {
		return err
	}
	s.bpp = init[4]
	s.fb, err = newFramebuffer(be16(init), be16(init[2:]))
	if err != nil {
		return err
	}

	msg := []byte{2, 0, 0, byte(len(clientEncodings))}
	for _, e := range clientEncodings {
		msg = binary.BigEndian.AppendUint32(msg, uint32(e))
	}
	if err := s.write(msg); err != nil {
		return err
	}
	return s.requestUpdate(false)
}

func (s *session) requestUpdate(incremental bool) error {
	msg := []byte{3, 0, 0, 0, 0, 0}
	if incremental {
		msg[1] = 1
	}
	size := s.fb.img.Bounds().Size()
	msg = binary.BigEndian.AppendUint16(msg, uint16(size.X))
	msg = binary.BigEndian.AppendUint16(msg, uint16(size.Y))
	return s.write(msg)
}

func (s *session) readMessage() error {
	kind, err := s.read(1)
	if err != nil {
		return err
	}
	switch kind[0] {
	case 0:
		return s.readUpdate()
	case 1: // colour map
		h, err := s.read(5)
		if err != nil {
			return err
		}
		return s.skip(6 * int64(be16(h[3:])))
	case 2: // bell
		return nil
	case 3: // clipboard text
		h, err := s.read(7)
		if err != nil {
			return err
		}
		return s.skip(int64(binary.BigEndian.Uint32(h[3:])))
	case 127:
		return s.readVMwareMessage()
	}
	return fmt.Errorf("unknown message type %d", kind[0])
}

func (s *session) readVMwareMessage() error {
	h, err := s.read(3)
	if err != nil {
		return err
	}
	size := be16(h[1:]) // includes the 4-byte header
	if size < 4 {
		return fmt.Errorf("invalid VMware message length %d", size)
	}
	body, err := s.read(size - 4)
	if err != nil {
		return err
	}
	if h[0] == 0 && len(body) >= 4 { // ServerCaps
		s.useAck = binary.BigEndian.Uint32(body)&serverCapUpdateAck != 0
	}
	return nil
}

func (s *session) readUpdate() error {
	h, err := s.read(3)
	if err != nil {
		return err
	}
	for n := be16(h[1:]); n > 0; n-- {
		if err := s.readRect(); err != nil {
			return err
		}
	}
	if s.fb.complete() {
		return nil // we are done and about to disconnect
	}
	// Without both of these the server stops before the picture is complete.
	if s.useAck {
		ack := binary.BigEndian.AppendUint16([]byte{127, 4, 0, 8, 1, 0}, s.ackSeq)
		s.ackSeq++
		if err := s.write(ack); err != nil {
			return err
		}
	}
	return s.requestUpdate(true)
}

func (s *session) readRect() error {
	h, err := s.read(12)
	if err != nil {
		return err
	}
	x, y, w, ht := be16(h), be16(h[2:]), be16(h[4:]), be16(h[6:])
	enc := int32(binary.BigEndian.Uint32(h[8:]))

	if enc == encDesktopSize {
		// Nothing received for the old size is worth keeping.
		if s.fb, err = newFramebuffer(w, ht); err != nil {
			return err
		}
		return s.requestUpdate(false)
	}

	r := image.Rect(x, y, x+w, y+ht)
	if err := s.fb.check(r); err != nil {
		return err
	}
	switch enc {
	case encRaw:
		if s.bpp != 32 {
			return fmt.Errorf("unsupported raw pixel size: %d bits", s.bpp)
		}
		size := w * ht * 4
		if size > maxData {
			return fmt.Errorf("raw rectangle of %d bytes is too large", size)
		}
		data, err := s.read(size)
		if err != nil {
			return err
		}
		s.fb.raw(r, data)
		return nil
	case encCopyRect:
		src, err := s.read(4)
		if err != nil {
			return err
		}
		return s.fb.copyRect(r, image.Pt(be16(src), be16(src[2:])))
	case encTightPNG:
		return s.readTightPNG(r)
	}
	return fmt.Errorf("unknown rectangle encoding %d", enc)
}

func (s *session) readTightPNG(r image.Rectangle) error {
	control, err := s.read(1)
	if err != nil {
		return err
	}
	switch kind := control[0] & 0xF0; kind {
	case 0x80: // solid colour
		c, err := s.read(3)
		if err != nil {
			return err
		}
		s.fb.fill(r, color.RGBA{R: c[0], G: c[1], B: c[2], A: 255})
		return nil
	case 0x90, 0xA0: // JPEG, PNG
		size, err := s.readCompactLength()
		if err != nil {
			return err
		}
		data, err := s.read(size)
		if err != nil {
			return err
		}
		return s.fb.encoded(r, data)
	default:
		return fmt.Errorf("unknown TightPNG type 0x%x", kind)
	}
}

// readCompactLength reads a length of 7, 14 or 22 bits, low bits first.
func (s *session) readCompactLength() (int, error) {
	size := 0
	for i := 0; i < 3; i++ {
		b, err := s.read(1)
		if err != nil {
			return 0, err
		}
		if i == 2 {
			return size | int(b[0])<<14, nil
		}
		size |= int(b[0]&127) << (7 * i)
		if b[0]&128 == 0 {
			break
		}
	}
	return size, nil
}

func be16(b []byte) int { return int(binary.BigEndian.Uint16(b)) }
