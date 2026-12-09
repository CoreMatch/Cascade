package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cascade/internal/backend"
	"cascade/internal/config"
	"cascade/internal/database"
	"cascade/internal/protocol"
)

func TestSessionForwardsOpaqueFramesBothDirections(t *testing.T) {
	clientPeer, clientProxy := net.Pipe()
	backendPeer, backendProxy := net.Pipe()
	server := &Server{}
	server.cfg.ReadTimeoutSec = 0
	server.cfg.HealthIntervalSec = 30
	sess := &session{
		server: server, client: clientProxy, backend: backendProxy,
		backendClient: &backend.Client{ID: "test"},
		writeMu:       new(sync.Mutex),
	}
	sess.bound.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		sess.run(ctx)
		close(done)
	}()

	clientPacket := protocol.Packet{Type: 777, Body: []byte{1, 2, 3, 4}}
	clientWrite := make(chan error, 1)
	go func() { clientWrite <- protocol.WritePacket(clientPeer, clientPacket) }()
	gotFromClient, err := protocol.ReadPacket(backendPeer)
	if err != nil {
		t.Fatal(err)
	}
	if gotFromClient.Type != clientPacket.Type || string(gotFromClient.Body) != string(clientPacket.Body) {
		t.Fatalf("client packet changed: %+v", gotFromClient)
	}
	if err := <-clientWrite; err != nil {
		t.Fatal(err)
	}

	backendPacket := protocol.Packet{Type: 778, Body: []byte{9, 8, 7}}
	backendWrite := make(chan error, 1)
	go func() { backendWrite <- protocol.WritePacket(backendPeer, backendPacket) }()
	gotFromBackend, err := protocol.ReadPacket(clientPeer)
	if err != nil {
		t.Fatal(err)
	}
	if gotFromBackend.Type != backendPacket.Type || string(gotFromBackend.Body) != string(backendPacket.Body) {
		t.Fatalf("backend packet changed: %+v", gotFromBackend)
	}
	if err := <-backendWrite; err != nil {
		t.Fatal(err)
	}

	cancel()
	_ = clientPeer.Close()
	_ = backendPeer.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("session did not stop after cancellation")
	}
}

func TestAuthHandlerLeavesBackendCommandsUnmodified(t *testing.T) {
	writer := protocol.NewWriter()
	if err := writer.String("/start"); err != nil {
		t.Fatal(err)
	}
	sess := &session{server: &Server{}}
	if sess.handleAuthChat(context.Background(), writer.Bytes()) {
		t.Fatal("backend-owned /start command was consumed by proxy")
	}
}

func TestBindFailureLogCarriesDiagnostics(t *testing.T) {
	var buf bytes.Buffer
	sess := &session{
		server:        &Server{logger: log.New(&buf, "", 0)},
		backendClient: &backend.Client{ID: "backend-a"},
		sessionID:     "session-123",
		writeMu:       new(sync.Mutex),
	}

	// Backend API errors must surface HTTP status and error code.
	bindErr := fmt.Errorf("bind backend session identity: %w", &backend.APIError{
		Status: http.StatusBadGateway, Code: "invalid_token", Message: "token rejected",
	})
	sess.logBindFailure(bindErr)
	line := buf.String()
	for _, want := range []string{"session-123", "backend-a", "502", "invalid_token", "token rejected"} {
		if !strings.Contains(line, want) {
			t.Fatalf("log line missing %q: %s", want, line)
		}
	}

	// Non-API errors keep the same session/backend context.
	buf.Reset()
	sess.logBindFailure(errors.New("decode player registration: short buffer"))
	line = buf.String()
	for _, want := range []string{"session-123", "backend-a", "short buffer"} {
		if !strings.Contains(line, want) {
			t.Fatalf("log line missing %q: %s", want, line)
		}
	}
}

// fakeAuthCache is a test double for the Redis auth-state cache.
type fakeAuthCache struct {
	uuid string
	ok   bool
}

func (f *fakeAuthCache) IsAuthenticated(string) (string, bool) { return f.uuid, f.ok }

func (f *fakeAuthCache) SetAuthenticated(string, string, time.Duration) error { return nil }

// fakeStore satisfies database.Store for restoreAuth tests; only the
// binding lookup is exercised.
type fakeStore struct {
	binding *database.PlayerBinding
}

func (f *fakeStore) GetBindingByGameUUID(string) (*database.PlayerBinding, error) {
	return f.binding, nil
}
func (f *fakeStore) GetBindingsByHAUUID(string) ([]database.PlayerBinding, error) {
	return nil, nil
}
func (f *fakeStore) CreateProxyBinding(string, string) error   { return nil }
func (f *fakeStore) ClaimBinding(string, string) error         { return nil }
func (f *fakeStore) GetLang(string) (string, error)            { return "en", nil }
func (f *fakeStore) SetLang(string, string) error              { return nil }
func (f *fakeStore) CleanupStaleProxyBindings() (int64, error) { return 0, nil }
func (f *fakeStore) Close() error                              { return nil }

func TestRestoreAuthOnlyTrustsCachedStateWithABinding(t *testing.T) {
	for _, test := range []struct {
		name       string
		cache      *fakeAuthCache
		store      *fakeStore
		wantAuth   bool
		wantHAUUID string
	}{
		{
			name:       "cached auth with an existing binding restores the session",
			cache:      &fakeAuthCache{uuid: "ha-user-1", ok: true},
			store:      &fakeStore{binding: &database.PlayerBinding{GameUUID: "game-1"}},
			wantAuth:   true,
			wantHAUUID: "ha-user-1",
		},
		{
			name:  "cached auth without a binding stays unauthenticated",
			cache: &fakeAuthCache{uuid: "ha-user-1", ok: true},
			store: &fakeStore{},
		},
		{
			name:  "no cached auth stays unauthenticated",
			cache: &fakeAuthCache{},
			store: &fakeStore{binding: &database.PlayerBinding{GameUUID: "game-1"}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			sess := &session{
				server:   &Server{rdb: test.cache, db: test.store},
				playerID: "game-1",
			}
			sess.restoreAuth()
			if sess.authenticated != test.wantAuth || sess.haUserUUID != test.wantHAUUID {
				t.Fatalf("restoreAuth = (authenticated=%v, uuid=%q), want (%v, %q)",
					sess.authenticated, sess.haUserUUID, test.wantAuth, test.wantHAUUID)
			}
		})
	}
}

func TestRestoreAuthWithoutRedisOrDatabaseIsANoOp(t *testing.T) {
	sess := &session{server: &Server{}, playerID: "game-1"}
	sess.restoreAuth() // must not panic
	if sess.authenticated {
		t.Fatal("session became authenticated without a cache or database")
	}
}

func TestChatSignInGate(t *testing.T) {
	const registration = "https://account.example.net/register"
	for _, tc := range []struct {
		name     string
		message  string
		signedIn bool
		active   bool
		want     []string
	}{
		{"ordinary chat", "hello", false, false, []string{registration}},
		{"backend command", "/help", false, false, []string{registration}},
		{"proxy command", "/rooms", false, false, []string{registration}},
		{"malformed command", "/avalon::start", false, false, []string{registration}},
		{"qualified account command", "/CaScAdE:LoGiN\temail@example.net", false, false, []string{"Usage: /login", registration}},
		{"failed login", "/login email@example.net secret", false, false, []string{"Authentication service is not configured", registration}},
		{"expired", "/start", true, false, []string{registration}},
		{"active", "/avalon:start", true, true, nil},
		{"unknown qualified Cascade command", "/cascade:missing", true, true, []string{"/help"}},
		{"signed-in malformed command", "/avalon::start", true, true, []string{"/help"}},
		{"signed-in invalid rooms arguments", "/rooms unwanted", true, true, []string{"Usage: /rooms Type /help"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, proxy := net.Pipe()
			t.Cleanup(func() { peer.Close(); proxy.Close() })
			if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			server := &Server{rdb: &fakeAuthCache{uuid: "account", ok: tc.active}}
			server.cfg.RequireChatSignIn = true
			server.cfg.ChatRegistrationURL = registration
			sess := &session{client: proxy, server: server, writeMu: new(sync.Mutex), authenticated: tc.signedIn, haUserUUID: "account"}
			writer := protocol.NewWriter()
			if err := writer.String(tc.message); err != nil {
				t.Fatal(err)
			}
			handled := make(chan bool, 1)
			go func() { handled <- sess.handleAuthChat(context.Background(), writer.Bytes()) }()
			for _, want := range tc.want {
				packet, err := protocol.ReadPacket(peer)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Contains(packet.Body, []byte(want)) || bytes.Contains(packet.Body, []byte("secret")) {
					t.Fatalf("unexpected private reply: %q", packet.Body)
				}
			}
			select {
			case got := <-handled:
				if got != (len(tc.want) > 0) {
					t.Fatalf("handled = %v", got)
				}
			case <-time.After(time.Second):
				t.Fatal("chat handler did not finish")
			}
		})
	}
}

// TestPlayerCommandCatalog is run against the shared MC-Contract catalog in CI.
func TestPlayerCommandCatalog(t *testing.T) {
	path := os.Getenv("PLAYER_COMMAND_CATALOG")
	if path == "" {
		t.Skip("shared catalog checkout not configured")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if digest := fmt.Sprintf("%x", sha256.Sum256(data)); digest != backend.PlayerCatalogDigest {
		t.Fatalf("compiled command catalog digest = %s, shared catalog digest = %s", backend.PlayerCatalogDigest, digest)
	}
	var catalog struct{ Cascade []string }
	if err := json.Unmarshal(data, &catalog); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(playerCommands)); !slices.Equal(got, catalog.Cascade) {
		t.Fatalf("registered Cascade commands = %v, catalog = %v", got, catalog.Cascade)
	}
}

func TestBattleroomGuidanceWaitsForSignedInAndAdmitted(t *testing.T) {
	for _, admissionFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("admissionFirst=%t", admissionFirst), func(t *testing.T) {
			var admitted atomic.Bool
			admitted.Store(admissionFirst)
			requests := make(chan struct{}, 4)
			control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPut || r.URL.Path != "/v1/sessions/test/battleroom-guidance" {
					t.Errorf("unexpected guidance request: %s %s", r.Method, r.URL)
				}
				if admitted.Load() {
					w.WriteHeader(http.StatusNoContent)
				} else {
					w.WriteHeader(http.StatusAccepted)
				}
				requests <- struct{}{}
			}))
			defer control.Close()
			target, err := backend.NewClient(config.BackendConfig{ID: "target", ControlURL: control.URL, TrustMode: "open"}, "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			player, proxy := net.Pipe()
			defer player.Close()
			defer proxy.Close()
			sess := &session{
				server: &Server{rdb: &fakeAuthCache{uuid: "account", ok: true}},
				client: proxy, writeMu: new(sync.Mutex), backendClient: target, sessionID: "test",
			}
			sess.bound.Store(true)
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				sess.waitForBattleroom(ctx)
			}()
			if admissionFirst {
				select {
				case <-requests:
					t.Fatal("guidance request sent before sign-in")
				case <-time.After(1100 * time.Millisecond):
				}
			}
			sess.haUserUUID, sess.authenticated, sess.locale = "account", true, "en"
			sess.updateGuidanceIdentity()
			if !admissionFirst {
				select {
				case <-requests:
				case <-ctx.Done():
					t.Fatal("signed-in player never requested confirmation")
				}
				_ = player.SetReadDeadline(time.Now().Add(30 * time.Millisecond))
				if _, err := protocol.ReadPacket(player); err == nil {
					t.Fatal("guidance delivered before admission")
				}
				admitted.Store(true)
			}
			_ = player.SetReadDeadline(time.Now().Add(3 * time.Second))
			packet, err := protocol.ReadPacket(player)
			if err != nil || !bytes.Contains(packet.Body, []byte("No other rooms")) {
				t.Fatalf("battleroom guidance: packet=%v err=%v", packet, err)
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("guidance loop continued after a successful reply")
			}
		})
	}
}
