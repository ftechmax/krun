package stream

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ftechmax/krun/internal/contracts"
	"github.com/ftechmax/krun/internal/streamlink"
	"github.com/gorilla/websocket"
)

func TestStreamHeadersCarryTokenOutsideURL(t *testing.T) {
	headers := streamHeaders(" token-1 ")
	if got := headers.Get("X-Krun-Session-Token"); got != "token-1" {
		t.Fatalf("session token header = %q, want %q", got, "token-1")
	}
}

const waitTimeout = 10 * time.Second

// startManager is a stand-in traffic-manager that hands every accepted client
// stream to the test.
func startManager(t *testing.T) (string, <-chan *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 4)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != streamlink.ClientPath || r.URL.Query().Get("session_id") != "session-1" {
			t.Errorf("unexpected stream request %s", r.URL)
		}
		if got := r.Header.Get("X-Krun-Session-Token"); got != "token-1" {
			t.Errorf("session token = %q, want token-1", got)
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		accepted <- conn
	}))
	t.Cleanup(server.Close)
	return server.URL, accepted
}

func attach(t *testing.T, managerAddress string, interceptPort int) *Attachment {
	t.Helper()
	attachment, err := Attach(managerAddress, "session-1", "token-1", interceptPort)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(attachment.Close)
	return attachment
}

func accept(t *testing.T, accepted <-chan *websocket.Conn) *websocket.Conn {
	t.Helper()
	select {
	case conn := <-accepted:
		t.Cleanup(func() { _ = conn.Close() })
		if err := conn.SetReadDeadline(time.Now().Add(waitTimeout)); err != nil {
			t.Fatal(err)
		}
		return conn
	case <-time.After(waitTimeout):
		t.Fatal("the helper did not attach to the manager")
		return nil
	}
}

func send(t *testing.T, conn *websocket.Conn, envelope contracts.StreamEnvelope) {
	t.Helper()
	if err := conn.WriteJSON(envelope); err != nil {
		t.Fatal(err)
	}
}

func receive(t *testing.T, conn *websocket.Conn) contracts.StreamEnvelope {
	t.Helper()
	var envelope contracts.StreamEnvelope
	if err := conn.ReadJSON(&envelope); err != nil {
		t.Fatalf("read from helper: %v", err)
	}
	return envelope
}

// startApp is the developer's local app; serve handles each connection.
func startApp(t *testing.T, serve func(net.Conn)) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

// The app answers only after the caller half-closes, so this also covers the
// response path staying open after close-write.
func TestAttachmentBridgesLocalApp(t *testing.T) {
	port := startApp(t, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		request, err := io.ReadAll(conn)
		if err != nil {
			return
		}
		_, _ = conn.Write(append([]byte("echo:"), request...))
	})
	address, accepted := startManager(t)
	attach(t, address, port)
	manager := accept(t, accepted)

	send(t, manager, contracts.StreamEnvelope{Type: contracts.StreamTypeOpen, ConnectionID: "c1"})
	send(t, manager, contracts.StreamEnvelope{Type: contracts.StreamTypeData, ConnectionID: "c1", Data: []byte("hello")})
	send(t, manager, contracts.StreamEnvelope{Type: contracts.StreamTypeCloseWrite, ConnectionID: "c1"})

	var response []byte
	for {
		envelope := receive(t, manager)
		if envelope.ConnectionID != "c1" {
			t.Fatalf("unexpected connection in %+v", envelope)
		}
		switch envelope.Type {
		case contracts.StreamTypeData:
			response = append(response, envelope.Data...)
			continue
		case contracts.StreamTypeCloseWrite:
			continue
		case contracts.StreamTypeClose:
		default:
			t.Fatalf("unexpected envelope %+v", envelope)
		}
		break
	}
	if string(response) != "echo:hello" {
		t.Fatalf("response = %q, want echo:hello", response)
	}
}

func TestAttachmentReportsAppNotListening(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()

	address, accepted := startManager(t)
	attach(t, address, port)
	manager := accept(t, accepted)

	// One refused connection must not take the session down with it.
	for _, id := range []string{"c1", "c2"} {
		send(t, manager, contracts.StreamEnvelope{Type: contracts.StreamTypeOpen, ConnectionID: id})
		envelope := receive(t, manager)
		if envelope.Type != contracts.StreamTypeError || envelope.ConnectionID != id || envelope.Message == "" {
			t.Fatalf("got %+v, want an error for %s", envelope, id)
		}
	}
}

func TestAttachmentReconnectsAndDropsOldConnections(t *testing.T) {
	opened := make(chan struct{}, 2)
	closed := make(chan struct{}, 2)
	port := startApp(t, func(conn net.Conn) {
		opened <- struct{}{}
		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()
		closed <- struct{}{}
	})
	address, accepted := startManager(t)
	attachment := attach(t, address, port)

	first := accept(t, accepted)
	send(t, first, contracts.StreamEnvelope{Type: contracts.StreamTypeOpen, ConnectionID: "c1"})
	await(t, opened, "the first connection")
	_ = first.Close()
	await(t, closed, "the first connection to be dropped with its stream")

	second := accept(t, accepted)
	send(t, second, contracts.StreamEnvelope{Type: contracts.StreamTypeOpen, ConnectionID: "c2"})
	await(t, opened, "a connection on the new stream")
	attachment.Close()
	await(t, closed, "Close to drop the connection")
}

func await(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(waitTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestAttachRejectsInvalidInput(t *testing.T) {
	for _, port := range []int{-1, 0, 65536} {
		if _, err := Attach("http://127.0.0.1:1", "session-1", "token-1", port); err == nil {
			t.Errorf("intercept port %d was accepted", port)
		}
	}
	if _, err := Attach("ftp://manager", "session-1", "token-1", 5000); err == nil {
		t.Error("an unsupported manager address was accepted")
	}
}
