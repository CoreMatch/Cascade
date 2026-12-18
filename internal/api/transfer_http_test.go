package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cascade/internal/config"
	"cascade/internal/transfer"
)

type testTransferService struct {
	calls int
}

func (s *testTransferService) RequestTransfer(_ context.Context, grant transfer.Grant, req transfer.Request) (transfer.Receipt, error) {
	s.calls++
	if grant.Principal != "service" || !grant.AllowsSource("lobby", "player") || req.TargetBackendID != "game" {
		return transfer.Receipt{}, transfer.ErrDenied
	}
	return transfer.Receipt{RequestID: req.RequestID, State: "redirected"}, nil
}

func (*testTransferService) TransferReceipt(transfer.Grant, string) (transfer.Receipt, error) {
	return transfer.Receipt{}, transfer.ErrMissing
}

func (*testTransferService) FindTransferSession(transfer.Grant, string) (transfer.Session, error) {
	return transfer.Session{}, transfer.ErrMissing
}

func TestTransferScopeAndStrictInput(t *testing.T) {
	service := &testTransferService{}
	router := ProxyRouter(&fakeProxyService{}, nil, nil, WithTransfer(service, []config.TransferTokenConfig{
		{Token: "request-token", Principal: "service", Scopes: []string{"request"}, Sources: []string{"lobby"},
			Targets: []string{"game"}, Players: []string{"player"}},
		{Token: "read-token", Principal: "service", Scopes: []string{"read"}},
	}))
	send := func(method, url, token, body string, code int) string {
		t.Helper()
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("%s %s: %d want %d: %s", method, url, w.Code, code, w.Body.String())
		}
		return w.Body.String()
	}
	const path = "/api/transfers"
	const request = `{"requestId":"move","sourceSessionId":"sid","targetBackendId":"game"}`
	send(http.MethodPost, path, "", request, http.StatusUnauthorized)
	send(http.MethodPost, path, "read-token", request, http.StatusForbidden)
	send(http.MethodPost, path, "request-token", `{"extensions":{"unknown":{}}}`, http.StatusBadRequest)
	if body := send(http.MethodPost, path, "request-token", request, http.StatusAccepted); !strings.Contains(body, `"state":"redirected"`) {
		t.Fatalf("missing receipt: %s", body)
	}
	send(http.MethodGet, path+"/move", "request-token", "", http.StatusForbidden)
	send(http.MethodGet, path+"/move", "read-token", "", http.StatusNotFound)
	if service.calls != 1 {
		t.Fatalf("dispatched %d calls", service.calls)
	}
}
