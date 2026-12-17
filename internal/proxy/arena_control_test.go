package proxy

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"cascade/internal/auth"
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
		PublicGameHost:   "cascade.example",
		GameListenAddr:   ":5123",
		DefaultBackendID: "backend-a",
		RWArena:          config.RWArenaConfig{Lobby: "avalon"},
		Backends: []config.BackendConfig{
			{ID: "backend-a", JumpPort: 5124, RWArenaNativeServerUUID: "verified-server"},
			{ID: "backend-b", JumpPort: 5125, RWArenaNativeServerUUID: "different-server"},
			{ID: "backend-c", JumpPort: 5126},
		},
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
		{name: "transfer missing previous attempt", hello: hello, forcedID: "backend-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code := validateArenaHello(tc.hello, local, cfg, tc.forcedID); code != "rw_selection_invalid" {
				t.Fatalf("got error code %q", code)
			}
		})
	}
	jumpConn := arenaControlLocalConn{Conn: nil, addr: &net.TCPAddr{Port: 5124}}
	transfer := hello
	transfer.Port = 5124
	transfer.PreviousAttemptID = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	if code := validateArenaHello(transfer, jumpConn, cfg, "backend-a"); code != "" {
		t.Fatalf("valid jump transfer refused: %s", code)
	}
	for _, backend := range cfg.Backends[1:] {
		transfer.Port = backend.JumpPort
		jumpConn.addr = &net.TCPAddr{Port: backend.JumpPort}
		if code := validateArenaHello(transfer, jumpConn, cfg, backend.ID); code != "rw_selection_invalid" {
			t.Fatalf("unverified jump accepted for %s: %q", backend.ID, code)
		}
	}
	transfer.Port = 5123
	if code := validateArenaHello(transfer, local, cfg, ""); code != "" {
		t.Fatalf("valid return transfer refused: %s", code)
	}
	unconfigured := cfg
	unconfigured.GameListenAddr = ":0"
	if code := validateArenaHello(transfer, local, unconfigured, ""); code != "rw_selection_invalid" {
		t.Fatalf("unconfigured main transfer was not rejected: %q", code)
	}
	if ports, ok := arenaTransferPorts(cfg); !ok || len(ports) != 2 || ports[0] != 5123 || ports[1] != 5124 {
		t.Fatalf("unexpected transfer ports: %v, ok=%t", ports, ok)
	}
	unconfigured = cfg
	unconfigured.DefaultBackendID = "backend-c"
	if ports, ok := arenaTransferPorts(unconfigured); !ok || len(ports) != 0 {
		t.Fatalf("transfers advertised without a verified default UUID: %v, ok=%t", ports, ok)
	}
	if code := validateArenaHello(transfer, local, unconfigured, ""); code != "rw_selection_invalid" {
		t.Fatalf("unverified main transfer accepted: %q", code)
	}
}

func TestEnhancedArenaHandlerRegistersAndConsumesBeforeReady(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	cfg := config.Config{
		PublicGameHost:   "cascade.example",
		GameListenAddr:   ":5123",
		DefaultBackendID: "backend-a",
		RWArena:          config.RWArenaConfig{Lobby: "avalon"},
		Backends:         []config.BackendConfig{{ID: "backend-a", JumpPort: 5124, RWArenaNativeServerUUID: "verified-server"}},
	}
	serverConn := arenaControlLocalConn{Conn: server, addr: &net.TCPAddr{Port: 5123}}
	api := &fakeArenaAdmissionClient{
		grant: &auth.RWArenaGrant{
			CoreUUID: "0123456789abcdef0123456789abcdef",
			LaunchID: "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC",
		},
		pending: 1,
	}
	result := make(chan struct {
		admission *arenaAdmission
		ok        bool
	}, 1)
	go func() {
		admission, ok := handleEnhancedArenaConnection(t.Context(), serverConn, cfg, "", api,
			func() ([]int, bool) { return arenaTransferPorts(cfg) }, func() bool { return true })
		result <- struct {
			admission *arenaAdmission
			ok        bool
		}{admission, ok}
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
	var challenge struct {
		Version   int    `json:"v"`
		Type      string `json:"type"`
		AttemptID string `json:"attempt_id"`
		Challenge string `json:"challenge"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := readArenaTestFrame(client, &challenge); err != nil {
		t.Fatal(err)
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, challenge.ExpiresAt)
	if err != nil || challenge.Version != 1 || challenge.Type != "challenge" ||
		!validArenaOpaque(challenge.AttemptID) || !validArenaOpaque(challenge.Challenge) ||
		time.Until(expiresAt) <= 0 || time.Until(expiresAt) > arenaChallengeTTL {
		t.Fatalf("unexpected challenge frame: %+v (%v)", challenge, err)
	}
	var ready struct {
		Version       int    `json:"v"`
		Type          string `json:"type"`
		AttemptID     string `json:"attempt_id"`
		TransferPorts []int  `json:"transfer_ports"`
	}
	if err := readArenaTestFrame(client, &ready); err != nil {
		t.Fatal(err)
	}
	if ready.Version != 1 || ready.Type != "ready" || ready.AttemptID != challenge.AttemptID ||
		len(ready.TransferPorts) != 2 || ready.TransferPorts[0] != 5123 || ready.TransferPorts[1] != 5124 {
		t.Fatalf("unexpected ready frame: %+v", ready)
	}
	got := <-result
	if !got.ok || got.admission == nil || got.admission.grant.CoreUUID != api.grant.CoreUUID ||
		api.consumeCalls != 2 || api.selection.Lobby != "avalon" || api.selection.Host != "cascade.example" ||
		api.selection.Port != 5123 || api.attempt.ID != challenge.AttemptID ||
		api.attempt.Challenge != challenge.Challenge || !validArenaOpaque(api.attempt.Connection) {
		t.Fatalf("unexpected admission or service calls: %+v api=%+v", got, api)
	}
}

func TestEnhancedArenaHandlerFailsClosedWithoutArenaClient(t *testing.T) {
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
		_, ok := handleEnhancedArenaConnection(t.Context(), serverConn, cfg, "", nil, nil, func() bool { return true })
		if ok {
			t.Error("admission succeeded without Arena API")
		}
		close(result)
	}()
	frame, err := arenaControlFrame([]byte(`{"v":1,"type":"hello","lobby_id":"avalon","host":"cascade.example","port":5123}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(frame); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Version int    `json:"v"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	}
	if err := readArenaTestFrame(client, &got); err != nil {
		t.Fatal(err)
	}
	if got.Version != 1 || got.Type != "error" || got.Code != "rw_dependency_unavailable" {
		t.Fatalf("unexpected control response: %+v", got)
	}
	<-result
}

type fakeArenaAdmissionClient struct {
	selection    auth.RWArenaSelection
	attempt      auth.RWArenaAttempt
	grant        *auth.RWArenaGrant
	pending      int
	consumeCalls int
	registerErr  error
	consumeErr   error
	submitCalls  int
	submitUUID   string
	submitName   string
	submitErr    error
}

func (f *fakeArenaAdmissionClient) RegisterChallenge(_ context.Context, selection auth.RWArenaSelection, attempt auth.RWArenaAttempt) error {
	f.selection, f.attempt = selection, attempt
	return f.registerErr
}

func (f *fakeArenaAdmissionClient) ConsumeChallenge(_ context.Context, attempt auth.RWArenaAttempt) (*auth.RWArenaGrant, bool, error) {
	f.consumeCalls++
	if attempt != f.attempt {
		return nil, false, errors.New("unexpected challenge correlation")
	}
	if f.consumeErr != nil {
		return nil, false, f.consumeErr
	}
	if f.pending > 0 {
		f.pending--
		return nil, true, nil
	}
	return f.grant, false, nil
}

func (f *fakeArenaAdmissionClient) SubmitPendingBinding(_ context.Context, attempt auth.RWArenaAttempt, gameUUID, gameName string) error {
	if attempt != f.attempt {
		return errors.New("unexpected pending binding correlation")
	}
	f.submitCalls++
	f.submitUUID, f.submitName = gameUUID, gameName
	return f.submitErr
}

func readArenaTestFrame(conn net.Conn, dst any) error {
	var header [4]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size == 0 || size > arenaControlFrameLimit {
		return errArenaControlFrame
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return err
	}
	return json.Unmarshal(payload, dst)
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
