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
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cascade/internal/auth"
	"cascade/internal/backend"
	"cascade/internal/config"
	"cascade/internal/database"
	"cascade/internal/plugin"
	"cascade/internal/protocol"
	"cascade/internal/redis"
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

func TestEnhancedSessionDoesNotUseStockAccountCommands(t *testing.T) {
	for _, command := range []string{"/login", "/CaScAdE:ClAiM"} {
		t.Run(command, func(t *testing.T) {
			peer, proxy := net.Pipe()
			t.Cleanup(func() { peer.Close(); proxy.Close() })
			if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			sess := &session{
				server: &Server{cfg: config.Config{RequireChatSignIn: true}},
				client: proxy, writeMu: new(sync.Mutex), authenticated: true,
				arenaAdmission: &arenaAdmission{},
			}
			sess.arenaVerified.Store(true)
			message := protocol.NewWriter()
			if err := message.String(command + " fixture-one fixture-two"); err != nil {
				t.Fatal(err)
			}
			handled := make(chan bool, 1)
			go func() { handled <- sess.handleAuthChat(context.Background(), message.Bytes()) }()
			reply, err := protocol.ReadPacket(peer)
			if err != nil {
				t.Fatal(err)
			}
			if reply.Type != protocol.TypeChatBroadcast ||
				!bytes.Contains(reply.Body, []byte("You are already authenticated.")) ||
				bytes.Contains(reply.Body, []byte("fixture-")) {
				t.Fatal("Enhanced command did not return a private already-authenticated reply")
			}
			if !<-handled || !sess.authenticated || sess.interactiveAuthStage != authPromptIdle {
				t.Fatal("Enhanced command was forwarded or changed authentication state")
			}
		})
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

func TestEnhancedSessionLogsOnlyRedactedOutcomes(t *testing.T) {
	var buf bytes.Buffer
	sess := &session{
		server: &Server{logger: log.New(&buf, "", 0)}, backendClient: &backend.Client{ID: "backend-a"},
		sessionID: "backend-session", arenaAdmission: &arenaAdmission{},
		playerID: "private-player-id", playerName: "private-player-name",
	}
	failure := fmt.Errorf("bind: %w", &backend.APIError{
		Status: http.StatusBadGateway, Code: "private-upstream-code", Message: "private-upstream-detail",
	})
	sess.logBindFailure(failure)
	sess.logBindFailure(errArenaConsentRequired)
	sess.logSessionEnd(failure)
	line := buf.String()
	if strings.Contains(line, "private-") {
		t.Fatalf("enhanced log included private data: %s", line)
	}
	for _, want := range []string{"backend-session", "backend-a", "outcome=refused", "outcome=consent_required", "registered=false"} {
		if !strings.Contains(line, want) {
			t.Errorf("enhanced log missing %q: %s", want, line)
		}
	}
}

// fakeAuthCache is a test double for the Redis auth-state cache.
type fakeAuthCache struct {
	uuid string
	ok   bool
}

func (f *fakeAuthCache) IsAuthenticated(string) (string, bool) { return f.uuid, f.ok }

func (f *fakeAuthCache) SetAuthenticated(_ string, uuid string, _ time.Duration) error {
	f.uuid, f.ok = uuid, true
	return nil
}

func (f *fakeAuthCache) RevokeAuthentication(_ context.Context, _ string, owner string) error {
	if f.uuid == owner {
		f.uuid, f.ok = "", false
	}
	return nil
}

// fakeStore satisfies database.Store for restoreAuth tests; only the
// binding lookup is exercised.
type fakeStore struct {
	binding         *database.PlayerBinding
	pendingBindings int
	pendingArgs     [6]string
}

func (f *fakeStore) GetBindingByGameUUID(string) (*database.PlayerBinding, error) {
	return f.binding, nil
}
func (f *fakeStore) GetRWArenaBinding(string) (*database.PlayerBinding, error) {
	return f.binding, nil
}
func (f *fakeStore) GetBindingsByHAUUID(string) ([]database.PlayerBinding, error) {
	return nil, nil
}
func (f *fakeStore) CreateProxyBinding(string, string) error { return nil }
func (f *fakeStore) ClaimBinding(string, string) error       { return nil }
func (f *fakeStore) SubmitRWArenaBinding(attemptID, coreUUID, launchID, deployment, gameUUID, gameName string) error {
	f.pendingBindings++
	f.pendingArgs = [6]string{attemptID, coreUUID, launchID, deployment, gameUUID, gameName}
	return nil
}
func (f *fakeStore) ApplyRWArenaBindingDecision(string, string, string) (string, error) {
	return "confirmed", nil
}
func (f *fakeStore) PurgeRWArenaBindings(int) (int64, error)   { return 0, nil }
func (f *fakeStore) GetLang(string) (string, error)            { return "en", nil }
func (f *fakeStore) SetLang(string, string) error              { return nil }
func (f *fakeStore) CleanupStaleProxyBindings() (int64, error) { return 0, nil }
func (f *fakeStore) Close() error                              { return nil }

func TestArenaPlayerBindingRequiresDurableMatchingOwner(t *testing.T) {
	const coreUUID = "0123456789abcdef0123456789abcdef"
	admission := &arenaAdmission{
		attempt: auth.RWArenaAttempt{
			ID:         "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
			Challenge:  "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB",
			Connection: "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC",
		},
		grant: auth.RWArenaGrant{CoreUUID: coreUUID, LaunchID: "DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD"},
	}
	t.Run("matching durable owner authenticates without trusting cached owner", func(t *testing.T) {
		store := &fakeStore{binding: &database.PlayerBinding{
			GameUUID: "rw-player-1", HAUserUUID: coreUUID, CBH: 1, Lang: "zh",
		}}
		cache := &fakeAuthCache{uuid: "stale-other-owner", ok: true}
		api := &fakeArenaAdmissionClient{attempt: admission.attempt}
		sess := &session{
			server:         &Server{db: store, rdb: cache, arenaAPI: api},
			arenaAdmission: admission,
		}
		if err := sess.bindArenaPlayer(context.Background(), "Player", "rw-player-1"); err != nil {
			t.Fatal(err)
		}
		if !sess.authenticated || !sess.arenaVerified.Load() || sess.haUserUUID != coreUUID ||
			cache.uuid != "stale-other-owner" || api.submitCalls != 0 {
			t.Fatalf("unexpected authenticated state: auth=%t verified=%t owner=%q cache=%q pending=%d",
				sess.authenticated, sess.arenaVerified.Load(), sess.haUserUUID, cache.uuid, api.submitCalls)
		}
		if sess.locale != "zh" {
			t.Fatal("Enhanced registration did not keep the owner's locale")
		}
	})

	t.Run("matching durable owner does not require Redis", func(t *testing.T) {
		store := &fakeStore{binding: &database.PlayerBinding{
			GameUUID: "rw-player-no-cache", HAUserUUID: coreUUID, CBH: 1,
		}}
		api := &fakeArenaAdmissionClient{attempt: admission.attempt}
		sess := &session{
			server:         &Server{db: store, arenaAPI: api},
			arenaAdmission: admission,
		}
		if err := sess.bindArenaPlayer(context.Background(), "Player", "rw-player-no-cache"); err != nil {
			t.Fatal(err)
		}
		if !sess.authenticated || !sess.arenaVerified.Load() || !sess.authCacheCurrent() {
			t.Fatalf("durable Arena owner was not authorized without Redis: auth=%t verified=%t",
				sess.authenticated, sess.arenaVerified.Load())
		}
	})

	t.Run("unclaimed identity submits pending consent and does not authenticate", func(t *testing.T) {
		store := &fakeStore{binding: &database.PlayerBinding{GameUUID: "rw-player-2", CBH: 0}}
		api := &fakeArenaAdmissionClient{attempt: admission.attempt}
		sess := &session{
			server:         &Server{db: store, arenaAPI: api, cfg: config.Config{RWArena: config.RWArenaConfig{Deployment: "cascade-a"}}},
			arenaAdmission: admission,
		}
		if err := sess.bindArenaPlayer(context.Background(), "Player Two", "rw-player-2"); err == nil {
			t.Fatal("unclaimed identity unexpectedly admitted")
		}
		wantPending := [6]string{
			admission.attempt.ID, admission.grant.CoreUUID, admission.grant.LaunchID,
			"cascade-a", "rw-player-2", "Player Two",
		}
		if sess.authenticated || sess.arenaVerified.Load() || api.submitCalls != 1 ||
			api.submitUUID != "rw-player-2" || api.submitName != "Player Two" ||
			store.pendingBindings != 1 || store.pendingArgs != wantPending {
			t.Fatalf("unexpected first-use state: auth=%t verified=%t remote=%d local=%d args=%+v",
				sess.authenticated, sess.arenaVerified.Load(), api.submitCalls, store.pendingBindings, store.pendingArgs)
		}
	})

	t.Run("different durable owner is refused without submitting consent", func(t *testing.T) {
		store := &fakeStore{binding: &database.PlayerBinding{
			GameUUID: "rw-player-3", HAUserUUID: "fedcba9876543210fedcba9876543210", CBH: 1,
		}}
		api := &fakeArenaAdmissionClient{attempt: admission.attempt}
		sess := &session{
			server:         &Server{db: store, arenaAPI: api},
			arenaAdmission: admission,
		}
		if err := sess.bindArenaPlayer(context.Background(), "Player Three", "rw-player-3"); err == nil {
			t.Fatal("identity owned by another account unexpectedly admitted")
		}
		if api.submitCalls != 0 || sess.authenticated || sess.arenaVerified.Load() {
			t.Fatalf("owner conflict changed auth state or created pending decision: pending=%d auth=%t verified=%t",
				api.submitCalls, sess.authenticated, sess.arenaVerified.Load())
		}
	})
}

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

func TestChatSignInRenewsExistingBinding(t *testing.T) {
	logger := log.New(os.Stderr, "", 0)
	db, err := database.NewGORMStore(database.DBConfig{Type: "sqlite", DSN: filepath.Join(t.TempDir(), "bindings.db")}, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	const gameID = "player"
	const gameName = "TestPlayer"
	if err := db.CreateProxyBinding(gameID, gameName); err != nil {
		t.Fatal(err)
	}
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"test","expires_in":3600}`)
		case "/internal/claim-user":
			var args map[string]string
			if err := json.NewDecoder(r.Body).Decode(&args); err != nil || r.Method != http.MethodPost ||
				r.Header.Get("Authorization") != "Bearer test" || args["username"] != gameName ||
				args["password"] != "test  secret" || args["email"] != "test@example.net" {
				t.Error("claim did not send its expected authenticated request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"success":false,"code":"username_already_bound","message":"test-secret"}`)
		case "/internal/verify-credentials":
			var args map[string]string
			if err := json.NewDecoder(r.Body).Decode(&args); err != nil || args["password"] != "test  secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			uuid := map[string]string{"login-owner": "owner-uuid", "login-other": "other-uuid"}[args["identifier"]]
			json.NewEncoder(w).Encode(map[string]string{"UUID": uuid, "Username": args["identifier"]})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(core.Close)
	cache := &fakeAuthCache{}
	server := &Server{db: db, auth: auth.New(core.URL, "test", "test", "Cascade"), rdb: cache}
	expire := func() { cache.ok = false }
	if addr := os.Getenv("CASCADE_TEST_REDIS_ADDR"); addr != "" {
		realCache, err := redis.New(addr, "", 0, fmt.Sprintf("cascade-login-test:%d:", time.Now().UnixNano()), logger)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { realCache.Close() })
		server.rdb = realCache
		expire = func() {
			if err := realCache.SetAuthenticated(gameID, "owner-uuid", time.Millisecond); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, time.Second, func() bool {
				_, active := realCache.IsAuthenticated(gameID)
				return !active
			})
		}
	}
	const registration = "https://account.example.net/register"
	const signInPrompt = "Armorial sign in: enter your email or username."
	server.cfg.RequireChatSignIn = true
	server.cfg.ChatRegistrationURL = registration
	peer, proxy := net.Pipe()
	t.Cleanup(func() { peer.Close(); proxy.Close() })
	sess := &session{client: proxy, server: server, writeMu: new(sync.Mutex), playerID: gameID, playerName: gameName}

	chat := func(message string, replies ...string) {
		t.Helper()
		if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		writer := protocol.NewWriter()
		if err := writer.String(message); err != nil {
			t.Fatal(err)
		}
		handled := make(chan bool, 1)
		go func() { handled <- sess.handleAuthChat(context.Background(), writer.Bytes()) }()
		for _, want := range replies {
			packet, err := protocol.ReadPacket(peer)
			if err != nil {
				t.Fatal(err)
			}
			reply := string(packet.Body)
			wantType := int32(protocol.TypeChatBroadcast)
			if want == signInPrompt {
				wantType = protocol.TypeRelayServerType
			}
			if packet.Type != wantType || !strings.Contains(reply, want) || strings.Contains(reply, "login-") || strings.Contains(reply, "secret") {
				t.Fatalf("unexpected private reply: %q", reply)
			}
		}
		select {
		case got := <-handled:
			if got != (len(replies) > 0) {
				t.Fatalf("handled = %v, expected %d private replies", got, len(replies))
			}
		case <-time.After(time.Second):
			t.Fatal("chat handler did not finish")
		}
	}
	chat("hello", registration)
	chat("/claim test  secret test@example.net", "The email address or username is already registered", signInPrompt, registration)
	chat("/login login-owner wrong-secret", "incorrect username or password", signInPrompt, registration)
	chat("/login login-empty test  secret", "service unavailable", registration)
	chat("/cascade:login login-owner test  secret", "Authentication successful.")
	chat("/avalon:start")
	expire()
	chat("/help", registration)
	chat("/login login-other test  secret", "service unavailable", registration)
	chat("/rooms", registration)
	chat("/login login-owner test  secret", "Authentication successful.")
	chat(".start")
	binding, err := db.GetBindingByGameUUID(gameID)
	if err != nil || binding == nil || binding.CBH != 1 || binding.HAUserUUID != "owner-uuid" {
		t.Fatalf("binding after repeat login = %+v, err = %v", binding, err)
	}
	expire()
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
			signer := newVetoFakePlugin("")
			commands := make(chan string, 1)
			control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/manifest":
					signer.signWrite(w, http.StatusOK, []byte(`{"schema":"cascade-plugin/manifest","protocol":"cascade-plugin/v1","id":"room","version":"1","events":{},"commandCapability":{"version":1,"commands":[{"name":"inspect"}]}}`))
					return
				case "/v1/commands/execute":
					var request struct {
						RoomCode string `json:"roomCode"`
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					commands <- request.RoomCode
					signer.signWrite(w, http.StatusOK, []byte(`{"status":"ok","reply":"Room checked."}`))
					return
				}
				if r.Method != http.MethodPut || r.URL.Path != "/v1/sessions/test/battleroom-guidance" {
					t.Errorf("unexpected guidance request: %s %s", r.Method, r.URL)
				}
				if admitted.Load() {
					w.Header().Set("Cascade-Room-Code", "GW01")
					w.WriteHeader(http.StatusNoContent)
				} else {
					w.Header().Set("Cascade-Room-Code", "PENDING")
					w.WriteHeader(http.StatusAccepted)
				}
				requests <- struct{}{}
			}))
			defer control.Close()
			plugins := plugin.NewConfig()
			plugins.Entries = []plugin.Entry{{
				Name: "room", BaseURL: control.URL, CommandPluginID: "room", Secrets: []string{vetoTestSecretHex},
			}}
			hub, err := plugin.New(plugins, plugin.ProxyInfo{ProxyID: "test", HostVersion: plugin.HostVersion}, log.New(os.Stderr, "", 0))
			if err != nil {
				t.Fatal(err)
			}
			defer hub.Close()
			waitUntil(t, time.Second, func() bool { return hub.Status()[0].Ready })
			target, err := backend.NewClient(config.BackendConfig{ID: "target", ControlURL: control.URL, TrustMode: "open"}, "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			player, proxy := net.Pipe()
			defer player.Close()
			defer proxy.Close()
			sess := &session{
				server: &Server{rdb: &fakeAuthCache{uuid: "account", ok: true}, plugins: hub},
				client: proxy, writeMu: new(sync.Mutex), backendClient: target, sessionID: "test",
				playerID: "player",
			}
			sess.server.cfg.RequireChatSignIn = true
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
				if room := sess.admittedRoom.Load(); room != nil {
					t.Fatal("pending admission set a room for plugin commands")
				}
				admitted.Store(true)
			}
			_ = player.SetReadDeadline(time.Now().Add(3 * time.Second))
			packet, err := protocol.ReadPacket(player)
			if err != nil || !bytes.Contains(packet.Body, []byte("No other rooms")) {
				t.Fatalf("battleroom guidance: packet=%v err=%v", packet, err)
			}
			if room := sess.admittedRoom.Load(); room == nil || *room != "GW01" {
				t.Fatal("confirmed admission did not set the current room for plugin commands")
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("guidance loop continued after a successful reply")
			}
			writer := protocol.NewWriter()
			if err := writer.String("/cascade.room:inspect"); err != nil {
				t.Fatal(err)
			}
			go sess.handleAuthChat(ctx, writer.Bytes())
			packet, err = protocol.ReadPacket(player)
			if err != nil || !bytes.Contains(packet.Body, []byte("Room checked.")) {
				t.Fatalf("plugin command reply: packet=%v err=%v", packet, err)
			}
			select {
			case roomCode := <-commands:
				if roomCode != "GW01" {
					t.Fatalf("plugin got room %q, want GW01", roomCode)
				}
			case <-ctx.Done():
				t.Fatal("plugin command was never invoked")
			}
		})
	}
}
