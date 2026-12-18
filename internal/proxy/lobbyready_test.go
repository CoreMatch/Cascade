package proxy

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"cascade/internal/backend"
	"cascade/internal/config"
	"cascade/internal/plugin"
	"cascade/internal/transfer"
)

func TestLobbyReadyRequiresAuthenticatedAdmissionAndPinsIdentity(t *testing.T) {
	signer := newVetoFakePlugin("")
	events := make(chan plugin.LobbyReady, 2)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/manifest":
			signer.signWrite(w, 200, []byte(`{"schema":"cascade-plugin/manifest","protocol":"cascade-plugin/v1","id":"router","version":"1","events":{"player.lobby_ready":{"versions":[1]}}}`))
		case "/v1/events/player.lobby_ready":
			var body struct{ Arrival plugin.LobbyReady }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			events <- body.Arrival
			signer.signWrite(w, 200, []byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer receiver.Close()
	cfg := plugin.NewConfig()
	cfg.Entries = []plugin.Entry{{Name: "router", BaseURL: receiver.URL, Secrets: []string{vetoTestSecretHex}, TransferPrincipal: "router", LobbyReady: true}}
	hub, err := plugin.New(cfg, plugin.ProxyInfo{}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Close()
	waitUntil(t, 2*time.Second, func() bool { return hub.HasLobbyReadyRecipient("router") })

	for _, authFirst := range []bool{true, false} {
		server := &Server{cfg: config.Config{DefaultBackendID: "lobby"}, plugins: hub}
		s := &session{server: server, backendClient: &backend.Client{ID: "lobby"}, sessionID: "sid",
			initialLobby: true, readAdmission: true}
		s.arenaVerified.Store(true)
		auth := func() { s.authenticated, s.haUserUUID = true, "core-account"; s.updateGuidanceIdentity() }
		room := "room"
		admit := func() { s.admittedRoom.Store(&room) }
		if authFirst {
			auth()
		} else {
			admit()
		}
		s.maybeEmitLobbyReady()
		if s.lobbyReady.Load() != nil {
			t.Fatal("published before both preconditions held")
		}
		if authFirst {
			admit()
		} else {
			auth()
		}
		s.movement = &transferRecord{returnToLobby: true}
		s.maybeEmitLobbyReady()
		if s.lobbyReady.Load() != nil {
			t.Fatal("published a transfer arrival")
		}
		s.movement = nil
		s.maybeEmitLobbyReady()
		original := s.lobbyReady.Load()
		s.maybeEmitLobbyReady()
		if original == nil || original != s.lobbyReady.Load() {
			t.Fatal("arrival was not recorded exactly once")
		}
		select {
		case event := <-events:
			if event.SessionID != "sid" || event.AccountID != "core-account" ||
				event.RoomCode != room || !s.validLobbyArrival(event.ArrivalRef, s.currentTransferIdentity()) {
				t.Fatalf("unexpected arrival %+v", event)
			}
		case <-time.After(time.Second):
			t.Fatal("arrival was not delivered")
		}
		s.locale = "zh"
		s.updateGuidanceIdentity()
		if !s.validLobbyArrival(original.ref, s.currentTransferIdentity()) {
			t.Fatal("changing locale invalidated the reference")
		}
		s.authenticated = false
		s.updateGuidanceIdentity()
		auth()
		if s.validLobbyArrival(original.ref, s.currentTransferIdentity()) {
			t.Fatal("the reference followed a replacement login")
		}
		server.transfers.track(s)
		grant := transfer.Grant{Principal: "router", Sources: []string{"lobby"}, Targets: []string{"target"}, LobbyArrivals: true}
		req := transfer.Request{RequestID: "move", SourceSessionID: "sid", TargetBackendID: "target", LobbyArrivalRef: original.ref}
		if _, err := server.RequestTransfer(context.Background(), grant, req); err != transfer.ErrDenied {
			t.Fatalf("stale reference dispatch returned %v", err)
		}
	}
}
