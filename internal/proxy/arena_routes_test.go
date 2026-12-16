package proxy

import (
	"context"
	"crypto/tls"
	"net"
	"slices"
	"testing"
	"time"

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
	ready.cfg.RWArena.PublishLobby = true
	if _, ok := ready.ArenaPublishedTransferPorts(); ok {
		t.Fatal("advertised ports before serving any listener")
	}
	mainDone := serve(main, "")
	if _, ok := ready.ArenaPublishedTransferPorts(); ok {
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
		if ports, ok := ready.ArenaPublishedTransferPorts(); ok {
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
	ready.cfg.RWArena.PublishLobby = false
	if _, ok := ready.ArenaPublishedTransferPorts(); ok {
		t.Fatal("publication did not require separate opt-in")
	}
	if _, ok := ready.liveArenaTransferPorts(); !ok {
		t.Fatal("publication gate disabled the underlying TLS routes")
	}
	ready.cfg.RWArena.PublishLobby = true
	jump.Close()
	wait(jumpDone)
	if _, ok := ready.ArenaPublishedTransferPorts(); ok {
		t.Fatal("routes stayed published after a listener stopped")
	}
	main.Close()
	wait(mainDone)
}
