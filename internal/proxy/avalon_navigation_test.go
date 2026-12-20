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

func TestAdmittedAvalonOwnsNavigationCommands(t *testing.T) {
	steps := make(chan backend.LobbyStep, 4)
	avalon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(backend.Health{
				BackendID: "room", Status: "ready", ForwardedSession: "v1", PlayerNavigation: "v1",
			})
		case "/v1/sessions/sid/forwarded-state":
			w.WriteHeader(http.StatusNoContent)
		case "/v1/sessions/sid/lobby-step":
			var step backend.LobbyStep
			if json.NewDecoder(r.Body).Decode(&step) != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			steps <- step
			action := backend.LobbyAction{Action: "stay", Text: "Avalon navigation result"}
			switch {
			case step.Event == "goto":
				action = backend.LobbyAction{Action: "stay", Text: "Avalon refused destination"}
			case step.Event == "open":
				action = backend.LobbyAction{Action: "prompt", Prompt: 9, Text: "Avalon room chooser"}
			case step.Event == "input":
				action = backend.LobbyAction{Action: "stay", Text: "Avalon received " + step.Input}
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
		ID: "room", ControlURL: avalon.URL, GameAddress: "127.0.0.1:5125", TrustMode: "ip",
	}, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Health(ctx); err != nil || !client.SupportsPlayerNavigation() {
		t.Fatalf("navigation capability missing: %v", err)
	}
	peer, conn := net.Pipe()
	defer peer.Close()
	defer conn.Close()
	_ = peer.SetDeadline(time.Now().Add(3 * time.Second))
	directory, err := backend.NewDirectory(config.Config{
		DefaultBackendID: "unused",
		Backends:         []config.BackendConfig{{ID: "unused", ControlURL: "http://127.0.0.1:1", GameAddress: "127.0.0.1:1", TrustMode: "ip"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := &session{
		server: &Server{rdb: &fakeAuthCache{uuid: "account", ok: true}, cfg: config.Config{PublicGameHost: "cascade.example"}, directory: directory},
		client: conn, backendClient: client, writeMu: new(sync.Mutex), sessionID: "sid",
		playerID: "player", haUserUUID: "account", authenticated: true,
		forwarded: &forwardedConnection{locale: "en"},
	}
	s.expectedRoom = "CURRENT"
	s.updateGuidanceIdentity()

	writer := protocol.NewWriter()
	if err := writer.String("/goto OLD"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		if !s.handleAuthChat(ctx, writer.Bytes()) {
			t.Error("navigation command fell through to the backend packet loop")
		}
		close(done)
	}()
	reply, err := protocol.ReadPacket(peer)
	text, decodeErr := protocol.DecodeChatReceive(reply.Body)
	if err != nil || decodeErr != nil || text != "Avalon refused destination" {
		t.Fatalf("navigation reply = %v, %v", reply, err)
	}
	<-done
	step := <-steps
	if step.Event != "goto" || step.Input != "OLD" || step.Capacity != "unsupported" {
		t.Fatalf("Avalon did not receive the command: %+v", step)
	}

	writer = protocol.NewWriter()
	if err := writer.String("/rooms"); err != nil {
		t.Fatal(err)
	}
	go func() {
		if !s.handleAuthChat(ctx, writer.Bytes()) {
			t.Error("navigation command fell through to the backend packet loop")
		}
	}()
	prompt, err := protocol.ReadPacket(peer)
	id, promptErr := protocol.InputPromptReplyID(prompt.Body)
	text, textErr := protocol.DecodeInputPromptReply(prompt.Body)
	if err != nil || promptErr != nil || textErr != nil || id == 0 || id == 9 || text != "Avalon room chooser" {
		t.Fatalf("navigation prompt = %v, id=%d text=%q err=%v/%v/%v", prompt, id, text, err, promptErr, textErr)
	}
	if step := <-steps; step.Event != "open" || step.Capacity != "unsupported" {
		t.Fatalf("Avalon did not receive /rooms: %+v", step)
	}
	input, err := protocol.EncodeInputPromptWithID(id, "A0412")
	if err != nil {
		t.Fatal(err)
	}
	input.Type = protocol.TypeRelayServerTypeReply
	go func() { _, _ = s.routeDialogReply(ctx, input) }()
	current, err := protocol.ReadPacket(peer)
	currentText, decodeErr := protocol.DecodeChatReceive(current.Body)
	if err != nil || decodeErr != nil || currentText != "Avalon received A0412" {
		t.Fatalf("navigation input reply = %v, text=%q, %v/%v", current, currentText, err, decodeErr)
	}
	if step := <-steps; step.Event != "input" || step.Prompt != 9 || step.Input != "A0412" {
		t.Fatalf("Avalon did not receive the prompt reply: %+v", step)
	}
}

func TestNavigationReturnsToDesignatedLobbyWithoutJumpPort(t *testing.T) {
	created := time.Now().UTC().Truncate(time.Second)
	lobbyRooms := `[{"code":"GW01","title":"Lobby","players":1,"maxPlayers":8,"createdAt":"` + created.Format(time.RFC3339Nano) + `"}]`
	control, game, _ := startJumpBackendWithBinding(t, "default", lobbyRooms, true)
	targetControl, targetGame, _ := startJumpBackendWithBinding(t, "target", `[{"code":"GD02","title":"Room","maxPlayers":8}]`, true)
	cfg := config.Config{
		GameListenAddr: "127.0.0.1:5123", PublicGameHost: "cascade.example",
		DefaultBackendID: "default", HealthIntervalSec: 1, RoomSnapshotIntervalSec: 1,
		Backends: []config.BackendConfig{
			{ID: "default", ControlURL: control, GameAddress: game, TrustMode: "open"},
			{ID: "target", ControlURL: targetControl, GameAddress: targetGame, TrustMode: "open", JumpPort: 5124},
		},
	}
	directory, err := backend.NewDirectory(cfg)
	if err != nil {
		t.Fatal(err)
	}
	directory.Start(t.Context())
	server := &Server{cfg: cfg, directory: directory}
	until := time.Now().Add(3 * time.Second)
	for {
		if _, ok := server.normalLobbyReturn(); ok {
			break
		}
		if time.Now().After(until) {
			t.Fatal("default lobby did not appear in the directory")
		}
		time.Sleep(20 * time.Millisecond)
	}
	target, ok := directory.Client("target")
	if !ok {
		t.Fatal("target backend missing")
	}
	source := &session{server: server, backendClient: target}
	routes := source.navigationRoutes()
	if len(routes) != 1 || routes[0].Code != "GW01" || routes[0].Port != 5123 || routes[0].Backend.ID != "default" {
		t.Fatalf("navigation routes = %+v, want the designated lobby on Cascade ingress", routes)
	}
}

func TestRoomTransferDoesNotBecomeDesignatedLobbyWorkflow(t *testing.T) {
	initial := &session{avalonLobby: true, expectedRoom: "GW01", initialLobby: true}
	if !initial.inDesignatedLobbyWorkflow() {
		t.Fatal("an initial designated-lobby entry lost the hosted chooser workflow")
	}
	session := &session{
		avalonLobby: true, expectedRoom: "HOSTED",
		movement: &transferRecord{returnToLobby: false},
	}
	if session.inDesignatedLobbyWorkflow() {
		t.Fatal("a transfer into a room took over lobby creation workflow")
	}
	session.movement.returnToLobby = true
	if !session.inDesignatedLobbyWorkflow() {
		t.Fatal("an arrival returned to the designated lobby lost its chooser workflow")
	}
}
