package driver

import (
	"bytes"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// consoleServer accepts one WMKS connection, does the RFB handshake and hands
// the connection to script. It returns a ticket for it.
func consoleServer(t *testing.T, script func(*websocket.Conn)) *MksTicket {
	t.Helper()
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }, Subprotocols: []string{"binary"}}
	return ticketFor(t, func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		send := func(b []byte) { _ = conn.WriteMessage(websocket.BinaryMessage, b) }
		recv := func() { _, _, _ = conn.ReadMessage() }
		send([]byte("RFB 003.008\n"))
		recv()
		send([]byte{1, 1})
		recv()
		send([]byte{0, 0, 0, 0})
		recv()
		init := append([]byte{0, 4, 0, 2}, make([]byte, 20)...)
		send(init)
		recv() // SetEncodings
		recv() // first update request
		script(conn)
	})
}

func ticketFor(t *testing.T, h http.HandlerFunc) *MksTicket {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	host, portText, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return &MksTicket{Host: host, Port: port, Ticket: "cst-SECRET"}
}

func waitClosed(conn *websocket.Conn) {
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

func TestReaderSurvivesQuietScreen(t *testing.T) {
	got := make(chan []byte, 1)
	ticket := consoleServer(t, func(conn *websocket.Conn) {
		time.Sleep(700 * time.Millisecond)
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte{0, 0, 0, 0})
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, msg, _ := conn.ReadMessage()
		got <- msg
	})
	c := NewWMKSClient(ticket, WithInsecure(true))
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if msg := <-got; len(msg) != 10 || msg[0] != 3 || msg[1] != 1 {
		t.Fatalf("reply to a late screen update = %v, want an incremental update request", msg)
	}
}

func TestCloseUnblocksReader(t *testing.T) {
	c := NewWMKSClient(consoleServer(t, waitClosed), WithInsecure(true))
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_ = c.Close()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Close took %s", d)
	}
	_ = c.Close()
}

func TestConnectErrorHidesTicket(t *testing.T) {
	ticket := ticketFor(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	err := NewWMKSClient(ticket, WithInsecure(true)).Connect()
	if err == nil {
		t.Fatal("want an error")
	}
	if strings.Contains(err.Error(), "cst-SECRET") || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v, want the status and no ticket", err)
	}
}

func TestConsoleTarget(t *testing.T) {
	ticket := &MksTicket{Host: "h", Port: 443, Ticket: "cst-1"}
	got := ticket.ConsoleTarget(true)
	if got.URL != "wss://h:443/443;/cst-1" || got.URL != ticket.WebSocketURL() {
		t.Errorf("URL = %q", got.URL)
	}
	if got.Origin != "https://h" || !got.Insecure {
		t.Errorf("Origin = %q, Insecure = %v", got.Origin, got.Insecure)
	}
}

// A screen update split across frames can look like a VMware message, so the
// content of these must stay out of the log.
func TestServerMessageContentIsNotLogged(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	(&WMKSClient{}).handleServerMessage([]byte{127, 99, 0, 8, 222, 173, 190, 239})
	if strings.Contains(out.String(), "222 173 190 239") {
		t.Fatalf("log contains message content: %s", out.String())
	}
}
