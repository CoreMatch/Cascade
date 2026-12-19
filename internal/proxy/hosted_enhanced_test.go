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
	"cascade/internal/protocol"
	"cascade/internal/transfer"
)

type hostedProofService struct {
	profile auth.RWArmorialProfile
}

func (p hostedProofService) Register(context.Context, auth.RWArenaSelection, auth.RWArenaAttempt) (time.Time, error) {
	return time.Now().Add(20 * time.Second), nil
}

func (p hostedProofService) Consume(context.Context, auth.RWArenaAttempt) (*auth.RWArmorialProfile, bool, error) {
	profile := p.profile
	return &profile, false, nil
}

func TestEnhancedHostedEntryBindsPreviousProofAndRoomGeneration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	listen := func() net.Listener {
		t.Helper()
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		return listener
	}
	main, childGame := listen(), listen()
	port := main.Addr().(*net.TCPAddr).Port
	created := time.Now().UTC()
	var seated, activated atomic.Bool
	const childID = "hosted-1"
	const roomID = "exact-child"
	const uuid = "verified-server"
	childControl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/health":
			_ = json.NewEncoder(w).Encode(backend.Health{BackendID: childID, Status: "ready", ForwardedSession: "v1", AdmissionStatus: "v1"})
		case strings.HasSuffix(r.URL.Path, "/admission"):
			if !seated.Load() {
				w.WriteHeader(http.StatusAccepted)
			} else {
				_ = json.NewEncoder(w).Encode(backend.SessionAdmission{BackendID: childID, RoomCode: roomID, RoomCreatedAt: created})
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer childControl.Close()
	route := backend.HostedRoom{BackendID: childID, RoomCode: roomID, CreatedAt: created, ControlURL: childControl.URL, GameAddress: childGame.Addr().String()}
	managerControl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			if !seated.Load() {
				t.Error("activated the room before the creator was seated")
			}
			activated.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			_ = json.NewEncoder(w).Encode(backend.HostedReservation{ID: childID, State: "ready", Room: &route, Listed: new(bool), NativeServerUUID: uuid})
		}
	}))
	defer managerControl.Close()
	manager, err := backend.NewClient(config.BackendConfig{ID: "secondary-manager", ControlURL: managerControl.URL, GameAddress: childGame.Addr().String(), TrustMode: "ip"}, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	child, err := backend.NewHostedClient(route, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Health(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		GameListenAddr: main.Addr().String(), PublicGameHost: "lobby.example.invalid", DefaultBackendID: "lobby",
		LobbyRoomChooser: true, RequireChatSignIn: true, PendingSessionTimeoutSec: 3, RegisterTimeoutSec: 5,
		RWArena: config.RWArenaConfig{Lobby: "main", ArmorialIssuer: "fixture", Deployment: "deployment"},
		Backends: []config.BackendConfig{
			{ID: "lobby", RWArenaNativeServerUUID: uuid},
			{ID: manager.ID, RWArenaNativeServerUUID: "manager-server"},
		},
	}
	hosted, err := newHostedLobby(cfg)
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, clientTLS := arenaProbeTLS(t)
	proofs := hostedProofService{auth.RWArmorialProfile{ID: "231d9209459243f99a06f9d3e76e943a", Name: "Verified"}}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{cfg: cfg, hosted: hosted, arenaTLS: serverTLS, armorialAPI: proofs, armorialKey: make([]byte, 32),
		arenaRollout: arenaRollout{negotiating: true, publishing: true}, logger: log.New(io.Discard, "", 0),
		signer: &tokenSigner{issuer: "fixture", keyID: "key", key: key}}
	wait := make(chan error, 1)
	go func() { wait <- server.serveGame(ctx, main, "") }()
	defer func() { cancel(); _ = main.Close(); <-wait }()
	waitUntil(t, time.Second, func() bool { return server.enhancedHostedPort() == port })

	room := &hostedRoom{code: "A1000", id: childID, route: route, client: child, manager: manager, nativeServerUUID: uuid, managedVisibility: true, done: make(chan struct{})}
	hosted.rooms[room.code] = room
	const previous = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	playerID := armorialPlayerID(server.armorialKey, cfg.RWArena.ArmorialIssuer, cfg.RWArena.Deployment, proofs.profile.ID)
	sourcePeer, sourceGame := net.Pipe()
	defer sourcePeer.Close()
	defer sourceGame.Close()
	_ = sourcePeer.SetReadDeadline(time.Now().Add(3 * time.Second))
	lobbyCode := "L"
	source := &session{server: server, backendClient: manager, playerID: playerID, playerName: "Verified", authenticated: true,
		sessionID: "source", client: sourceGame, writeMu: new(sync.Mutex), locale: "en", readAdmission: true,
		arenaAdmission: &arenaAdmission{attempt: auth.RWArenaAttempt{ID: previous}, profile: &proofs.profile}}
	source.arenaVerified.Store(true)
	source.admittedRoom.Store(&lobbyCode)
	source.updateGuidanceIdentity()
	if !source.claimEntry() {
		t.Fatal("could not reserve the source transfer slot")
	}
	sent := make(chan bool, 1)
	go func() { sent <- source.dispatchHostedEntry(ctx, room, true) }()
	redirect, err := protocol.ReadPacket(sourcePeer)
	if err != nil || redirect.Type != protocol.TypeReconnectTo || !<-sent {
		t.Fatalf("redirect missing: %v", err)
	}
	selector := regexp.MustCompile(`~goto~_[A-Z2-7]{26}`).FindString(string(redirect.Body))
	if selector == "" || strings.Contains(string(redirect.Body), roomID) {
		t.Fatal("transfer did not use an opaque ticket")
	}

	dial := func(prior string) net.Conn {
		t.Helper()
		raw := arenaProbeDial(t, main)
		t.Cleanup(func() { _ = raw.Close() })
		_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
		if prior == "" {
			return raw
		}
		secure := tls.Client(raw, clientTLS)
		hello := map[string]any{"v": 2, "type": "hello", "host": cfg.PublicGameHost, "lobby_id": "main", "port": port, "previous_attempt_id": prior}
		if err := writeArenaControlMessage(secure, hello); err != nil {
			t.Fatal(err)
		}
		var challenge, ready map[string]any
		if err := readArenaTestFrame(secure, &challenge); err != nil {
			t.Fatal(err)
		}
		if err := readArenaTestFrame(secure, &ready); err != nil {
			t.Fatal(err)
		}
		if challenge["type"] != "challenge" || ready["type"] != "ready" || ready["attempt_id"] != challenge["attempt_id"] {
			t.Fatalf("TLS v2 control exchange did not create a fresh attempt: %v", ready)
		}
		return secure
	}
	pre := protocol.NewWriter()
	_ = pre.String("client")
	pre.Int32(2)
	pre.Int32(176)
	pre.Int32(0)
	_ = pre.MaybeString(selector)
	preregister := func(conn net.Conn, expected int32) {
		t.Helper()
		if err := protocol.WritePacket(conn, pre.Packet(protocol.TypePreregisterReceive)); err != nil {
			t.Fatal(err)
		}
		reply, err := protocol.ReadPacket(conn)
		if err != nil || reply.Type != expected {
			t.Fatalf("preregistration reply type %d, expected %d: %v", reply.Type, expected, err)
		}
	}
	preregister(dial(""), protocol.TypeKick)
	preregister(dial("BAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"), protocol.TypeKick)

	nativeDone := make(chan error, 1)
	go func() {
		conn, err := childGame.Accept()
		if err != nil {
			nativeDone <- err
			return
		}
		defer conn.Close()
		if _, err = backend.ReadPreamble(conn); err != nil {
			nativeDone <- err
			return
		}
		packet, err := protocol.ReadPacket(conn)
		if err != nil {
			nativeDone <- err
			return
		}
		if info, err := protocol.DecodePreregister(packet.Body); err != nil || info.Query != roomID {
			t.Error("Helper did not receive the exact hosted room")
		}
		answer := protocol.NewWriter()
		_ = answer.String("client")
		answer.Int32(2)
		answer.Int32(176)
		answer.Int32(0)
		_ = answer.String("Avalon")
		_ = answer.String(uuid)
		if err := protocol.WritePacket(conn, answer.Packet(protocol.TypePreregister)); err != nil {
			nativeDone <- err
			return
		}
		reg, err := protocol.ReadPacket(conn)
		if err == nil {
			if name, id, err := protocol.DecodeRegister(reg.Body); err != nil || name != "Verified" || id != playerID {
				t.Error("Helper registration did not preserve the verified identity")
			}
		}
		nativeDone <- err
		<-ctx.Done()
	}()
	verified := dial(previous)
	preregister(verified, protocol.TypePreregister)
	login := protocol.NewWriter()
	_ = login.String("network")
	login.Raw(make([]byte, 12))
	_ = login.String("NativeName")
	_ = login.MaybeString("")
	_ = login.String("team")
	_ = login.String(strings.Repeat("1", 64))
	if err := protocol.WritePacket(verified, login.Packet(protocol.TypeRegisterPlayer)); err != nil {
		t.Fatal(err)
	}
	if err := <-nativeDone; err != nil {
		t.Fatal(err)
	}
	if activated.Load() {
		t.Fatal("activated without independent admission")
	}
	seated.Store(true)
	waitUntil(t, 3*time.Second, activated.Load)
	server.transfers.mu.Lock()
	var receipt transfer.Receipt
	for _, r := range server.transfers.records {
		receipt = r.receipt
	}
	server.transfers.mu.Unlock()
	if receipt.State != "admitted" || receipt.Room.Code != roomID || !receipt.Room.CreatedAt.Equal(created) {
		t.Fatalf("wrong terminal transfer receipt: %+v", receipt)
	}
	preregister(dial(previous), protocol.TypeKick)
}
