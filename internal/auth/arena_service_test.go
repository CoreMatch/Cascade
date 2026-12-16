package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestArenaServiceVerifier(t *testing.T) {
	const resource = "https://cascade.example.invalid/rw"
	const scope = "rw_lobby_read"
	var issued atomic.Int32
	core := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			issued.Add(1)
			id, secret, _ := r.BasicAuth()
			if id != "cascade-verifier" || secret != "fixture" || r.FormValue("scope") != "ops.token.verify" || r.FormValue("resource") != "" {
				t.Error("unexpected verifier token request")
			}
			fmt.Fprint(w, `{"success":true,"data":{"access_token":"verifier","token_type":"Bearer","expires_in":600}}`)
		case "/internal/verify-token":
			var req map[string]string
			if json.NewDecoder(r.Body).Decode(&req) != nil || req["resource"] != resource || r.Header.Get("Authorization") != "Bearer verifier" {
				t.Error("unexpected introspection request")
			}
			switch req["token"] {
			case "unavailable":
				w.WriteHeader(http.StatusServiceUnavailable)
			case "rejected":
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"success":false,"code":"oauth_invalid_grant"}`)
			default:
				id, aud, grant, service := "arena", resource, scope, true
				switch req["token"] {
				case "wrong-principal":
					id = "sibling"
				case "wrong-recipient":
					aud = "https://sibling.example.invalid/rw"
				case "wrong-scope":
					grant = "rw_binding_decide"
				case "human":
					service = false
				}
				fmt.Fprintf(w, `{"success":true,"data":{"is_service":%t,"client_id":%q,"resource":%q,"scopes":[%q]}}`, service, id, aud, grant)
			}
		default:
			t.Error("unexpected endpoint")
		}
	}))
	defer core.Close()
	verifier, err := NewArenaServiceVerifier(core.URL, resource, "cascade-verifier", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	verifier.http.Transport = core.Client().Transport
	for token, want := range map[string]error{
		"correct": nil, "wrong-principal": ErrArenaServiceDenied, "wrong-recipient": ErrArenaServiceDenied,
		"wrong-scope": ErrArenaServiceDenied, "human": ErrArenaServiceDenied, "rejected": ErrArenaServiceDenied,
		"unavailable": ErrArenaServiceUnavailable,
	} {
		if err := verifier.Verify(t.Context(), token, "arena", scope); !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", token, err, want)
		}
	}
	if issued.Load() != 1 {
		t.Fatalf("expected one verifier token, issued %d", issued.Load())
	}
	if _, err := NewArenaServiceVerifier("http://core.example.invalid", resource, "test", "test"); err == nil {
		t.Fatal("plaintext issuer accepted")
	}
}
