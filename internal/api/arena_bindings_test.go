package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cascade/internal/auth"
	"cascade/internal/database"
)

type fakeRWArenaDecisionStore struct {
	state string
	err   error
	calls int
	args  [3]string
}

func (f *fakeRWArenaDecisionStore) ApplyRWArenaBindingDecision(attemptID, coreUUID, decision string) (string, error) {
	f.calls++
	f.args = [3]string{attemptID, coreUUID, decision}
	return f.state, f.err
}

func TestArenaBindingDecisionRequiresScopedServiceAndStrictBody(t *testing.T) {
	const validBody = `{"attempt_id":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","core_uuid":"0123456789abcdef0123456789abcdef","decision":"confirm"}`
	for _, tc := range []struct {
		name, body, contentType string
		token                   string
		verifyErr               error
		status                  int
		code                    string
	}{
		{name: "no credentials", body: validBody, contentType: "application/json", status: http.StatusUnauthorized, code: "rw_auth_refused"},
		{name: "wrong scope or principal", body: validBody, contentType: "application/json", token: "fixture", verifyErr: auth.ErrArenaServiceDenied, status: http.StatusForbidden, code: "rw_auth_refused"},
		{name: "verifier unavailable", body: validBody, contentType: "application/json", token: "fixture", verifyErr: auth.ErrArenaServiceUnavailable, status: http.StatusServiceUnavailable, code: "rw_dependency_unavailable"},
		{name: "duplicate property", body: strings.Replace(validBody, `"decision":"confirm"`, `"decision":"confirm","decision":"cancel"`, 1), contentType: "application/json", token: "fixture", status: http.StatusBadRequest, code: "rw_request_invalid"},
		{name: "unknown property", body: strings.TrimSuffix(validBody, "}") + `,"extra":true}`, contentType: "application/json", token: "fixture", status: http.StatusBadRequest, code: "rw_request_invalid"},
		{name: "multiple documents", body: validBody + `{}`, contentType: "application/json", token: "fixture", status: http.StatusBadRequest, code: "rw_request_invalid"},
		{name: "wrong media type", body: validBody, contentType: "text/plain", token: "fixture", status: http.StatusBadRequest, code: "rw_request_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeRWArenaDecisionStore{state: "confirmed"}
			verifyCalls := 0
			router := ProxyRouter(&fakeProxyService{}, nil, nil, func(options *proxyOptions) {
				options.arenaBinding = arenaBindingDecisionOptions{
					principal: "cascade-a",
					store:     store,
					verify: func(_ context.Context, token, principal, scope string) error {
						verifyCalls++
						if token != "fixture" || principal != "cascade-a" || scope != arenaBindingDecisionScope {
							t.Errorf("verification was not bound to caller/scope: %q %q %q", token, principal, scope)
						}
						return tc.verifyErr
					},
				}
			})
			req := httptest.NewRequest(http.MethodPost, "/api/rw/bindings/decision", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.contentType)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)
			if recorder.Code != tc.status || !strings.Contains(recorder.Body.String(), tc.code) ||
				!strings.Contains(recorder.Body.String(), `"request_id":`) ||
				recorder.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unexpected response: %d %s", recorder.Code, recorder.Body.String())
			}
			wantVerify := tc.token != ""
			if (verifyCalls > 0) != wantVerify {
				t.Fatalf("verifier calls = %d, want verification=%t", verifyCalls, wantVerify)
			}
			wantStore := tc.status == http.StatusOK
			if (store.calls > 0) != wantStore {
				t.Fatalf("store calls = %d, want persistence=%t", store.calls, wantStore)
			}
		})
	}
}

func TestArenaBindingDecisionAppliesAndReturnsDurableState(t *testing.T) {
	store := &fakeRWArenaDecisionStore{state: "confirmed"}
	router := ProxyRouter(&fakeProxyService{}, nil, nil, func(options *proxyOptions) {
		options.arenaBinding = arenaBindingDecisionOptions{
			principal: "cascade-a", store: store,
			verify: func(_ context.Context, _, principal, scope string) error {
				if principal != "cascade-a" || scope != arenaBindingDecisionScope {
					t.Fatalf("wrong service grant: principal=%q scope=%q", principal, scope)
				}
				return nil
			},
		}
	})
	req := httptest.NewRequest(http.MethodPost, "/api/rw/bindings/decision",
		strings.NewReader(`{"attempt_id":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","core_uuid":"0123456789abcdef0123456789abcdef","decision":"confirm"}`))
	req.Header.Set("Authorization", "Bearer fixture")
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"state":"confirmed"`) ||
		!strings.Contains(recorder.Body.String(), `"request_id":`) {
		t.Fatalf("unexpected response: %d %s", recorder.Code, recorder.Body.String())
	}
	if store.calls != 1 || store.args != [3]string{
		"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "0123456789abcdef0123456789abcdef", "confirm",
	} {
		t.Fatalf("decision store call = %d %+v", store.calls, store.args)
	}
}

func TestArenaBindingDecisionMapsPersistenceFailures(t *testing.T) {
	for _, tc := range []struct {
		name, state, code string
		err               error
		status            int
	}{
		{name: "unknown", err: database.ErrRWArenaBindingUnknown, status: http.StatusNotFound, code: "rw_attempt_unknown"},
		{name: "invalid", err: database.ErrRWArenaBindingInvalid, status: http.StatusBadRequest, code: "rw_request_invalid"},
		{name: "expired", err: database.ErrRWArenaBindingExpired, status: http.StatusGone, code: "rw_attempt_expired"},
		{name: "conflict", err: database.ErrRWArenaBindingConflict, status: http.StatusOK, code: `"state":"conflict"`},
		{name: "storage unavailable", err: errors.New("storage fixture"), status: http.StatusServiceUnavailable, code: "rw_dependency_unavailable"},
		{name: "invalid state", state: "unexpected", status: http.StatusServiceUnavailable, code: "rw_dependency_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeRWArenaDecisionStore{state: tc.state, err: tc.err}
			router := ProxyRouter(&fakeProxyService{}, nil, nil, func(options *proxyOptions) {
				options.arenaBinding = arenaBindingDecisionOptions{
					principal: "cascade-a", store: store,
					verify: func(context.Context, string, string, string) error { return nil },
				}
			})
			req := httptest.NewRequest(http.MethodPost, "/api/rw/bindings/decision",
				strings.NewReader(`{"attempt_id":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","core_uuid":"0123456789abcdef0123456789abcdef","decision":"confirm"}`))
			req.Header.Set("Authorization", "Bearer fixture")
			req.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)
			if recorder.Code != tc.status || !strings.Contains(recorder.Body.String(), tc.code) {
				t.Fatalf("unexpected failure: %d %s", recorder.Code, recorder.Body.String())
			}
		})
	}
}
