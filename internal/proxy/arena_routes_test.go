package proxy

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"cascade/internal/auth"
	"cascade/internal/backend"
	"cascade/internal/config"
	"cascade/internal/database"
	"cascade/internal/protocol"
)

type arenaRouteTestStore struct{ database.Store }

func TestV3TransferRoutesThroughTicketNotPreviousDestination(t *testing.T) {
	destination := &gyllirDestination{ID: "lobby-destination"}
	for _, tc := range []struct {
		name  string
		arena *arenaAdmission
		query string
		want  bool
	}{
		{name: "plain", arena: nil, want: false},
		{name: "initial v3 selection", arena: &arenaAdmission{v3: true, destination: destination}, want: true},
		{name: "v3 transfer ticket", arena: &arenaAdmission{v3: true, transfer: true, destination: destination}, query: transferPrefix + "ticket", want: false},
		{name: "v3 reconnect without ticket", arena: &arenaAdmission{v3: true, transfer: true, destination: destination}, want: true},
		{name: "v2 transfer", arena: &arenaAdmission{transfer: true, destination: destination}, query: transferPrefix + "ticket", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := usesGyllirAdmissionDestination(tc.arena, tc.query); got != tc.want {
				t.Fatalf("usesGyllirAdmissionDestination() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestArenaReturnPinsCurrentLobbyAfterWithdrawal(t *testing.T) {
	created := time.Now().UTC().Truncate(time.Second)
	rooms := `[{"code":"LOBBY","players":1,"maxPlayers":8,"chatDiscoverable":true,"createdAt":"` + created.Format(time.RFC3339Nano) + `"}]`
	control, game, forwarded := startJumpBackendWithBinding(t, "default", rooms, true)
	jumpControl, jumpGame, _ := startJumpBackendWithBinding(t, "jump", `[{"code":"JUMP","maxPlayers":8}]`, true)
	otherControl, otherGame, _ := startJumpBackendWithBinding(t, "other", `[{"code":"OTHER","maxPlayers":8}]`, true)
	cfg := config.Config{
		GameListenAddr: "127.0.0.1:5123", PublicGameHost: "cascade.example",
		DefaultBackendID: "default", HealthIntervalSec: 1, RoomSnapshotIntervalSec: 1,
		RWArena: config.RWArenaConfig{Room: "LOBBY"},
		Backends: []config.BackendConfig{
			{ID: "default", ControlURL: control, GameAddress: game, TrustMode: "open", RWArenaNativeServerUUID: "verified-server"},
			{ID: "jump", ControlURL: jumpControl, GameAddress: jumpGame, TrustMode: "open", JumpPort: 5124, RWArenaNativeServerUUID: "verified-server"},
			{ID: "other", ControlURL: otherControl, GameAddress: otherGame, TrustMode: "open", JumpPort: 5125, RWArenaNativeServerUUID: "different-server"},
		},
	}
	dir, err := backend.NewDirectory(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dir.Start(t.Context())
	s := &Server{
		cfg: cfg, directory: dir, logger: log.New(io.Discard, "", 0),
		db: &arenaRouteTestStore{}, arenaTLS: &tls.Config{}, arenaAPI: &fakeArenaAdmissionClient{},
		arenaRollout: arenaRollout{negotiating: true},
		arenaPorts:   map[int]context.Context{5123: t.Context(), 5124: t.Context()},
	}
	var lobby backend.JumpRoom
	waitUntil(t, 3*time.Second, func() bool {
		var ok bool
		lobby, ok = s.arenaLobbyReturn()
		return ok
	})
	source := &session{server: s, backendClient: &backend.Client{ID: "jump"}}
	if routes := source.roomRoutes(); len(routes) != 1 || routes[0].Code != "OTHER" {
		t.Fatalf("stock routes should include OTHER and exclude the Enhanced return: %v", routes)
	}
	source.arenaVerified.Store(true)
	if routes := source.roomRoutes(); len(routes) != 1 || routeKey(routes[0]) != routeKey(lobby) {
		t.Fatalf("verified player cannot select the main lobby after withdrawal: %v", routes)
	}

	preregister := func(admission *arenaAdmission, selector string) net.Conn {
		t.Helper()
		peer, proxy := net.Pipe()
		t.Cleanup(func() { peer.Close() })
		_ = peer.SetDeadline(time.Now().Add(time.Second))
		go s.handleRoutedConnectionWithArena(t.Context(), proxy, "", nil, admission)
		w := protocol.NewWriter()
		if err := w.String("com.corrodinggames.rts"); err != nil {
			t.Fatal(err)
		}
		w.Int32(2)
		w.Int32(176)
		w.Int32(0)
		if err := w.MaybeString(selector); err != nil {
			t.Fatal(err)
		}
		if err := protocol.WritePacket(peer, w.Packet(protocol.TypePreregisterReceive)); err != nil {
			t.Fatal(err)
		}
		return peer
	}
	current := jumpRoomSelector(lobby)
	stale := lobby
	stale.CreatedAt = created.Add(-time.Second)
	const hostedKey = "stock-hosted-ticket"
	s.hosted = &hostedLobby{tickets: map[string]*hostedTicket{
		hostedKey: {room: &hostedRoom{}},
	}}
	for _, tc := range []struct {
		name      string
		admission *arenaAdmission
		selector  string
	}{
		{"plaintext", nil, current},
		{"initial Enhanced", &arenaAdmission{}, current},
		{"stale instance", &arenaAdmission{transfer: true}, jumpRoomSelector(stale)},
		{"unverified hosted room", &arenaAdmission{transfer: true}, hostedSelectorPrefix + hostedKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := preregister(tc.admission, tc.selector)
			packet, err := protocol.ReadPacket(peer)
			if err != nil || packet.Type != protocol.TypeKick {
				t.Fatalf("expected rejection before backend selection: %v, %v", packet, err)
			}
		})
	}
	if s.hosted.useTicket(hostedKey) == nil {
		t.Fatal("Enhanced admission consumed a stock hosted ticket")
	}
	preregister(&arenaAdmission{transfer: true}, current)
	select {
	case packet := <-forwarded:
		info, err := protocol.DecodePreregister(packet.Body)
		if err != nil || info.Query != "LOBBY" {
			t.Fatalf("incorrect lobby preregistration: %+v (%v)", info, err)
		}
	case <-time.After(time.Second):
		t.Fatal("return did not reach the main backend")
	}
}

func TestChecksNativeServerUUIDBeforeForwardingPreregistration(t *testing.T) {
	for _, tc := range []struct {
		name, expected, actual string
		wantKick, hosted       bool
	}{
		{name: "compatible", expected: "verified-server", actual: "verified-server"},
		{name: "backend drift", expected: "verified-server", actual: "different-server", wantKick: true},
		{name: "stock", actual: "different-server"},
		{name: "stock hosted", expected: "entry-server", actual: "entry-server", hosted: true},
		{name: "stock hosted drift", expected: "entry-server", actual: "manager-server", hosted: true, wantKick: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			player, downstream := net.Pipe()
			upstream, game := net.Pipe()
			defer player.Close()
			defer downstream.Close()
			defer upstream.Close()
			defer game.Close()
			deadline := time.Now().Add(time.Second)
			for _, conn := range []net.Conn{player, downstream, upstream, game} {
				_ = conn.SetDeadline(deadline)
			}
			sess := &session{server: &Server{}, client: downstream, backend: upstream, writeMu: new(sync.Mutex), arenaServerUUID: tc.expected}
			if tc.hosted {
				sess.arenaServerUUID = ""
				sess.hostedEntry = &hostedTicket{room: &hostedRoom{nativeServerUUID: tc.expected}}
			}
			done := make(chan error, 1)
			go func() { done <- sess.backendToClient(t.Context()) }()
			w := protocol.NewWriter()
			if err := w.String("com.corrodinggames.rts"); err != nil {
				t.Fatal(err)
			}
			w.Int32(2)
			w.Int32(176)
			w.Int32(0)
			if err := w.String("Avalon"); err != nil {
				t.Fatal(err)
			}
			if err := w.String(tc.actual); err != nil {
				t.Fatal(err)
			}
			if err := protocol.WritePacket(game, w.Packet(protocol.TypePreregister)); err != nil {
				t.Fatal(err)
			}
			packet, err := protocol.ReadPacket(player)
			want := int32(protocol.TypePreregister)
			if tc.wantKick {
				want = protocol.TypeKick
			}
			if err != nil || packet.Type != want || sess.nativeServerUUIDVerified.Load() != (tc.expected != "" && !tc.wantKick) {
				t.Fatalf("got packet type %d, UUID verified %t, error %v", packet.Type, sess.nativeServerUUIDVerified.Load(), err)
			}
			observed := sess.observedNativeServerUUID.Load()
			if (!tc.wantKick && (observed == nil || *observed != tc.actual)) || (tc.wantKick && observed != nil) {
				t.Fatal("session recorded an incorrect backend UUID")
			}
			_ = game.Close()
			<-done
		})
	}
}

func TestArenaProjectionRequiresEveryLiveTLSRoute(t *testing.T) {
	main, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer main.Close()
	jump, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer jump.Close()
	jumpPort := jump.Addr().(*net.TCPAddr).Port
	cfg := config.Config{
		GameListenAddr:   main.Addr().String(),
		DefaultBackendID: "backend-a",
		Backends: []config.BackendConfig{
			{ID: "backend-a", JumpPort: jumpPort, RWArenaNativeServerUUID: "verified-server"},
		},
	}
	ready := &Server{
		cfg: cfg, db: &arenaRouteTestStore{}, arenaTLS: &tls.Config{}, arenaAPI: &fakeArenaAdmissionClient{},
		arenaRollout: arenaRollout{negotiating: true, publishing: true},
	}
	serve := func(listener net.Listener, backend string) <-chan error {
		done := make(chan error, 1)
		go func() { done <- ready.serveGame(t.Context(), listener, backend) }()
		return done
	}
	wait := func(done <-chan error) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("listener did not stop")
		}
	}
	if _, _, published := ready.ArenaLobbyRoutes(); published {
		t.Fatal("advertised ports before serving any listener")
	}
	mainDone := serve(main, "")
	if _, _, published := ready.ArenaLobbyRoutes(); published {
		t.Fatal("advertised incomplete routes")
	}
	jumpDone := serve(jump, "backend-a")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	expected := []int{main.Addr().(*net.TCPAddr).Port, jumpPort}
	slices.Sort(expected)
	for {
		if ports, _, published := ready.ArenaLobbyRoutes(); published {
			if !slices.Equal(ports, expected) {
				t.Fatalf("unexpected live ports: %v", ports)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("complete routes did not become ready")
		case <-ticker.C:
		}
	}
	if stopped, _ := ready.StopArenaNegotiation(); stopped {
		t.Fatal("negotiation stopped before withdrawal")
	}
	ready.WithdrawArenaLobby()
	if ports, enhanced, published := ready.ArenaLobbyRoutes(); !enhanced || published || !slices.Equal(ports, expected) {
		t.Fatalf("draining advertised incorrect routes: %v, enhanced=%t, published=%t", ports, enhanced, published)
	}
	jump.Close()
	wait(jumpDone)
	if _, enhanced, _ := ready.ArenaLobbyRoutes(); enhanced {
		t.Fatal("transfer routes stayed advertised after a listener stopped")
	}
	main.Close()
	wait(mainDone)
}

func TestArenaWithdrawalDrainsLiveTLSWithoutClosingListener(t *testing.T) {
	serverTLS, clientTLS := arenaProbeTLS(t)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	defer func() {
		ln.Close()
		<-done
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	s := &Server{
		cfg: config.Config{
			GameListenAddr: ln.Addr().String(), PublicGameHost: clientTLS.ServerName,
			DefaultBackendID: "backend-a",
			RWArena:          config.RWArenaConfig{Lobby: "avalon"},
			Backends:         []config.BackendConfig{{ID: "backend-a", RWArenaNativeServerUUID: "verified-server"}},
		},
		arenaTLS: serverTLS, db: &arenaRouteTestStore{},
		arenaAPI:     &fakeArenaAdmissionClient{grant: &auth.RWArenaGrant{CoreUUID: "core"}},
		arenaRollout: arenaRollout{negotiating: true, publishing: true},
	}
	go func() { done <- s.serveGame(t.Context(), ln, "") }()
	connect := func(previous string) (*tls.Conn, map[string]any) {
		t.Helper()
		c := tls.Client(arenaProbeDial(t, ln), clientTLS)
		t.Cleanup(func() { c.Close() })
		hello := map[string]any{"v": 1, "type": "hello", "lobby_id": "avalon", "host": clientTLS.ServerName, "port": port}
		if previous != "" {
			hello["previous_attempt_id"] = previous
		}
		if err := writeArenaControlMessage(c, hello); err != nil {
			t.Fatal(err)
		}
		var reply map[string]any
		if err := readArenaTestFrame(c, &reply); err != nil {
			t.Fatal(err)
		}
		return c, reply
	}
	assertReady := func(c *tls.Conn, challenge map[string]any) string {
		t.Helper()
		attempt, _ := challenge["attempt_id"].(string)
		if challenge["type"] != "challenge" || !validArenaOpaque(attempt) {
			t.Fatalf("unexpected challenge: %v", challenge)
		}
		var ready struct {
			Type string `json:"type"`
			ID   string `json:"attempt_id"`
		}
		if err := readArenaTestFrame(c, &ready); err != nil || ready.Type != "ready" || ready.ID != attempt {
			t.Fatalf("unexpected ready: %+v (%v)", ready, err)
		}
		return attempt
	}
	first, challenge := connect("")
	attempt := assertReady(first, challenge)
	s.WithdrawArenaLobby()
	if stopped, active := s.StopArenaNegotiation(); stopped || active != 1 {
		t.Fatalf("disabled with live session: stopped=%t active=%d", stopped, active)
	}
	refused, reply := connect("")
	if reply["type"] != "error" || reply["code"] != "rw_selection_invalid" {
		payload, _ := json.Marshal(reply)
		t.Fatalf("initial admission was not refused: %s", payload)
	}
	refused.Close()
	transfer, challenge := connect(attempt)
	assertReady(transfer, challenge)
	first.Close()
	transfer.Close()
	waitUntil(t, time.Second, func() bool {
		stopped, _ := s.StopArenaNegotiation()
		return stopped
	})
	if ports, enhanced, published := s.ArenaLobbyRoutes(); len(ports) != 0 || enhanced || published {
		t.Fatalf("negotiation still advertised: %v, %t, %t", ports, enhanced, published)
	}
	closedTLS := tls.Client(arenaProbeDial(t, ln), clientTLS)
	defer closedTLS.Close()
	if err := closedTLS.Handshake(); err == nil {
		t.Fatal("TLS handshake succeeded after negotiation stopped")
	}
}
