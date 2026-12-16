package proxy

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"slices"
	"testing"
	"time"

	"cascade/internal/auth"
	"cascade/internal/config"
	"cascade/internal/database"
)

type arenaRouteTestStore struct{ database.Store }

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
		GameListenAddr: main.Addr().String(),
		Backends:       []config.BackendConfig{{ID: "backend-a", JumpPort: jumpPort}},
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
			RWArena: config.RWArenaConfig{Lobby: "avalon"},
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
