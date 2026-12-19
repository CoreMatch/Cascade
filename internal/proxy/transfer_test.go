package proxy

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cascade/internal/auth"
	"cascade/internal/backend"
	"cascade/internal/config"
	"cascade/internal/database"
	"cascade/internal/plugin"
	"cascade/internal/protocol"
	"cascade/internal/transfer"
)

func TestTransferDenialOffersModeSpecificLobbyRecovery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		arena    *arenaAdmission
		guidance string
	}{
		{name: "native", guidance: "Reconnect to the lobby at lobby.example:5123."},
		{name: "enhanced", arena: &arenaAdmission{}, guidance: "Select the lobby again from the online list."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, proxy := net.Pipe()
			defer client.Close()
			defer proxy.Close()
			backend, target := net.Pipe()
			defer backend.Close()
			defer target.Close()
			for _, conn := range []net.Conn{client, proxy, backend, target} {
				_ = conn.SetDeadline(time.Now().Add(time.Second))
			}
			server := &Server{cfg: config.Config{PublicGameHost: "lobby.example", GameListenAddr: ":5123"}}
			movement := &transferRecord{receipt: transfer.Receipt{State: "bound"}}
			sess := &session{server: server, client: proxy, backend: backend, writeMu: new(sync.Mutex), movement: movement, arenaAdmission: tc.arena}
			sess.bound.Store(true)
			done := make(chan error, 1)
			go func() { done <- sess.backendToClient(t.Context()) }()
			if err := protocol.WritePacket(target, protocol.EncodeKick("Destination denied admission")); err != nil {
				t.Fatal(err)
			}
			kick, err := protocol.ReadPacket(client)
			if err != nil || kick.Type != protocol.TypeKick || !strings.Contains(string(kick.Body), tc.guidance) {
				t.Fatalf("expected lobby recovery guidance over the active mode, got %v, %v", kick, err)
			}
			if err := <-done; err == nil || movement.receipt.State != "failed" || movement.receipt.Reason != "destination_not_admitted" {
				t.Fatalf("expected terminal failure, got %+v, %v", movement.receipt, err)
			}
			if server.transfers.finish(movement, "admitted", "") {
				t.Fatal("obsolete target admission changed the failed transfer")
			}
		})
	}
}

func TestTransferDestinationDisconnectOffersLobbyRecovery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		arena    *arenaAdmission
		guidance string
	}{
		{name: "native", guidance: "Reconnect to the lobby at lobby.example:5123."},
		{name: "enhanced", arena: &arenaAdmission{}, guidance: "Select the lobby again from the online list."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, proxy := net.Pipe()
			defer client.Close()
			defer proxy.Close()
			backend, target := net.Pipe()
			defer backend.Close()
			defer target.Close()
			for _, conn := range []net.Conn{client, proxy, backend} {
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			}
			server := &Server{cfg: config.Config{PublicGameHost: "lobby.example", GameListenAddr: ":5123"}}
			movement := &transferRecord{receipt: transfer.Receipt{State: "bound"}}
			sess := &session{server: server, client: proxy, backend: backend, writeMu: new(sync.Mutex), movement: movement, arenaAdmission: tc.arena}
			sess.bound.Store(true)
			done := make(chan error, 1)
			go func() { done <- sess.backendToClient(t.Context()) }()
			if err := target.Close(); err != nil {
				t.Fatal(err)
			}
			kick, err := protocol.ReadPacket(client)
			if err != nil || kick.Type != protocol.TypeKick || !strings.Contains(string(kick.Body), tc.guidance) {
				t.Fatalf("expected lobby recovery guidance after target disconnect, got %v, %v", kick, err)
			}
			if err := <-done; err == nil || movement.receipt.State != "failed" || movement.receipt.Reason != "destination_disconnected" {
				t.Fatalf("expected terminal disconnect failure, got %+v, %v", movement.receipt, err)
			}
			if server.transfers.finish(movement, "admitted", "") {
				t.Fatal("obsolete admission changed the failed transfer")
			}
		})
	}
}

func TestTransferReconnectAndReceipt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	openListener := func() net.Listener {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	jump, game := openListener(), openListener()
	created := time.Now().UTC()
	var admitted atomic.Bool
	var contextReceived atomic.Bool
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/health":
			_ = json.NewEncoder(w).Encode(backend.Health{BackendID: "dest", Status: "ready", ForwardedSession: "v1", AdmissionStatus: "v1", TransferNamespaces: []string{"tournament"}})
		case r.URL.Path == "/v1/rooms":
			_ = json.NewEncoder(w).Encode(backend.Snapshot{BackendID: "dest", GeneratedAt: time.Now(),
				ExactJumpRoomBinding: true, Rooms: []backend.Room{{Code: "R17", CreatedAt: created, MaxPlayers: 10}}})
		case strings.HasSuffix(r.URL.Path, "join-eligibility"):
			_, _ = io.WriteString(w, `{"eligible":true}`)
		case strings.HasSuffix(r.URL.Path, "/transfer-context"):
			var body struct {
				PlayerID      string    `json:"playerId"`
				RoomCode      string    `json:"roomCode"`
				RoomCreatedAt time.Time `json:"roomCreatedAt"`
				Fixture       string    `json:"fixture"`
				Team          string    `json:"team"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.PlayerID != "player" || body.RoomCode != "R17" ||
				!body.RoomCreatedAt.Equal(created) || body.Fixture != "round-3" || body.Team != "red" {
				t.Errorf("invalid delivered transfer context: %+v", body)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			contextReceived.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/admission"):
			if !admitted.Load() {
				w.WriteHeader(http.StatusAccepted)
			} else {
				_ = json.NewEncoder(w).Encode(backend.SessionAdmission{BackendID: "dest", RoomCode: "R17", RoomCreatedAt: created})
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(control.Close)
	cfg := config.Config{
		DefaultBackendID: "dest", PublicGameHost: "127.0.0.1", RegisterTimeoutSec: 3, PendingSessionTimeoutSec: 3, HealthIntervalSec: 1,
		Backends: []config.BackendConfig{{ID: "dest", GameAddress: game.Addr().String(), ControlURL: control.URL, TrustMode: "ip", JumpPort: jump.Addr().(*net.TCPAddr).Port}},
	}
	dir, err := backend.NewDirectory(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: cfg, directory: dir, logger: log.New(io.Discard, "", 0),
		signer: &tokenSigner{issuer: "test", keyID: "test", key: key},
		rdb:    &fakeAuthCache{uuid: "account", ok: true}, db: &fakeStore{binding: &database.PlayerBinding{HAUserUUID: "account", CBH: 1}},
	}
	dir.Start(ctx)
	waitUntil(t, 4*time.Second, func() bool { return len(dir.JumpRooms("")) == 1 })
	go func() { _ = s.serveGame(ctx, jump, "dest") }()
	received := make(chan protocol.PreregisterInfo, 1)
	go func() {
		conn, err := game.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := backend.ReadPreamble(conn); err != nil {
			t.Error(err)
			return
		}
		pre, err := protocol.ReadPacket(conn)
		if err != nil {
			t.Error(err)
			return
		}
		info, err := protocol.DecodePreregister(pre.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if err := protocol.WritePacket(conn, protocol.Packet{Type: protocol.TypePreregister}); err != nil {
			t.Error(err)
			return
		}
		if _, err := protocol.ReadPacket(conn); err != nil {
			t.Error(err)
			return
		}
		if !contextReceived.Load() {
			t.Error("native registration arrived before transfer context acknowledgement")
		}
		received <- info
		<-ctx.Done()
	}()
	peer, conn := net.Pipe()
	defer peer.Close()
	defer conn.Close()
	_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	lobby := "LOBBY"
	source := &session{server: s, sessionID: "source", client: conn, writeMu: new(sync.Mutex), backendClient: &backend.Client{ID: "lobby"},
		playerID: "player", playerName: "Player", authenticated: true, haUserUUID: "account"}
	source.admittedRoom.Store(&lobby)
	source.updateGuidanceIdentity()
	s.transfers.track(source)
	grant := transfer.Grant{Principal: "service", Sources: []string{"lobby"}, Targets: []string{"dest"}, Players: []string{"player"}}
	req := transfer.Request{RequestID: "req", SourceSessionID: "source", TargetBackendID: "dest",
		Extensions: &transfer.Extensions{Tournament: &transfer.Tournament{Fixture: "round-3", Team: "red"}},
	}
	if _, err := s.RequestTransfer(ctx, grant, req); err != transfer.ErrDenied {
		t.Fatalf("transfer without namespace grant returned %v", err)
	}
	veto := newVetoFakePlugin(`{"allowed":false,"reason":"fixture blocked this assignment"}`)
	pluginHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/manifest":
			veto.signWrite(w, http.StatusOK, []byte(`{"schema":"cascade-plugin/manifest","protocol":"cascade-plugin/v1","id":"service","version":"1","events":{"player.lobby_ready":{"versions":[1]},"player.route":{"versions":[1],"veto":true},"player.routed":{"versions":[1]}}}`))
		default:
			veto.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(pluginHTTP.Close)
	hubCfg := plugin.NewConfig()
	hubCfg.Entries = []plugin.Entry{{
		Name: "service", BaseURL: pluginHTTP.URL, Secrets: []string{vetoTestSecretHex},
		TransferPrincipal: "service", LobbyReady: true, VetoEvents: []string{plugin.EventPlayerRoute},
	}}
	hub, err := plugin.New(hubCfg, plugin.ProxyInfo{}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Close)
	s.plugins = hub
	waitUntil(t, 2*time.Second, func() bool { return hub.HasLobbyReadyRecipient("service") })
	source.lobbyReady.Store(&lobbyArrival{ref: "arrival", authVersion: source.guidanceIdentity.Load().version, expires: time.Now().Add(time.Minute)})
	grant.LobbyArrivals = true
	grant.Namespaces = []string{"tournament"}
	req.LobbyArrivalRef = "arrival"
	if _, err := s.RequestTransfer(ctx, grant, req); err != transfer.ErrDenied || source.entryCommitted.Load() {
		t.Fatalf("veto did not leave the player in the lobby: %v", err)
	}
	veto.mu.Lock()
	veto.routeVerdict = `{"allowed":true}`
	veto.mu.Unlock()

	result := make(chan error, 1)
	go func() {
		_, err := s.RequestTransfer(ctx, grant, req)
		result <- err
	}()
	redirect, err := protocol.ReadPacket(peer)
	if err != nil || redirect.Type != protocol.TypeReconnectTo {
		t.Fatalf("redirect missing: %v", err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, func() bool { return veto.count(plugin.EventPlayerRouted) == 1 })
	selector := regexp.MustCompile(`~goto~_[A-Z2-7]{26}`).FindString(string(redirect.Body))
	if strings.Contains(string(redirect.Body), "round-3") || strings.Contains(string(redirect.Body), "red") {
		t.Fatal("transfer parameters leaked into reconnect packet")
	}
	if selector == "" {
		t.Fatal("redirect did not use an opaque exact transfer selector")
	}
	if receipt, err := s.RequestTransfer(ctx, grant, req); err != nil || receipt.State != "redirected" {
		t.Fatalf("idempotent receipt %+v: %v", receipt, err)
	}
	changed := req
	changed.Extensions = &transfer.Extensions{Tournament: &transfer.Tournament{Fixture: "round-3", Team: "blue"}}
	if _, err := s.RequestTransfer(ctx, grant, changed); err != transfer.ErrConflict {
		t.Fatalf("changed request returned %v", err)
	}
	if _, err := s.TransferReceipt(transfer.Grant{Principal: "another"}, req.RequestID); err != transfer.ErrMissing {
		t.Fatalf("other principal accessed receipt: %v", err)
	}
	if record := s.transfers.take(selector, 1, nil); record != nil {
		t.Fatal("wrong listener consumed ticket")
	}
	connect := func() net.Conn {
		t.Helper()
		client, err := net.DialTimeout("tcp", jump.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
		pre := protocol.NewWriter()
		_ = pre.String("client")
		pre.Int32(2)
		pre.Int32(176)
		pre.Int32(0)
		_ = pre.MaybeString(selector)
		if err := protocol.WritePacket(client, pre.Packet(protocol.TypePreregisterReceive)); err != nil {
			t.Fatal(err)
		}
		return client
	}
	target := connect()
	if pkt, err := protocol.ReadPacket(target); err != nil || pkt.Type != protocol.TypePreregister {
		t.Fatalf("target preregistration failed: %v", err)
	}
	register := protocol.NewWriter()
	_ = register.String("network")
	register.Raw(make([]byte, 12))
	_ = register.String("Player")
	_ = register.MaybeString("")
	_ = register.String("team")
	_ = register.String("player")
	if err := protocol.WritePacket(target, register.Packet(protocol.TypeRegisterPlayer)); err != nil {
		t.Fatal(err)
	}
	select {
	case info := <-received:
		if info.Query != "R17" {
			t.Fatalf("backend received selector %q instead of exact room", info.Query)
		}
	case <-ctx.Done():
		t.Fatal("registration did not reach destination")
	}
	if receipt, _ := s.TransferReceipt(grant, req.RequestID); receipt.State != "bound" {
		t.Fatalf("registration alone changed receipt to %s", receipt.State)
	}
	replay := connect()
	if pkt, err := protocol.ReadPacket(replay); err != nil || pkt.Type != protocol.TypeKick {
		t.Fatalf("ticket replay not denied: %v", err)
	}
	admitted.Store(true)
	waitUntil(t, 4*time.Second, func() bool {
		receipt, _ := s.TransferReceipt(grant, req.RequestID)
		return receipt.State == "admitted" && receipt.Room.CreatedAt.Equal(created)
	})
}

func TestTransferTicketRequiresOriginalEnhancedAttempt(t *testing.T) {
	record := &transferRecord{target: backend.JumpRoom{Port: 5127}, previousAttempt: "source-attempt",
		selector: "~goto~_test", expires: time.Now().Add(time.Minute),
	}
	book := &transfers{tickets: map[string]*transferRecord{record.selector: record}}
	for _, attempt := range []*arenaAdmission{
		nil, {transfer: false, previousAttempt: "source-attempt"}, {transfer: true, previousAttempt: "different-attempt"},
	} {
		if book.take(record.selector, 5127, attempt) != nil {
			t.Fatal("mismatched proof consumed Enhanced ticket")
		}
	}
	proof := &arenaAdmission{transfer: true, previousAttempt: "source-attempt"}
	if book.take(record.selector, 5127, proof) != record || book.take(record.selector, 5127, proof) != nil {
		t.Fatal("original proof did not consume the ticket exactly once")
	}
}

func TestTransferCompletionIsRecordedBeforeNotificationAndOnlyOnce(t *testing.T) {
	book := &transfers{}
	key := transferKey{"caller", "request"}
	record := &transferRecord{receipt: transfer.Receipt{RequestID: "request", State: "bound"}}
	book.records = map[transferKey]*transferRecord{key: record}
	var calls int
	record.onCompleted = func(result transfer.Receipt) {
		calls++
		current, ok := book.receipt(key)
		if !ok || current != result || current.State != "admitted" {
			t.Fatalf("notification before terminal receipt: %+v", current)
		}
	}
	book.finish(record, "admitted", "")
	book.finish(record, "expired", "admission_deadline")
	book.finish(record, "failed", "destination_not_admitted")
	if calls != 1 {
		t.Fatalf("notified %d times", calls)
	}
}

func TestHostedCloseReturnsThroughExactDefaultLobby(t *testing.T) {
	for _, enhanced := range []bool{false, true} {
		name := "stock"
		if enhanced {
			name = "enhanced"
		}
		t.Run(name, func(t *testing.T) { exerciseHostedReturn(t, enhanced) })
	}
}

func exerciseHostedReturn(t *testing.T, enhanced bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	created := time.Now().UTC()
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/health":
			_ = json.NewEncoder(w).Encode(backend.Health{BackendID: "lobby", Status: "ready", ForwardedSession: "v1", AdmissionStatus: "v1"})
		case r.URL.Path == "/v1/rooms":
			_ = json.NewEncoder(w).Encode(backend.Snapshot{BackendID: "lobby", GeneratedAt: time.Now(),
				ExactJumpRoomBinding: true, Rooms: []backend.Room{{Code: "L", CreatedAt: created, MaxPlayers: 10, ChatDiscoverable: new(true)}}})
		case strings.HasSuffix(r.URL.Path, "join-eligibility"):
			_, _ = io.WriteString(w, `{"eligible":true}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(control.Close)
	cfg := config.Config{
		GameListenAddr: ":5123", PublicGameHost: "lobby.example", DefaultBackendID: "lobby", HealthIntervalSec: 1,
		RWArena:  config.RWArenaConfig{Room: "L"},
		Backends: []config.BackendConfig{{ID: "lobby", GameAddress: "127.0.0.1:5124", ControlURL: control.URL, TrustMode: "ip", RWArenaNativeServerUUID: "verified"}},
	}
	dir, err := backend.NewDirectory(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dir.Start(ctx)
	s := &Server{cfg: cfg, directory: dir, rdb: &fakeAuthCache{uuid: "account", ok: true}}
	s.arenaTLS = &tls.Config{}
	s.armorialAPI = hostedProofService{}
	s.arenaRollout.negotiating = true
	s.arenaPorts = map[int]context.Context{5123: ctx}
	waitUntil(t, 4*time.Second, func() bool {
		route, ok := s.normalLobbyReturn()
		return ok && route.Backend.SupportsAdmissionStatus()
	})
	if len(dir.JumpRooms("")) != 0 {
		t.Fatal("fixture should have no advertised jump port")
	}
	peer, conn := net.Pipe()
	defer peer.Close()
	defer conn.Close()
	_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	source := &session{server: s, sessionID: "source", client: conn, writeMu: new(sync.Mutex), readAdmission: true,
		backendClient: &backend.Client{ID: "hosted-child"}, playerID: "player", playerName: "Player",
		authenticated: true, haUserUUID: "account"}
	room := "hosted-child-room"
	source.admittedRoom.Store(&room)
	const previous = "previous-socket"
	var verification *arenaAdmission
	if enhanced {
		source.arenaAdmission = &arenaAdmission{attempt: auth.RWArenaAttempt{ID: previous}}
		source.arenaVerified.Store(true)
		verification = &arenaAdmission{transfer: true, previousAttempt: previous}
	}
	source.updateGuidanceIdentity()
	done := make(chan struct{})
	go func() { defer close(done); source.returnFromHostedRoom(ctx) }()
	pkt, err := protocol.ReadPacket(peer)
	if err != nil || pkt.Type != protocol.TypeReconnectTo || !strings.Contains(string(pkt.Body), "lobby.example:5123/~goto~_") {
		t.Fatalf("closure did not produce an exact lobby transfer: %v", err)
	}
	<-done
	selector := regexp.MustCompile(`~goto~_[A-Z2-7]{26}`).FindString(string(pkt.Body))
	if enhanced && s.transfers.take(selector, 5123, nil) != nil {
		t.Fatal("stock connection consumed an Enhanced return")
	}
	record := s.transfers.take(selector, 5123, verification)
	if record == nil || !record.returnToLobby || record.target.Code != "L" || !record.target.CreatedAt.Equal(created) {
		t.Fatalf("closure ticket did not select the current lobby: %+v", record)
	}
}

func TestCommittedOutgoingTransferSuppressesHostedReturnLoop(t *testing.T) {
	session := &session{hostedEntry: &hostedTicket{room: &hostedRoom{}}}
	session.bound.Store(true)
	if !session.shouldReturnFromHostedRoom(true, true) {
		t.Fatal("closed hosted room did not retain its lobby return")
	}
	session.entryCommitted.Store(true)
	if session.shouldReturnFromHostedRoom(true, true) {
		t.Fatal("closed source generated a second redirect after its transfer committed")
	}
}
