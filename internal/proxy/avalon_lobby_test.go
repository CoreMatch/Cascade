package proxy

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"cascade/internal/backend"
	"cascade/internal/config"
	"cascade/internal/protocol"
)

func TestAvalonOwnsNegotiatedLobbyPrompt(t *testing.T) {
	steps := make(chan backend.LobbyStep, 2)
	avalon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(backend.Health{BackendID: "lobby", Status: "ready", ForwardedSession: "v1", LobbyWorkflow: "v1"})
		case "/v1/sessions/sid/forwarded-state":
			w.WriteHeader(http.StatusNoContent)
		case "/v1/sessions/sid/lobby-step":
			var req backend.LobbyStep
			if json.NewDecoder(r.Body).Decode(&req) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			steps <- req
			action := backend.LobbyAction{Action: "stay"}
			if req.Event == "open" {
				action = backend.LobbyAction{Action: "prompt", Prompt: 42, Text: "Avalon chooser"}
			}
			_ = json.NewEncoder(w).Encode(action)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(avalon.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := backend.NewClient(config.BackendConfig{
		ID: "lobby", ControlURL: avalon.URL, GameAddress: "127.0.0.1:5124", TrustMode: "ip",
	}, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Health(ctx); err != nil || !client.SupportsLobbyWorkflow() {
		t.Fatalf("lobby capability missing: %v", err)
	}
	peer, conn := net.Pipe()
	defer peer.Close()
	defer conn.Close()
	_ = peer.SetDeadline(time.Now().Add(4 * time.Second))
	s := &session{
		server: &Server{rdb: &fakeAuthCache{uuid: "account", ok: true}},
		client: conn, backendClient: client, writeMu: new(sync.Mutex),
		sessionID: "sid", playerID: "player", haUserUUID: "account", authenticated: true,
		lobbyRoomChooser: true, avalonLobby: true, forwarded: &forwardedConnection{locale: "en"},
	}
	s.updateGuidanceIdentity()
	opened := make(chan struct{})
	go func() {
		s.beginLobbySelection(ctx)
		close(opened)
	}()
	prompt, err := protocol.ReadPacket(peer)
	if err != nil || prompt.Type != protocol.TypeRelayServerType {
		t.Fatalf("missing native prompt: %v", err)
	}
	<-opened
	id, err := protocol.InputPromptReplyID(prompt.Body)
	text, decodeErr := protocol.DecodeInputPromptReply(prompt.Body)
	if err != nil || decodeErr != nil || id == 42 || text != "Avalon chooser" {
		t.Fatalf("unexpected client prompt id=%d text=%q", id, text)
	}
	reply, err := protocol.EncodeInputPromptWithID(id, "new")
	if err != nil {
		t.Fatal(err)
	}
	reply.Type = protocol.TypeRelayServerTypeReply
	s.routeDialogReply(ctx, reply)
	s.routeDialogReply(ctx, reply)
	if len(steps) != 2 {
		t.Fatalf("expected one open and one reply, got %d operations", len(steps))
	}
	<-steps
	if step := <-steps; step.Prompt != 42 || step.Input != "new" {
		t.Fatalf("wrong owner input %+v", step)
	}
}
