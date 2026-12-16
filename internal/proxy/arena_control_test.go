package proxy

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"cascade/internal/config"
)

func TestReadArenaHelloStrictV1(t *testing.T) {
	valid := `{"v":1,"type":"hello","lobby_id":"avalon","host":"cascade.example","port":5123}`
	for _, tc := range []struct {
		name    string
		payload string
		valid   bool
	}{
		{name: "valid", payload: valid, valid: true},
		{name: "transfer correlation", payload: `{"v":1,"type":"hello","lobby_id":"avalon","host":"cascade.example","port":5123,"previous_attempt_id":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}`, valid: true},
		{name: "duplicate property", payload: strings.Replace(valid, `"type":"hello"`, `"type":"hello","type":"hello"`, 1)},
		{name: "unknown property", payload: strings.TrimSuffix(valid, "}") + `,"extra":true}`},
		{name: "wrong version", payload: strings.Replace(valid, `"v":1`, `"v":2`, 1)},
		{name: "float port", payload: strings.Replace(valid, `"port":5123`, `"port":5123.0`, 1)},
		{name: "IP host", payload: strings.Replace(valid, "cascade.example", "127.0.0.1", 1)},
		{name: "padded correlation", payload: strings.TrimSuffix(valid, "}") + `,"previous_attempt_id":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := writeArenaFramePipe(t, []byte(tc.payload))
			defer conn.Close()
			hello, err := readArenaHello(conn)
			if (err == nil) != tc.valid {
				t.Fatalf("readArenaHello error = %v, valid=%t", err, tc.valid)
			}
			if tc.valid && (hello.LobbyID != "avalon" || hello.Host != "cascade.example" || hello.Port != 5123) {
				t.Fatalf("unexpected hello: %+v", hello)
			}
		})
	}
}

func TestReadArenaHelloRejectsMalformedFrames(t *testing.T) {
	for _, payload := range [][]byte{
		{},
		[]byte(`[]`),
		[]byte(`{"v":1,"type":"hello","lobby_id":"avalon","host":"cascade.example","port":5123} {}`),
		{0xff},
	} {
		t.Run(string(payload), func(t *testing.T) {
			conn := writeArenaFramePipe(t, payload)
			defer conn.Close()
			if _, err := readArenaHello(conn); err == nil {
				t.Fatal("malformed frame was accepted")
			}
		})
	}
}

func TestValidateArenaHelloBindsConfiguredSelection(t *testing.T) {
	local := arenaControlLocalConn{Conn: nil, addr: &net.TCPAddr{Port: 5123}}
	cfg := config.Config{
		PublicGameHost: "cascade.example",
		RWArena:        config.RWArenaConfig{Lobby: "avalon"},
	}
	hello := arenaHello{LobbyID: "avalon", Host: "CASCADE.EXAMPLE.", Port: 5123}
	if code := validateArenaHello(hello, local, cfg, ""); code != "" {
		t.Fatalf("valid destination refused: %s", code)
	}
	for _, tc := range []struct {
		name     string
		hello    arenaHello
		forcedID string
	}{
		{name: "different lobby", hello: arenaHello{LobbyID: "other", Host: hello.Host, Port: hello.Port}},
		{name: "different hostname", hello: arenaHello{LobbyID: hello.LobbyID, Host: "other.example", Port: hello.Port}},
		{name: "different ingress port", hello: arenaHello{LobbyID: hello.LobbyID, Host: hello.Host, Port: 5124}},
		{name: "jump listener not enabled for transfer", hello: hello, forcedID: "backend-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code := validateArenaHello(tc.hello, local, cfg, tc.forcedID); code != "rw_selection_invalid" {
				t.Fatalf("got error code %q", code)
			}
		})
	}
}

func TestEnhancedArenaHandlerFailsClosedWithFramedError(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	cfg := config.Config{
		PublicGameHost: "cascade.example",
		RWArena:        config.RWArenaConfig{Lobby: "avalon"},
	}
	serverConn := arenaControlLocalConn{Conn: server, addr: &net.TCPAddr{Port: 5123}}
	result := make(chan struct{})
	go func() {
		handleEnhancedArenaConnection(t.Context(), serverConn, cfg, "")
		close(result)
	}()
	frame, err := arenaControlFrame([]byte(`{"v":1,"type":"hello","lobby_id":"avalon","host":"cascade.example","port":5123}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(frame); err != nil {
		t.Fatal(err)
	}
	if err := client.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var header [4]byte
	if _, err := io.ReadFull(client, header[:]); err != nil {
		t.Fatal(err)
	}
	size := int(header[0])<<24 | int(header[1])<<16 | int(header[2])<<8 | int(header[3])
	body := make([]byte, size)
	if _, err := io.ReadFull(client, body); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Version int    `json:"v"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.Version != 1 || got.Type != "error" || got.Code != "rw_dependency_unavailable" {
		t.Fatalf("unexpected control response: %+v", got)
	}
	<-result
}

func writeArenaFramePipe(t *testing.T, payload []byte) net.Conn {
	t.Helper()
	server, client := net.Pipe()
	frame := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(payload)))
	copy(frame[4:], payload)
	go func() { _, _ = client.Write(frame) }()
	return server
}

type arenaControlLocalConn struct {
	net.Conn
	addr net.Addr
}

func (c arenaControlLocalConn) LocalAddr() net.Addr { return c.addr }
