package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"cascade/internal/auth"
	"cascade/internal/backend"
	"cascade/internal/config"
	"cascade/internal/protocol"
)

func TestHostedHandoffRequiresOneTimeTicketAndCreatorAdmission(t *testing.T) {
	t.Run("native", func(t *testing.T) { exerciseHostedHandoff(t, nil) })
	t.Run("gyllir", func(t *testing.T) { exerciseHostedHandoff(t, new(fixtureInvitations)) })
}

type fixtureInvitations struct {
	mu    sync.Mutex
	state auth.RWInvitation
}

func (i *fixtureInvitations) Write(_ context.Context, destination string, revision int64, state string) (auth.RWInvitation, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if revision <= i.state.Revision || i.state.State == "closed" || (i.state.Destination != "" && destination != i.state.Destination) {
		return auth.RWInvitation{}, errors.New("stale fixture invitation")
	}
	code := "Q1234"
	if state == "closed" {
		code = ""
	}
	i.state = auth.RWInvitation{Destination: destination, Revision: revision, State: state, Code: code, Expires: time.Now().Add(time.Minute)}
	return i.state, nil
}

func (i *fixtureInvitations) Resolve(_ context.Context, code string) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.state.State == "closed" || i.state.Code == "" || !strings.EqualFold(i.state.Code, code) {
		return "", errors.New("fixture code unavailable")
	}
	return i.state.Destination, nil
}

func exerciseHostedHandoff(t *testing.T, invitations *fixtureInvitations) {
	created := time.Now().UTC()
	child := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/health" {
			_ = json.NewEncoder(w).Encode(backend.Health{BackendID: "generation", Status: "ready", AdmissionStatus: "v1", ForwardedSession: "v1"})
			return
		}
		_ = json.NewEncoder(w).Encode(backend.Snapshot{BackendID: "generation", GeneratedAt: created, ExactRoomInstanceBinding: true, Rooms: []backend.Room{{Code: "generation", Title: "Room", MaxPlayers: 10, Players: 1, CreatedAt: created}}})
	}))
	defer child.Close()
	var managerMu sync.Mutex
	state, listed := "ready", false
	var reserveRequestID string
	reserveCalls := 0
	managerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		managerMu.Lock()
		defer managerMu.Unlock()
		switch {
		case r.Method == http.MethodPost:
			var request struct {
				RequestID string `json:"requestId"`
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil || request.RequestID == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			reserveCalls++
			if reserveCalls == 1 {
				// The manager committed the reservation but the reply never reached Cascade.
				reserveRequestID = request.RequestID
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_ = conn.Close()
				return
			}
			if reserveRequestID != request.RequestID {
				w.WriteHeader(http.StatusConflict)
				return
			}
		case r.Method == http.MethodDelete:
			state = "closed"
			w.WriteHeader(http.StatusNoContent)
			return
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/admission"):
			state = "active"
			w.WriteHeader(http.StatusNoContent)
			return
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/visibility"):
			var update struct {
				CreatorID string    `json:"creatorId"`
				Created   time.Time `json:"roomCreatedAt"`
				Listed    bool      `json:"listed"`
			}
			if json.NewDecoder(r.Body).Decode(&update) != nil || update.CreatorID != "creator" || !update.Created.Equal(created) || state != "active" {
				w.WriteHeader(http.StatusConflict)
				return
			}
			listed = update.Listed
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_ = json.NewEncoder(w).Encode(backend.HostedReservation{ID: "generation", State: state, Listed: &listed, Room: &backend.HostedRoom{
			BackendID: "generation", RoomCode: "generation", CreatedAt: created, GameAddress: "127.0.0.1:1234", ControlURL: child.URL,
		}})
	}))
	defer managerServer.Close()
	manager, err := backend.NewClient(config.BackendConfig{ID: "lobby", ControlURL: managerServer.URL, GameAddress: "127.0.0.1:1234", TrustMode: "ip"}, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	hosted, err := newHostedLobby(config.Config{GameListenAddr: ":5123", PublicGameHost: "cascade.example", RequireChatSignIn: true, LobbyRoomChooser: true})
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{hosted: hosted, rdb: &fakeAuthCache{uuid: "account", ok: true}}
	if invitations != nil {
		server.invitations = invitations
	}
	ctx := context.Background()
	creator := &session{server: server, playerID: "creator", haUserUUID: "account", lobbyRoomChooser: true, writeMu: new(sync.Mutex), locale: "en"}
	room, err := creator.reserveHostedRoom(ctx, manager)
	if err != nil {
		t.Fatal(err)
	}
	managerMu.Lock()
	attempts := reserveCalls
	managerMu.Unlock()
	if attempts != 2 {
		t.Fatalf("lost reservation reply produced %d create attempts", attempts)
	}
	if invitations != nil && room.code != "" {
		t.Fatal("room acquired its Gyllir invitation before creator admission")
	}
	if invitations == nil && !regexp.MustCompile(`^[A-Z][0-9]{4}$`).MatchString(room.code) {
		t.Fatalf("invalid hosted room code %q", room.code)
	}
	if len(hosted.publicListingsFiltered(ctx, func(*hostedRoom) bool { return true })) != 0 {
		t.Fatal("a newly reserved room appeared in public listings")
	}
	guest := &session{server: server, playerID: "guest", haUserUUID: "guest-account", lobbyRoomChooser: true, writeMu: new(sync.Mutex), locale: "en"}
	if guest.joinHostedRoom(ctx, room.code) {
		t.Fatal("guest joined before creator admission")
	}
	peer, conn := net.Pipe()
	t.Cleanup(func() { _ = peer.Close(); _ = conn.Close() })
	_ = peer.SetDeadline(time.Now().Add(3 * time.Second))
	creator.client = conn
	redirected := make(chan bool, 1)
	go func() { redirected <- creator.redirectToHosted(room, true) }()
	jump, err := protocol.ReadPacket(peer)
	if err != nil || jump.Type != protocol.TypeReconnectTo || !<-redirected {
		t.Fatalf("creator did not receive hosted reconnect: %v", err)
	}
	var key string
	hosted.mu.Lock()
	for key = range hosted.tickets {
		break
	}
	hosted.mu.Unlock()
	if want := protocol.EncodeReconnect(hosted.lobbyAddress + "/" + hostedSelectorPrefix + key); string(jump.Body) != string(want.Body) {
		t.Fatal("hosted reconnect did not use an opaque selector")
	}
	creator.hostedEntry = hosted.useTicket(key)
	if creator.hostedEntry == nil || creator.hostedEntry.playerID != "creator" || hosted.useTicket(key) != nil {
		t.Fatal("creator ticket was missing, misbound or reusable")
	}
	for step, action := range []func(){func() { creator.confirmHostedAdmission(ctx, "en") }, func() { creator.publishHostedRoom(ctx, "") }} {
		done := make(chan struct{})
		go func() { action(); close(done) }()
		if message, err := protocol.ReadPacket(peer); err != nil || !strings.Contains(string(message.Body), room.code) {
			t.Fatalf("missing room code in hosted room response: %v", err)
		}
		<-done
		if step == 0 && len(hosted.publicListingsFiltered(ctx, func(*hostedRoom) bool { return true })) != 0 {
			t.Fatal("a private room appeared in public listings after creator admission")
		}
	}
	if invitations != nil && room.code != "Q1234" {
		t.Fatalf("hosted room did not retain the Gyllir assignment: %q", room.code)
	}
	if listings := hosted.publicListingsFiltered(ctx, func(*hostedRoom) bool { return true }); len(listings) != 1 || listings[0].Code != room.code {
		t.Fatalf("published room missing from directory: %v", listings)
	}
	guestPeer, guestConn := net.Pipe()
	t.Cleanup(func() { _ = guestPeer.Close(); _ = guestConn.Close() })
	_ = guestPeer.SetDeadline(time.Now().Add(3 * time.Second))
	guest.client = guestConn
	for _, code := range []string{room.code, strings.ToLower(room.code)} {
		go func() { redirected <- guest.joinHostedRoom(ctx, code) }()
		jump, err := protocol.ReadPacket(guestPeer)
		joined := <-redirected
		if err != nil || jump.Type != protocol.TypeReconnectTo || !joined {
			t.Fatalf("guest could not join with room code %q: %v", code, err)
		}
		guest.entryCommitted.Store(false)
	}
	managerMu.Lock()
	listed = false
	managerMu.Unlock()
	if listings := hosted.publicListingsFiltered(ctx, func(*hostedRoom) bool { return true }); len(listings) != 0 {
		t.Fatalf("Cascade retained a listing withdrawn by the manager: %v", listings)
	}
	hosted.closeRoom(room)
	if invitations != nil {
		if _, err := invitations.Resolve(ctx, room.code); err == nil {
			t.Fatal("Cascade closed the room without retiring its Gyllir code")
		}
	}
	if listings := hosted.publicListingsFiltered(ctx, func(*hostedRoom) bool { return true }); len(listings) != 0 || !room.closed() || guest.joinHostedRoom(ctx, room.code) {
		t.Fatal("closed hosted room is still available")
	}
}

func TestDirectHostedSelectionTracksRoomWithoutTransferTicket(t *testing.T) {
	room := &hostedRoom{done: make(chan struct{})}
	session := &session{hostedTarget: room}
	session.bound.Store(true)
	if session.activeHostedRoom() != room {
		t.Fatal("direct hosted selection lost its active room")
	}
	if !session.shouldReturnFromHostedRoom(true, true) {
		t.Fatal("direct hosted selection did not qualify for return to lobby")
	}
}

func TestHostedManagerSelectionSkipsFullDefault(t *testing.T) {
	manager := func(id string, capacity int) config.BackendConfig {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/health":
				_ = json.NewEncoder(w).Encode(backend.Health{BackendID: id, Status: "ready"})
			case "/v1/hosted-rooms":
				_ = json.NewEncoder(w).Encode(map[string]int{"available": capacity})
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)
		return config.BackendConfig{ID: id, ControlURL: server.URL, GameAddress: "127.0.0.1:1234", TrustMode: "ip"}
	}
	dir, err := backend.NewDirectory(config.Config{
		DefaultBackendID: "lobby", HealthIntervalSec: 1,
		Backends: []config.BackendConfig{manager("lobby", 0), manager("second", 2)},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	dir.Start(ctx)
	waitUntil(t, 4*time.Second, func() bool {
		return dir.BackendHealthy("lobby") && dir.BackendHealthy("second")
	})
	selected, supported := (&Server{directory: dir}).selectHostedManager(ctx, false)
	if !supported || selected == nil || selected.ID != "second" {
		t.Fatalf("expected the second manager with free capacity, got %v (supported=%t)", selected, supported)
	}
}

func TestHostedNativeDisconnectEndsSessionWithClientSocketOpen(t *testing.T) {
	client, ingress := net.Pipe()
	egress, avalon := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = ingress.Close()
		_ = egress.Close()
		_ = avalon.Close()
	})
	_ = client.SetWriteDeadline(time.Now().Add(time.Second))
	_ = avalon.SetReadDeadline(time.Now().Add(time.Second))
	s := &session{server: &Server{}, client: ingress, backend: egress, hostedEntry: &hostedTicket{creator: true}}
	s.bound.Store(true)
	done := make(chan error, 1)
	go func() { done <- s.clientToBackend(t.Context()) }()
	packet := protocol.NewWriter()
	_ = packet.String("leaving")
	if err := protocol.WritePacket(client, packet.Packet(protocol.TypeDisconnect)); err != nil {
		t.Fatal(err)
	}
	if got, err := protocol.ReadPacket(avalon); err != nil || got.Type != protocol.TypeDisconnect {
		t.Fatalf("Avalon did not receive the native disconnect: packet %d, error %v", got.Type, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("hosted session waited for TCP EOF after receiving a native disconnect")
	}
}
