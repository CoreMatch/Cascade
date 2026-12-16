package api

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"cascade/internal/auth"
	"cascade/internal/backend"
)

func TestArenaLobbyProjection(t *testing.T) {
	for _, tc := range []struct {
		name, token, body string
		status            int
		disabled          bool
		verifyErr         error
		observeErr        error
	}{
		{name: "disabled", token: "fixture", disabled: true, status: 401, body: "rw_auth_refused"},
		{name: "anonymous", status: 401, body: "rw_auth_refused"},
		{name: "denied", token: "fixture", verifyErr: auth.ErrArenaServiceDenied, status: 403, body: "rw_auth_refused"},
		{name: "issuer unavailable", token: "fixture", verifyErr: auth.ErrArenaServiceUnavailable, status: 503, body: "rw_dependency_unavailable"},
		{name: "observation unavailable", token: "fixture", observeErr: errors.New("private"), status: 503, body: "rw_dependency_unavailable"},
		{name: "observed without enhanced admission", token: "fixture", status: 200, body: `"enhanced":false`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var read bool
			r := ProxyRouter(&fakeProxyService{}, nil, nil, func(options *proxyOptions) {
				if tc.disabled {
					return
				}
				options.arenaLobby = arenaLobbyOptions{
					principal: "arena-a",
					verify: func(_ context.Context, token, principal, scope string) error {
						if token != "fixture" || principal != "arena-a" || scope != "rw_lobby_read" {
							t.Error("route did not bind the configured principal and scope")
						}
						return tc.verifyErr
					},
					projection: func() (ArenaLobbyProjection, error) {
						read = true
						return ArenaLobbyProjection{ArenaLobbyObservation: backend.ArenaLobbyObservation{BackendID: "default"}}, tc.observeErr
					},
				}
			})
			req := httptest.NewRequest("GET", "/api/rw/lobby-projection", nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.body) || !strings.Contains(w.Body.String(), `"request_id":`) ||
				w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "private") {
				t.Fatalf("unexpected response: %d %s", w.Code, w.Body.String())
			}
			if read != (tc.status == 200 || tc.observeErr != nil) {
				t.Fatal("unexpected observation read")
			}
			if tc.status == 200 && !strings.Contains(w.Body.String(), `"transfer_ports":[]`) {
				t.Fatal("missing empty transfer ports array")
			}
		})
	}
}
