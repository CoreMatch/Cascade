package proxy

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"cascade/internal/auth"
	"cascade/internal/backend"
	"cascade/internal/config"
	"cascade/internal/database"
	"cascade/internal/protocol"
	"cascade/internal/redis"
)

func TestEnhancedFirstUseRegistrationRequiresDurableConsent(t *testing.T) {
	const core, gameID, name = "0123456789abcdef0123456789abcdef", "native-test-identity", "Fixture Player"
	const staleOwner = "fedcba9876543210fedcba9876543210"
	logger := log.New(io.Discard, "", 0)
	var cache authCache = &fakeAuthCache{}
	if addr := os.Getenv("CASCADE_TEST_REDIS_ADDR"); addr != "" {
		realCache, err := redis.New(addr, "", 0, fmt.Sprintf("cascade-arena-test:%d:", time.Now().UnixNano()), logger)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { realCache.Close() })
		cache = realCache
	}
	if err := cache.SetAuthenticated(gameID, staleOwner, time.Minute); err != nil {
		t.Fatal(err)
	}
	if owner, ok := cache.IsAuthenticated(gameID); !ok || owner != staleOwner {
		t.Fatal("quick-login cache was not seeded with a conflicting owner")
	}
	observedCache := &arenaObservedAuthCache{authCache: cache}
	store, err := database.NewGORMStore(database.DBConfig{Type: "sqlite", DSN: filepath.Join(t.TempDir(), "cascade.db")}, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	listen := func() net.Listener {
		t.Helper()
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { listener.Close() })
		return listener
	}
	game, ingress := listen(), listen()
	binds := make(chan string, 2)
	control := http.NewServeMux()
	control.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"backendId":"fixture","status":"ready"}`)
	})
	control.HandleFunc("GET /v1/rooms", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"backendId":"fixture","generatedAt":%q,"rooms":[]}`, time.Now().UTC().Format(time.RFC3339Nano))
	})
	control.HandleFunc("PUT /v1/sessions/{id}/identity", func(w http.ResponseWriter, r *http.Request) {
		binds <- r.PathValue("id")
		w.WriteHeader(http.StatusNoContent)
	})
	httpBackend := httptest.NewServer(control)
	t.Cleanup(httpBackend.Close)

	serverTLS, clientTLS := arenaProbeTLS(t)
	cfg := config.Config{
		GameListenAddr: ingress.Addr().String(), PublicGameHost: clientTLS.ServerName,
		DefaultBackendID: "fixture", HealthIntervalSec: 1, RegisterTimeoutSec: 3, PendingSessionTimeoutSec: 3,
		Backends: []config.BackendConfig{{
			ID: "fixture", ControlURL: httpBackend.URL, GameAddress: game.Addr().String(), TrustMode: "open",
		}},
		RWArena: config.RWArenaConfig{Lobby: "fixture", Deployment: "fixture"},
	}
	directory, err := backend.NewDirectory(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	launch, err := newRWArenaAttempt()
	if err != nil {
		t.Fatal(err)
	}
	admission := &fakeArenaAdmissionClient{grant: &auth.RWArenaGrant{CoreUUID: core, LaunchID: launch.ID}}
	server := &Server{
		cfg: cfg, logger: logger, db: store, rdb: observedCache, directory: directory,
		signer:   &tokenSigner{issuer: "fixture", keyID: "test-key", key: key},
		arenaTLS: serverTLS, arenaAPI: admission,
		arenaRollout: arenaRollout{negotiating: true, publishing: true},
	}
	directory.Start(t.Context())
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.serveGame(t.Context(), ingress, "") }()
	t.Cleanup(func() {
		ingress.Close()
		<-serveDone
	})
	waitUntil(t, 4*time.Second, func() bool {
		_, _, published := server.ArenaLobbyRoutes()
		return published && server.Ready()
	})

	pre := protocol.NewWriter()
	_ = pre.String("client")
	pre.Int32(2)
	pre.Int32(176)
	pre.Int32(0)
	_ = pre.MaybeString("")
	reg := protocol.NewWriter()
	_ = reg.String("network")
	reg.Raw(make([]byte, 12))
	_ = reg.String(name)
	_ = reg.MaybeString("")
	_ = reg.String("team")
	_ = reg.String(gameID)
	regPacket := reg.Packet(protocol.TypeRegisterPlayer)

	// Preregistration is allowed to reach Avalon after TLS ready, but not the
	// native RegisterPlayer packet until the binding has actually been claimed.
	type observation struct {
		sessionID string
		packet    protocol.Packet
		err       error
	}
	backendRead := func() observation {
		conn, err := game.Accept()
		if err != nil {
			return observation{err: err}
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		id, err := backend.ReadPreamble(conn)
		if err != nil {
			return observation{err: err}
		}
		packet, err := protocol.ReadPacket(conn)
		if err != nil || packet.Type != protocol.TypePreregisterReceive {
			return observation{err: fmt.Errorf("unexpected preregistration type %d: %v", packet.Type, err)}
		}
		if err := protocol.WritePacket(conn, protocol.Packet{Type: protocol.TypePreregister}); err != nil {
			return observation{err: err}
		}
		packet, err = protocol.ReadPacket(conn)
		return observation{sessionID: id, packet: packet, err: err}
	}
	connect := func() (attempt string, got observation) {
		t.Helper()
		result := make(chan observation, 1)
		go func() { result <- backendRead() }()
		client := tls.Client(arenaProbeDial(t, ingress), clientTLS)
		defer client.Close()
		hello := map[string]any{"v": 1, "type": "hello", "lobby_id": "fixture",
			"host": clientTLS.ServerName, "port": ingress.Addr().(*net.TCPAddr).Port}
		if err := writeArenaControlMessage(client, hello); err != nil {
			t.Fatal(err)
		}
		var challenge, ready struct {
			Type string `json:"type"`
			ID   string `json:"attempt_id"`
		}
		if err := readArenaTestFrame(client, &challenge); err != nil || challenge.Type != "challenge" || !validArenaOpaque(challenge.ID) {
			t.Fatalf("expected challenge, got %+v: %v", challenge, err)
		}
		if err := readArenaTestFrame(client, &ready); err != nil || ready.Type != "ready" || ready.ID != challenge.ID {
			t.Fatalf("expected ready for challenge, got %+v: %v", ready, err)
		}
		if err := protocol.WritePacket(client, pre.Packet(protocol.TypePreregisterReceive)); err != nil {
			t.Fatal(err)
		}
		if reply, err := protocol.ReadPacket(client); err != nil || reply.Type != protocol.TypePreregister {
			t.Fatalf("expected native preregistration reply: type=%d err=%v", reply.Type, err)
		}
		if err := protocol.WritePacket(client, regPacket); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-result:
			return challenge.ID, got
		case <-time.After(4 * time.Second):
			t.Fatal("backend fixture did not complete")
			return "", observation{}
		}
	}
	first, rejected := connect()
	if rejected.sessionID == "" || !errors.Is(rejected.err, io.EOF) || len(binds) != 0 {
		t.Fatalf("unconfirmed identity reached the backend bind or registration: %+v binds=%d", rejected, len(binds))
	}
	if owner, err := store.GetBindingByGameUUID(gameID); err != nil || owner != nil {
		t.Fatalf("first use persisted an owner without consent: %+v (%v)", owner, err)
	}
	if state, err := store.ApplyRWArenaBindingDecision(first, core, "confirm"); err != nil || state != "confirmed" {
		t.Fatalf("confirming pending first use: %q %v", state, err)
	}
	second, admitted := connect()
	if second == first || admitted.err != nil || admitted.packet.Type != regPacket.Type || !bytes.Equal(admitted.packet.Body, regPacket.Body) {
		t.Fatalf("fresh retry did not forward native registration: %+v", admitted)
	}
	select {
	case id := <-binds:
		if id != admitted.sessionID || id == rejected.sessionID {
			t.Fatalf("backend bind did not match fresh session: %q", id)
		}
	default:
		t.Fatal("registration forwarded before backend identity binding")
	}
	waitUntil(t, time.Second, func() bool { return server.connections.Load() == 0 })
	if admission.submitCalls != 1 || admission.submitUUID != gameID || admission.submitName != name || admission.consumeCalls != 2 {
		t.Fatal("expected one correlated consent and two independent admissions")
	}
	if reads, writes := observedCache.reads.Load(), observedCache.writes.Load(); reads != 0 || writes != 0 {
		t.Fatalf("Enhanced registration consulted or updated quick login: reads=%d writes=%d", reads, writes)
	}
	if owner, ok := cache.IsAuthenticated(gameID); !ok || owner != staleOwner {
		t.Fatal("Enhanced registration changed the stock quick-login entry")
	}

	// The same native registration on a stock socket must stay on the stock
	// path, even after an Enhanced binding and grant for that player exist.
	stockResult := make(chan observation, 1)
	go func() { stockResult <- backendRead() }()
	stockClient := arenaProbeDial(t, ingress)
	defer stockClient.Close()
	if err := protocol.WritePacket(stockClient, pre.Packet(protocol.TypePreregisterReceive)); err != nil {
		t.Fatal(err)
	}
	if reply, err := protocol.ReadPacket(stockClient); err != nil || reply.Type != protocol.TypePreregister {
		t.Fatalf("expected stock preregistration reply: type=%d err=%v", reply.Type, err)
	}
	if err := protocol.WritePacket(stockClient, regPacket); err != nil {
		t.Fatal(err)
	}
	select {
	case stock := <-stockResult:
		if stock.err != nil || stock.sessionID == admitted.sessionID ||
			stock.packet.Type != regPacket.Type || !bytes.Equal(stock.packet.Body, regPacket.Body) {
			t.Fatalf("stock registration did not reach a separate backend session: %+v", stock)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("stock backend fixture did not complete")
	}
	_ = stockClient.Close()
	waitUntil(t, time.Second, func() bool { return server.connections.Load() == 0 })
	if admission.attempt.ID != second || admission.consumeCalls != 2 || admission.submitCalls != 1 {
		t.Fatal("stock registration used Enhanced authorization")
	}
	if observedCache.reads.Load() == 0 {
		t.Fatal("stock registration did not follow the legacy quick-login path")
	}
}

type arenaObservedAuthCache struct {
	authCache
	reads, writes atomic.Int32
}

func (c *arenaObservedAuthCache) IsAuthenticated(gameUUID string) (string, bool) {
	c.reads.Add(1)
	return c.authCache.IsAuthenticated(gameUUID)
}

func (c *arenaObservedAuthCache) SetAuthenticated(gameUUID, owner string, ttl time.Duration) error {
	c.writes.Add(1)
	return c.authCache.SetAuthenticated(gameUUID, owner, ttl)
}
