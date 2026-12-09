package proxy

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cascade/internal/backend"
	"cascade/internal/config"
	"cascade/internal/protocol"
)

func TestPublicationRoutesExactRoomAndWithdrawsStaleEntries(t *testing.T) {
	testPublication(t, false)
}

func TestPublicationKeepsDirectJoinWhenLobbyListenerCannotStart(t *testing.T) {
	testPublication(t, true)
}

func testPublication(t *testing.T, occupyLobbyPort bool) {
	t.Helper()
	const room = "ARENA"
	gameListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer gameListener.Close()
	forwarded := make(chan protocol.PreregisterInfo, 4)
	go func() {
		for {
			conn, err := gameListener.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(time.Second))
				if _, err := backend.ReadPreamble(conn); err != nil {
					return
				}
				packet, err := protocol.ReadPacket(conn)
				if err != nil {
					return
				}
				info, err := protocol.DecodePreregister(packet.Body)
				if err == nil {
					forwarded <- info
				}
			}()
		}
	}()

	var current atomic.Pointer[backend.Room]
	current.Store(&backend.Room{
		Code: room, Title: "Arena", MaxPlayers: 8, Players: 2,
		ExternalRoomAccess: "code-only", DirectJoinCode: "UNTRUSTED", CreatedAt: time.Now(),
	})
	backendControl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(backend.Health{BackendID: "target", Status: "ready"})
		case "/v1/rooms":
			_ = json.NewEncoder(w).Encode(backend.Snapshot{
				BackendID: "target", GeneratedAt: time.Now(), ExactRoomBinding: true, ExactRoomInstanceBinding: true, RoomSelection: "preregister-query",
				Rooms: []backend.Room{*current.Load(), {Code: "OTHER", Title: "Other room"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer backendControl.Close()

	var requestsMu sync.Mutex
	var request publicationRequest
	var updates int
	var withdrawn int
	var registeredInstance time.Time
	var adapterReady atomic.Bool
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-publication-token" ||
			!strings.HasPrefix(r.URL.Path, "/v1/rooms/") {
			t.Errorf("invalid publication request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		requestsMu.Lock()
		defer requestsMu.Unlock()
		switch r.Method {
		case http.MethodDelete:
			withdrawn++
			if !adapterReady.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case http.MethodPut:
			updates++
			request = publicationRequest{}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if !adapterReady.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if !registeredInstance.IsZero() && !request.RoomCreatedAt.Equal(registeredInstance) {
				w.WriteHeader(http.StatusConflict)
				return
			}
			registeredInstance = request.RoomCreatedAt
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": publicationLease{
					DirectJoinCode: "RWCSDE", Listed: request.LobbyTarget != "" && request.Joinable,
					ExpiresAt: time.Now().Add(25 * time.Second), RoomCreatedAt: request.RoomCreatedAt,
				},
			})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer adapter.Close()

	codeSocket, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	lobbySocket, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = codeSocket.Close()
		t.Fatal(err)
	}
	codePort := codeSocket.Addr().(*net.TCPAddr).Port
	lobbyPort := lobbySocket.Addr().(*net.TCPAddr).Port
	_ = codeSocket.Close()
	if occupyLobbyPort {
		defer lobbySocket.Close()
	} else {
		_ = lobbySocket.Close()
	}

	cfg := config.Config{
		PublicGameHost: "cascade.example", DefaultBackendID: "target",
		HealthIntervalSec: 1, RoomSnapshotIntervalSec: 1,
		Backends: []config.BackendConfig{{ID: "target", TrustMode: "open", ControlURL: backendControl.URL, GameAddress: gameListener.Addr().String()}},
		Publication: config.PublicationConfig{
			BaseURL: adapter.URL, Token: "test-publication-token",
			Rooms: []config.PublicationRoom{{BackendID: "target", Code: room, CodePort: codePort, LobbyPort: lobbyPort}},
		},
	}
	directory, err := backend.NewDirectory(cfg)
	if err != nil {
		t.Fatal(err)
	}
	logSink := log.New(io.Discard, "", 0)
	publisher, err := newPublication(cfg, directory, logSink)
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{cfg: cfg, directory: directory, publication: publisher, logger: logSink}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	directory.Start(ctx)
	entry := publisher.rooms[room]
	srv.listenForPublications(ctx)
	waitUntil(t, 4*time.Second, func() bool { return directory.Ready() })

	getListing := func() backend.Room {
		t.Helper()
		for _, listed := range srv.Rooms() {
			if listed.Code == room {
				return listed
			}
		}
		t.Fatal("managed room missing from proxy directory")
		return backend.Room{}
	}
	publisher.reconcile(ctx, entry)
	if got := getListing(); got.DirectJoinCode != "" || got.MultiplayerListed != nil {
		t.Fatalf("unregistered code escaped to players: %+v", got)
	}
	adapterReady.Store(true)
	publisher.reconcile(ctx, entry)
	if got := getListing(); got.DirectJoinCode != "RWCSDE" || got.MultiplayerListed == nil || *got.MultiplayerListed {
		t.Fatalf("code-only publication is incorrect: %+v", got)
	}

	setRoom := func(access string, players int) {
		t.Helper()
		next := *current.Load()
		next.ExternalRoomAccess, next.Players = access, players
		current.Store(&next)
		waitUntil(t, 3*time.Second, func() bool {
			got := getListing()
			return got.ExternalRoomAccess == access && got.Players == players
		})
	}
	setRoom("code-and-lobby", 2)
	publisher.reconcile(ctx, entry)
	if got := getListing(); got.DirectJoinCode != "RWCSDE" || got.MultiplayerListed == nil || *got.MultiplayerListed == occupyLobbyPort {
		t.Fatalf("incorrect active publication: %+v", got)
	}
	requestsMu.Lock()
	lastRequest := request
	requestsMu.Unlock()
	lobbyTarget := net.JoinHostPort("cascade.example", strconv.Itoa(lobbyPort))
	if occupyLobbyPort {
		lobbyTarget = ""
	}
	if lastRequest.CodeTarget != net.JoinHostPort("cascade.example", strconv.Itoa(codePort)) || lastRequest.LobbyTarget != lobbyTarget || lastRequest.RoomCode != room {
		t.Fatalf("incorrect publication targets: %+v", lastRequest)
	}

	preregister := protocol.NewWriter()
	_ = preregister.String("com.corrodinggames.rts")
	preregister.Int32(3)
	preregister.Int32(176)
	preregister.Int32(0)
	_ = preregister.MaybeString("OTHER")
	_ = preregister.String("Player")
	join := func(lobby bool, allow bool) {
		t.Helper()
		port := codePort
		if lobby {
			port = lobbyPort
		}
		player, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer player.Close()
		_ = player.SetDeadline(time.Now().Add(time.Second))
		if err := protocol.WritePacket(player, preregister.Packet(protocol.TypePreregisterReceive)); err != nil {
			t.Fatal(err)
		}
		if !allow {
			reply, err := protocol.ReadPacket(player)
			if err != nil || reply.Type != protocol.TypeKick {
				t.Fatalf("stale entry did not refuse gracefully: %v, %v", reply, err)
			}
			return
		}
		select {
		case got := <-forwarded:
			if got.Query != room || got.PlayerName != "Player" {
				t.Fatalf("public entry forwarded to the wrong room: %+v", got)
			}
		case <-time.After(time.Second):
			t.Fatal("published entry never reached the backend")
		}
	}
	join(false, true)
	if occupyLobbyPort {
		return
	}
	join(true, true)

	adapterReady.Store(false)
	publisher.reconcile(ctx, entry)
	join(false, true)
	publisher.mu.Lock()
	expired := publisher.leases[entry.id]
	expired.ExpiresAt = time.Now().Add(-time.Second)
	publisher.leases[entry.id] = expired
	publisher.mu.Unlock()
	if got := getListing(); got.DirectJoinCode != "" || got.MultiplayerListed != nil || got.ExternalRoomAccess != "code-and-lobby" {
		t.Fatalf("expired lease was exposed or removed the room from the directory: %+v", got)
	}
	join(false, false)
	join(true, false)
	adapterReady.Store(true)
	publisher.reconcile(ctx, entry)
	join(false, true)
	join(true, true)

	setRoom("code-and-lobby", 8)
	publisher.reconcile(ctx, entry)
	if got := getListing(); got.DirectJoinCode != "RWCSDE" || got.MultiplayerListed == nil || *got.MultiplayerListed {
		t.Fatalf("a nonjoinable lobby entry should have been withdrawn by the adapter: %+v", got)
	}

	setRoom("code-only", 2)
	join(true, false)
	publisher.reconcile(ctx, entry)
	join(false, true)
	prior := *current.Load()
	recreated := prior
	recreated.CreatedAt = time.Now()
	current.Store(&recreated)
	waitUntil(t, 3*time.Second, func() bool { return getListing().CreatedAt.Equal(recreated.CreatedAt) })
	join(false, false)
	requestsMu.Lock()
	updatesBeforeReplacement, withdrawalsBeforeReplacement := updates, withdrawn
	requestsMu.Unlock()
	adapterReady.Store(false)
	publisher.reconcile(ctx, entry)
	join(false, false)
	adapterReady.Store(true)
	publisher.reconcile(ctx, entry)
	requestsMu.Lock()
	retriedWithdrawalBeforeRegistration := withdrawn == withdrawalsBeforeReplacement+2 && updates == updatesBeforeReplacement
	requestsMu.Unlock()
	if !retriedWithdrawalBeforeRegistration {
		t.Fatal("publication must retry revocation before trying to register a replacement")
	}
	publisher.reconcile(ctx, entry)
	if got := getListing(); got.DirectJoinCode != "" {
		t.Fatalf("replacement room inherited the old code: %+v", got)
	}

	setRoom("disabled", 2)
	join(false, false)
	publisher.reconcile(ctx, entry)
	requestsMu.Lock()
	wasWithdrawn := withdrawn > 0
	requestsMu.Unlock()
	if got := getListing(); !wasWithdrawn || got.DirectJoinCode != "" {
		t.Fatalf("disabled room retained its publication: %+v", got)
	}
}
