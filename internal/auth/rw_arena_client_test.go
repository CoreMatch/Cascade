package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestRWArenaClientIssuesBoundTokenAndCallsScopedEndpoints(t *testing.T) {
	const resource = "https://cascade.example/rw"
	var mu sync.Mutex
	tokenRequests := 0
	var requests []struct {
		Path  string
		Token string
		Body  map[string]any
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			mu.Lock()
			tokenRequests++
			mu.Unlock()
			if username, password, ok := r.BasicAuth(); !ok || username != "cascade-client" || password != "client-secret" {
				t.Errorf("unexpected OAuth client authentication")
			}
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse token form: %v", err)
			}
			if r.Form.Get("grant_type") != "client_credentials" ||
				r.Form.Get("resource") != resource || r.Form.Get("scope") != rwArenaServiceScopes {
				t.Errorf("unexpected OAuth request: %v", r.Form)
			}
			writeTestJSON(w, map[string]any{
				"success": true,
				"data":    map[string]any{"access_token": "bound-service-token", "token_type": "Bearer", "expires_in": 3600},
			})
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		mu.Lock()
		requests = append(requests, struct {
			Path  string
			Token string
			Body  map[string]any
		}{r.URL.Path, r.Header.Get("Authorization"), body})
		callIndex := len(requests)
		mu.Unlock()
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("content type = %q", r.Header.Get("Content-Type"))
		}
		switch r.URL.Path {
		case "/api/rw/service/challenges/register", "/api/rw/service/bindings/pending":
			writeTestJSON(w, map[string]any{"success": true, "message": "", "data": map[string]any{}, "meta": map[string]any{"request_id": "fixture"}})
		case "/api/rw/service/challenges/consume":
			if callIndex == 2 {
				w.WriteHeader(http.StatusAccepted)
				writeTestJSON(w, map[string]any{"success": true, "message": "pending", "data": map[string]any{}, "meta": map[string]any{"request_id": "fixture"}})
			} else {
				writeTestJSON(w, map[string]any{
					"success": true, "message": "", "data": map[string]any{
						"core_uuid": "0123456789abcdef0123456789abcdef",
						"launch_id": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
					}, "meta": map[string]any{"request_id": "fixture"},
				})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := NewRWArenaClient(server.URL, server.URL, resource, "cascade-client", "client-secret")
	if err != nil {
		t.Fatal(err)
	}
	client.http = server.Client()
	selection := RWArenaSelection{Lobby: "arena-a", Host: "cascade.example", Port: 5123}
	attempt := RWArenaAttempt{
		ID:         "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		Challenge:  "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB",
		Connection: "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC",
	}
	if err := client.RegisterChallenge(context.Background(), selection, attempt); err != nil {
		t.Fatalf("register challenge: %v", err)
	}
	grant, pending, err := client.ConsumeChallenge(context.Background(), attempt)
	if err != nil || !pending || grant != nil {
		t.Fatalf("pending consume = (%+v, %t, %v)", grant, pending, err)
	}
	grant, pending, err = client.ConsumeChallenge(context.Background(), attempt)
	if err != nil || pending || grant == nil ||
		grant.CoreUUID != "0123456789abcdef0123456789abcdef" ||
		grant.LaunchID != "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" {
		t.Fatalf("approved consume = (%+v, %t, %v)", grant, pending, err)
	}
	if err := client.SubmitPendingBinding(context.Background(), attempt, "rw-game-id", "Player"); err != nil {
		t.Fatalf("submit pending binding: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if tokenRequests != 1 {
		t.Fatalf("token endpoint called %d times, want one cached issuance", tokenRequests)
	}
	if len(requests) != 4 {
		t.Fatalf("business requests = %d, want 4", len(requests))
	}
	if requests[0].Path != "/api/rw/service/challenges/register" ||
		requests[0].Token != "Bearer bound-service-token" ||
		requests[0].Body["lobby_id"] != "arena-a" ||
		requests[0].Body["attempt_id"] != attempt.ID ||
		requests[0].Body["connection_id"] != attempt.Connection {
		t.Fatalf("unexpected challenge registration request: %+v", requests[0])
	}
	if requests[3].Path != "/api/rw/service/bindings/pending" ||
		requests[3].Body["game_uuid"] != "rw-game-id" ||
		requests[3].Body["game_name"] != "Player" {
		t.Fatalf("unexpected pending binding request: %+v", requests[3])
	}
}

func TestNewRWArenaClientRejectsUntrustedEndpointsAndMissingCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, apiURL, issuer, resource, clientID, secret string
	}{
		{name: "external http", apiURL: "http://arena.example", issuer: "https://auth.example", resource: "https://arena.example/rw", clientID: "client", secret: "secret"},
		{name: "missing resource", apiURL: "https://arena.example", issuer: "https://auth.example", resource: "", clientID: "client", secret: "secret"},
		{name: "missing service secret", apiURL: "https://arena.example", issuer: "https://auth.example", resource: "https://arena.example/rw", clientID: "client"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewRWArenaClient(tc.apiURL, tc.issuer, tc.resource, tc.clientID, tc.secret); err == nil {
				t.Fatal("invalid Arena client configuration was accepted")
			}
		})
	}
	if _, err := NewRWArenaClient("http://127.0.0.1:8080", "https://auth.example", "https://arena.example/rw", "client", "secret"); err != nil {
		t.Fatalf("loopback HTTP test endpoint refused: %v", err)
	}
}

func writeTestJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		panic(err)
	}
}
