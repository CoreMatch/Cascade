package plugin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPlayerCommandOwnershipAndExecution(t *testing.T) {
	secret := []byte("test-command-key-with-enough-bytes")
	var calls atomic.Int32
	manifest := func(id string) *Manifest {
		return &Manifest{
			Schema: ManifestSchema, Protocol: ProtocolV1, ID: id, Version: "1",
			Events: map[string]EventCapability{},
			CommandCapability: &CommandCapability{Version: 1, Commands: []CommandRegistration{
				{Name: "Rank", Aliases: []string{"Position"}},
				{Name: "Help", Aliases: []string{"PluginHelp"}},
			}},
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		timestamp, err := strconv.ParseInt(r.Header.Get(headerTimestamp), 10, 64)
		if err != nil || r.Header.Get(headerSignature) != signBody(secret, timestamp, body) {
			t.Error("command request signature missing or incorrect")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var response []byte
		switch r.URL.Path {
		case "/v1/manifest":
			response, _ = json.Marshal(manifest("stats"))
		case "/v1/commands/execute":
			calls.Add(1)
			var request commandRequest
			if err := json.Unmarshal(body, &request); err != nil {
				t.Error(err)
			}
			if request.Command != "rank" || request.PlayerID != "player" || request.RoomCode != "room" || request.RequestID == "" || request.Version != 1 {
				t.Errorf("unexpected command context: %+v", request)
			}
			if request.Arguments == "timeout" {
				<-r.Context().Done()
				return
			}
			if request.Arguments != "x: y  z" {
				t.Errorf("arguments not preserved: %q", request.Arguments)
			}
			response = []byte(`{"status":"denied","reply":"Ranking access denied."}`)
		default:
			t.Errorf("unexpected request path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ts := time.Now().Unix()
		w.Header().Set(headerTimestamp, strconv.FormatInt(ts, 10))
		w.Header().Set(headerSignature, signBody(secret, ts, response))
		_, _ = w.Write(response)
	}))
	defer server.Close()

	h := &Hub{cfg: Config{AdmissionTimeoutMs: 250}, client: server.Client()}
	p := &Plugin{
		entry:   Entry{CommandPluginID: "stats", BaseURL: server.URL},
		secrets: [][]byte{secret}, hub: h, ready: true,
	}
	_, _, m, err := p.fetchManifest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p.manifest = m
	h.plugins = []*Plugin{p}

	dispatch := func(message string) (bool, string) {
		t.Helper()
		command, ok := ParsePlayerCommand(message)
		if !ok {
			t.Fatalf("invalid test command %q", message)
		}
		return h.DispatchPlayerCommand(context.Background(), command, "player", "room")
	}
	for _, command := range []string{"/help", "/pluginhelp"} {
		if handled, _ := dispatch(command); handled {
			t.Fatalf("%s is reserved for qualified lookup", command)
		}
	}

	second := manifest("ratings")
	if err := second.negotiateCommands("ratings"); err != nil {
		t.Fatal(err)
	}
	h.plugins = append(h.plugins, &Plugin{entry: Entry{CommandPluginID: "ratings"}, manifest: second, hub: h, ready: true})
	if handled, message := dispatch("/rank"); !handled || !strings.Contains(message, "/"+commandSource+".ratings:rank") || !strings.Contains(message, "/help") || calls.Load() != 0 {
		t.Fatalf("ambiguous dispatch: handled=%t message=%q calls=%d", handled, message, calls.Load())
	}

	if handled, message := dispatch("/" + strings.ToUpper(commandSource) + ".STATS:POSITION\tx: y  z"); !handled || message != "Ranking access denied." || calls.Load() != 1 {
		t.Fatalf("qualified dispatch: handled=%t message=%q calls=%d", handled, message, calls.Load())
	}
	if handled, message := dispatch("/" + commandSource + ".stats:rank timeout"); !handled || message != commandUnavailable || calls.Load() != 2 {
		t.Fatalf("timed-out dispatch: handled=%t message=%q calls=%d", handled, message, calls.Load())
	}
	h.plugins = h.plugins[:1]
	p.markUnready()
	if handled, message := dispatch("/rank"); !handled || message != commandUnavailable || calls.Load() != 2 {
		t.Fatalf("unready owner lost command: handled=%t message=%q calls=%d", handled, message, calls.Load())
	}
}

func TestCommandRegistrationRequiresMatchingGrant(t *testing.T) {
	m := &Manifest{
		ID: "stats", CommandCapability: &CommandCapability{
			Version: 1, Commands: []CommandRegistration{{Name: "Rank", Aliases: []string{"rank"}}},
		},
	}
	if err := m.negotiateCommands(""); err != nil || len(m.commandNames) != 0 {
		t.Fatalf("unsigned grant created a registration: %v", err)
	}
	if err := m.negotiateCommands("another-id"); err == nil {
		t.Fatal("incorrect grant ID accepted")
	}
	if err := m.negotiateCommands("stats"); err == nil {
		t.Fatal("duplicate normalized name accepted")
	}
}
