package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"cascade/internal/backend"
	"cascade/internal/config"
)

// fakeCompetitionService is the control-plane half of the facade tests: it
// records exactly what the HTTP layer decided (principal, ids, forwarded body)
// and replays a canned manager-shaped reply.
type fakeCompetitionService struct {
	raw    []byte
	status int
	err    error

	calls      []string
	principals []string
	ids        []string
	opIDs      []string
	specs      []backend.CompetitionSpec
	requestIDs []string
	bodies     []json.RawMessage
	renews     []any
}

var _ CompetitionService = (*fakeCompetitionService)(nil)

func (f *fakeCompetitionService) record(call, principal, id string) {
	f.calls = append(f.calls, call)
	f.principals = append(f.principals, principal)
	f.ids = append(f.ids, id)
}

func (f *fakeCompetitionService) reply() ([]byte, int, error) {
	return f.raw, f.status, f.err
}

func (f *fakeCompetitionService) ReserveCompetitionRoom(_ context.Context, principal, requestID string, spec backend.CompetitionSpec) ([]byte, int, error) {
	f.record("reserve", principal, "")
	f.requestIDs = append(f.requestIDs, requestID)
	f.specs = append(f.specs, spec)
	return f.reply()
}

func (f *fakeCompetitionService) GetCompetitionRoom(_ context.Context, principal, reservationID string) ([]byte, int, error) {
	f.record("get", principal, reservationID)
	return f.reply()
}

func (f *fakeCompetitionService) DeleteCompetitionRoom(_ context.Context, principal, reservationID string) ([]byte, int, error) {
	f.record("delete", principal, reservationID)
	return f.reply()
}

func (f *fakeCompetitionService) SubmitCompetitionOperation(_ context.Context, principal, reservationID string, body json.RawMessage) ([]byte, int, error) {
	f.record("operation", principal, reservationID)
	f.bodies = append(f.bodies, body)
	return f.reply()
}

func (f *fakeCompetitionService) GetCompetitionOperation(_ context.Context, principal, reservationID, operationID string) ([]byte, int, error) {
	f.record("receipt", principal, reservationID)
	f.opIDs = append(f.opIDs, operationID)
	return f.reply()
}

func (f *fakeCompetitionService) RenewCompetitionRoom(_ context.Context, principal, reservationID string, body any) ([]byte, int, error) {
	f.record("renew", principal, reservationID)
	f.renews = append(f.renews, body)
	return f.reply()
}

func competitionTokens(entries ...config.CompetitionTokenConfig) []config.CompetitionTokenConfig {
	return entries
}

func grant(token, principal string, scopes ...string) config.CompetitionTokenConfig {
	return config.CompetitionTokenConfig{Token: token, Principal: principal, Scopes: scopes}
}

func newCompetitionRouter(service CompetitionService, tokens []config.CompetitionTokenConfig) *gin.Engine {
	gin.SetMode(gin.TestMode)
	return ProxyRouter(&fakeProxyService{ready: true}, nil, nil, WithCompetition(service, tokens))
}

func competitionRequest(router *gin.Engine, method, target, body, authorization string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	router.ServeHTTP(recorder, request)
	return recorder
}

// competitionFixturePath resolves an MC-Contract fixture. The contract checkout
// is a sibling (or symlink) of this repository, so a machine without it skips
// rather than fails, mirroring internal/backend/contract_test.go.
func competitionFixture(t *testing.T, name string) []byte {
	t.Helper()
	dir := filepath.Join("docs", "api", "fixtures", "first-release-competition", "cascade-control", name)
	candidates := []string{
		filepath.Join("..", "..", "MC-Contract", dir),
		filepath.Join("..", "..", "..", "MC-Contract", dir),
	}
	if root := strings.TrimSpace(os.Getenv("HA_CONTRACT_DIR")); root != "" {
		candidates = append([]string{filepath.Join(root, dir)}, candidates...)
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, "Desktop", "HA", "MC-Contract", dir))
	}
	for _, candidate := range candidates {
		raw, err := os.ReadFile(candidate)
		if err == nil {
			return raw
		}
	}
	t.Skip("MC-Contract fixtures are not available on this machine")
	return nil
}

var competitionRoutes = []struct {
	method string
	target string
	body   string
}{
	{http.MethodPost, "/api/competition/rooms", `{"requestId":"r1","fixtureId":"fx","rosterRevision":1,"policyVersion":"p","participants":[{"participantRef":"ha:1","team":0}]}`},
	{http.MethodGet, "/api/competition/rooms/res_1", ""},
	{http.MethodDelete, "/api/competition/rooms/res_1", ""},
	{http.MethodPost, "/api/competition/rooms/res_1/operations", `{"operationId":"op1","generation":"gen","grantVersion":1,"type":"start"}`},
	{http.MethodGet, "/api/competition/rooms/res_1/operations/op1", ""},
	{http.MethodPost, "/api/competition/rooms/res_1/renew", `{"grantVersion":1}`},
}

// TestCompetitionBearerGateDeniesUnknownCallers pins the default-deny rule: a
// missing, malformed or unknown bearer secret is always 401
// cascade_competition_denied, and so is every request while no token is
// configured at all.
func TestCompetitionBearerGateDeniesUnknownCallers(t *testing.T) {
	allScopes := competitionTokens(grant("secret-token", "autumn-cup", "create", "control", "renew"))
	for _, test := range []struct {
		name   string
		tokens []config.CompetitionTokenConfig
		header string
	}{
		{"missing header", allScopes, ""},
		{"empty bearer", allScopes, "Bearer "},
		{"unknown token", allScopes, "Bearer not-the-token"},
		{"wrong scheme", allScopes, "Token secret-token"},
		{"bare credentials", allScopes, "secret-token"},
		{"no tokens configured", nil, "Bearer secret-token"},
		{"half-filled grant table", competitionTokens(grant("", "autumn-cup", "create"), grant("secret-token", "", "create")), "Bearer secret-token"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &fakeCompetitionService{}
			router := newCompetitionRouter(service, test.tokens)
			for _, route := range competitionRoutes {
				recorder := competitionRequest(router, route.method, route.target, route.body, test.header)
				assertErrorEnvelope(t, recorder, http.StatusUnauthorized, codeCascadeCompetitionDenied)
			}
			if len(service.calls) != 0 {
				t.Fatalf("service was reached for an unauthenticated caller: %v", service.calls)
			}
		})
	}
}

// TestCompetitionScopeMatrix walks the three authorities independently: a token
// only grants the routes its scopes name, and the renew route answers 401
// rather than 403 when the scope is missing.
func TestCompetitionScopeMatrix(t *testing.T) {
	tokens := competitionTokens(
		grant("create-only", "cup-create", "create"),
		grant("control-only", "cup-control", "control"),
		grant("renew-only", "cup-renew", "renew"),
	)
	service := &fakeCompetitionService{status: http.StatusOK, raw: []byte("{}\n")}
	router := newCompetitionRouter(service, tokens)

	for _, test := range []struct {
		token   string
		route   string
		method  string
		target  string
		body    string
		purpose string
	}{
		{"create-only", "rooms", http.MethodPost, "/api/competition/rooms", `{"requestId":"r1","fixtureId":"fx","rosterRevision":1,"policyVersion":"p","participants":[{"participantRef":"ha:1","team":0}]}`, "want 200"},
		{"create-only", "get", http.MethodGet, "/api/competition/rooms/res_1", "", "want 403"},
		{"create-only", "delete", http.MethodDelete, "/api/competition/rooms/res_1", "", "want 403"},
		{"create-only", "operations", http.MethodPost, "/api/competition/rooms/res_1/operations", `{"operationId":"op1","generation":"gen","grantVersion":1,"type":"start"}`, "want 403"},
		{"create-only", "receipt", http.MethodGet, "/api/competition/rooms/res_1/operations/op1", "", "want 403"},
		{"create-only", "renew", http.MethodPost, "/api/competition/rooms/res_1/renew", `{"grantVersion":1}`, "want 401"},
		{"control-only", "rooms", http.MethodPost, "/api/competition/rooms", `{"requestId":"r1","fixtureId":"fx","rosterRevision":1,"policyVersion":"p","participants":[{"participantRef":"ha:1","team":0}]}`, "want 403"},
		{"control-only", "get", http.MethodGet, "/api/competition/rooms/res_1", "", "want 200"},
		{"control-only", "delete", http.MethodDelete, "/api/competition/rooms/res_1", "", "want 200"},
		{"control-only", "operations", http.MethodPost, "/api/competition/rooms/res_1/operations", `{"operationId":"op1","generation":"gen","grantVersion":1,"type":"start"}`, "want 200"},
		{"control-only", "receipt", http.MethodGet, "/api/competition/rooms/res_1/operations/op1", "", "want 200"},
		{"control-only", "renew", http.MethodPost, "/api/competition/rooms/res_1/renew", `{"grantVersion":1}`, "want 401"},
		{"renew-only", "rooms", http.MethodPost, "/api/competition/rooms", `{"requestId":"r1","fixtureId":"fx","rosterRevision":1,"policyVersion":"p","participants":[{"participantRef":"ha:1","team":0}]}`, "want 403"},
		{"renew-only", "get", http.MethodGet, "/api/competition/rooms/res_1", "", "want 403"},
		{"renew-only", "renew", http.MethodPost, "/api/competition/rooms/res_1/renew", `{"grantVersion":1}`, "want 200"},
	} {
		t.Run(test.token+"/"+test.route, func(t *testing.T) {
			before := len(service.calls)
			recorder := competitionRequest(router, test.method, test.target, test.body, "Bearer "+test.token)
			if strings.HasPrefix(test.purpose, "want 200") {
				if recorder.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200 (%s)", recorder.Code, recorder.Body.String())
				}
				if len(service.calls) != before+1 {
					t.Fatalf("service calls = %v, want one more", service.calls[before:])
				}
				return
			}
			wantStatus := http.StatusForbidden
			if strings.Contains(test.purpose, "401") {
				wantStatus = http.StatusUnauthorized
			}
			assertErrorEnvelope(t, recorder, wantStatus, codeCascadeCompetitionDenied)
			if !strings.Contains(recorder.Body.String(), "scope") {
				t.Fatalf("scope rejection does not name the missing scope: %s", recorder.Body.String())
			}
			if len(service.calls) != before {
				t.Fatalf("service was reached without the scope: %v", service.calls[before:])
			}
		})
	}
}

// TestCompetitionCreateMatchesContractFixture sends the contract request fixture
// and requires the response body to be the contract response fixture byte for
// byte, which also proves the facade does not re-encode a projected body.
func TestCompetitionCreateMatchesContractFixture(t *testing.T) {
	response := competitionFixture(t, "create-room.response.json")
	service := &fakeCompetitionService{raw: response, status: http.StatusOK}
	router := newCompetitionRouter(service, competitionTokens(grant("tok", "autumn-cup", "create")))

	recorder := competitionRequest(router, http.MethodPost, "/api/competition/rooms",
		string(competitionFixture(t, "create-room.request.json")), "Bearer tok")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.String() != string(response) {
		t.Fatalf("body is not the contract fixture\n--- got ---\n%s\n--- want ---\n%s", recorder.Body.String(), response)
	}
	if got := recorder.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("content-type = %q", got)
	}

	if len(service.calls) != 1 || service.calls[0] != "reserve" {
		t.Fatalf("calls = %v", service.calls)
	}
	if service.principals[0] != "autumn-cup" {
		t.Fatalf("principal = %q, want the configured principal", service.principals[0])
	}
	if service.requestIDs[0] != "fx_autumn_cup_r16_m03@2" {
		t.Fatalf("requestId = %q", service.requestIDs[0])
	}
	spec := service.specs[0]
	if spec.FixtureID != "fx_autumn_cup_r16_m03" || spec.RosterRevision != 2 ||
		spec.PolicyVersion != "autumn-cup-policy-v3" || spec.MaxPlayers != 4 || len(spec.Participants) != 4 {
		t.Fatalf("spec = %+v", spec)
	}
	for index, participant := range spec.Participants {
		if participant.Team != []int{0, 0, 1, 1}[index] {
			t.Fatalf("participant %d team = %d: %+v", index, participant.Team, participant)
		}
		if participant.Seat != nil {
			t.Fatalf("participant %d invented a seat: %+v", index, participant)
		}
	}
	bot := spec.Participants[3]
	if !bot.Bot || bot.ParticipantRef != "bot:ai-kira" || bot.AccountRef != nil {
		t.Fatalf("bot participant was mangled: %+v", bot)
	}
	human := spec.Participants[0]
	if human.Name != "-lnb-" || human.AccountRef == nil || *human.AccountRef != "10001" {
		t.Fatalf("human participant was mangled: %+v", human)
	}
}

// TestCompetitionCreateRejectsBadRosters separates shape errors (the binding
// tags answer invalid_json_body) from frozen-roster defects (the registered
// cascade_competition_invalid_participants code).
func TestCompetitionCreateRejectsBadRosters(t *testing.T) {
	service := &fakeCompetitionService{raw: []byte("{}\n"), status: http.StatusOK}
	router := newCompetitionRouter(service, competitionTokens(grant("tok", "autumn-cup", "create")))
	post := func(body string) *httptest.ResponseRecorder {
		return competitionRequest(router, http.MethodPost, "/api/competition/rooms", body, "Bearer tok")
	}
	withParticipants := func(participants string) string {
		return `{"requestId":"r1","fixtureId":"fx","rosterRevision":1,"policyVersion":"p","maxPlayers":4,"participants":` + participants + `}`
	}

	for _, test := range []struct {
		name string
		body string
		code string
	}{
		{"not json", "{not-json", codeInvalidJSONBody},
		{"json array", `[{"requestId":"r1"}]`, codeInvalidJSONBody},
		{"blank fixtureId", `{"requestId":"r1","fixtureId":"   ","rosterRevision":1,"policyVersion":"p","participants":[{"participantRef":"ha:1","team":0}]}`, codeCascadeCompetitionInvalidParticipants},
		{"missing requestId", `{"fixtureId":"fx","rosterRevision":1,"policyVersion":"p","participants":[{"participantRef":"ha:1","team":0}]}`, codeInvalidJSONBody},
		{"missing fixtureId", `{"requestId":"r1","rosterRevision":1,"policyVersion":"p","participants":[{"participantRef":"ha:1","team":0}]}`, codeInvalidJSONBody},
		{"zero rosterRevision", `{"requestId":"r1","fixtureId":"fx","rosterRevision":0,"policyVersion":"p","participants":[{"participantRef":"ha:1","team":0}]}`, codeInvalidJSONBody},
		{"no participants", withParticipants(`[]`), codeInvalidJSONBody},
		{"participant without team", withParticipants(`[{"participantRef":"ha:1"}]`), codeInvalidJSONBody},
		{"negative seat", withParticipants(`[{"participantRef":"ha:1","team":0,"seat":-1}]`), codeInvalidJSONBody},
		{"blank participantRef", withParticipants(`[{"participantRef":"   ","team":0}]`), codeCascadeCompetitionInvalidParticipants},
		{"duplicate participantRef", `{"requestId":"r1","fixtureId":"fx","rosterRevision":1,"policyVersion":"p","maxPlayers":4,"participants":[{"participantRef":"ha:1","team":0},{"participantRef":"ha:1","team":1}]}`, codeCascadeCompetitionInvalidParticipants},
		{"roster larger than maxPlayers", `{"requestId":"r1","fixtureId":"fx","rosterRevision":1,"policyVersion":"p","maxPlayers":1,"participants":[{"participantRef":"ha:1","team":0},{"participantRef":"ha:2","team":1}]}`, codeCascadeCompetitionInvalidParticipants},
		{"seat outside fixture range", withParticipants(`[{"participantRef":"ha:1","team":0,"seat":4}]`), codeCascadeCompetitionInvalidParticipants},
		{"duplicated seat", withParticipants(`[{"participantRef":"ha:1","team":0,"seat":1},{"participantRef":"ha:2","team":1,"seat":1}]`), codeCascadeCompetitionInvalidParticipants},
		{"bot with accountRef", withParticipants(`[{"participantRef":"bot:ai","team":0,"accountRef":"9","bot":true}]`), codeCascadeCompetitionInvalidParticipants},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := len(service.calls)
			assertErrorEnvelope(t, post(test.body), http.StatusBadRequest, test.code)
			if len(service.calls) != before {
				t.Fatalf("service was reached with an invalid body: %v", service.calls[before:])
			}
		})
	}
}

// TestCompetitionBackendCodesMapToFacadeCodes walks the manager's UPPER_SNAKE
// competition codes onto the registered cascade_competition_* codes, keeping the
// manager's message. CAPACITY_UNAVAILABLE is forced to 503 no matter which
// status the manager used for it.
func TestCompetitionBackendCodesMapToFacadeCodes(t *testing.T) {
	for _, test := range []struct {
		apiStatus  int
		apiCode    string
		wantStatus int
		wantCode   string
	}{
		{http.StatusNotFound, "RESERVATION_NOT_FOUND", http.StatusNotFound, codeCascadeCompetitionNotFound},
		{http.StatusConflict, "GENERATION_MISMATCH", http.StatusConflict, codeCascadeCompetitionGenerationMismatch},
		{http.StatusConflict, "REVISION_STALE", http.StatusConflict, codeCascadeCompetitionRevisionStale},
		{http.StatusConflict, "GRANT_REVOKED", http.StatusConflict, codeCascadeCompetitionGrantRevoked},
		{http.StatusConflict, "OPERATION_ID_CONFLICT", http.StatusConflict, codeCascadeCompetitionOperationIDConflict},
		{http.StatusBadRequest, "INVALID_OPERATION", http.StatusBadRequest, codeCascadeCompetitionInvalidOperation},
		{http.StatusBadRequest, "INVALID_PARTICIPANTS", http.StatusBadRequest, codeCascadeCompetitionInvalidParticipants},
		{http.StatusConflict, "CAPACITY_UNAVAILABLE", http.StatusServiceUnavailable, codeCascadeCompetitionCapacityUnavailable},
	} {
		t.Run(test.apiCode, func(t *testing.T) {
			service := &fakeCompetitionService{err: &backend.APIError{
				Status: test.apiStatus, Code: test.apiCode, Message: "manager wording for " + test.apiCode,
			}}
			router := newCompetitionRouter(service, competitionTokens(grant("tok", "cup", "create", "control", "renew")))
			recorder := competitionRequest(router, http.MethodGet, "/api/competition/rooms/res_1", "", "Bearer tok")
			assertErrorEnvelope(t, recorder, test.wantStatus, test.wantCode)
			if !strings.Contains(recorder.Body.String(), "manager wording for "+test.apiCode) {
				t.Fatalf("manager message was dropped: %s", recorder.Body.String())
			}
		})
	}
}

// TestCompetitionRevisionStaleMatchesContractFixture reproduces the registered
// error fixture: identical success/code/message, with a freshly minted
// request_id instead of the fixture's literal one.
func TestCompetitionRevisionStaleMatchesContractFixture(t *testing.T) {
	var want struct {
		Success bool   `json:"success"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(competitionFixture(t, "error.revision-stale.json"), &want); err != nil {
		t.Fatal(err)
	}
	service := &fakeCompetitionService{err: &backend.APIError{
		Status: http.StatusConflict, Code: "REVISION_STALE", Message: want.Message,
	}}
	router := newCompetitionRouter(service, competitionTokens(grant("tok", "cup", "control")))
	recorder := competitionRequest(router, http.MethodPost, "/api/competition/rooms/res_1/operations",
		`{"operationId":"op1","generation":"gen","grantVersion":1,"expectedRevision":13,"type":"start"}`, "Bearer tok")

	requestID := assertErrorEnvelope(t, recorder, http.StatusConflict, want.Code)
	var got struct {
		Success bool   `json:"success"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("envelope = %+v, want %+v", got, want)
	}
	if strings.Contains(requestID, "9f2c41d0") {
		t.Fatalf("request_id was copied from the fixture: %s", requestID)
	}
}

// TestCompetitionProxyConditionsMap covers the checks the facade performs
// itself: ownership, idempotency-key reuse and a malformed typed operation.
func TestCompetitionProxyConditionsMap(t *testing.T) {
	for _, test := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"foreign reservation", backend.ErrCompetitionDenied, http.StatusForbidden, codeCascadeCompetitionDenied},
		{"reused requestId", backend.ErrCompetitionRequestConflict, http.StatusConflict, codeCascadeCompetitionOperationIDConflict},
		{"malformed operation", backend.ErrCompetitionBadOperation, http.StatusBadRequest, codeCascadeCompetitionInvalidOperation},
		{"manager unreachable", backend.ErrBackendDown, http.StatusServiceUnavailable, codeCascadeBackendUnavailable},
		{"unclassified failure", errCompetitionProbe, http.StatusServiceUnavailable, codeCascadeBackendUnavailable},
		{"unrelated contract code", &backend.APIError{Status: http.StatusForbidden, Code: "FORBIDDEN", Message: "nope"}, http.StatusForbidden, "FORBIDDEN"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &fakeCompetitionService{err: test.err}
			router := newCompetitionRouter(service, competitionTokens(grant("tok", "cup", "create", "control", "renew")))
			assertErrorEnvelope(t,
				competitionRequest(router, http.MethodGet, "/api/competition/rooms/res_1", "", "Bearer tok"),
				test.wantStatus, test.wantCode)
		})
	}
}

var errCompetitionProbe = errCompetitionProbeValue("dial tcp: connection refused")

type errCompetitionProbeValue string

func (e errCompetitionProbeValue) Error() string { return string(e) }

// TestCompetitionReceiptsPassThroughByteVerbatim hands both contract receipt
// fixtures through the facade and requires the exact bytes back, for the
// asynchronous submit (202) and the synchronous read (200).
func TestCompetitionReceiptsPassThroughByteVerbatim(t *testing.T) {
	for _, fixture := range []string{"operation.receipt-waiting.json", "operation.receipt-denied.json"} {
		t.Run(fixture, func(t *testing.T) {
			receipt := competitionFixture(t, fixture)
			service := &fakeCompetitionService{raw: receipt}
			router := newCompetitionRouter(service, competitionTokens(grant("tok", "cup", "control")))

			service.status = http.StatusAccepted
			submit := competitionRequest(router, http.MethodPost, "/api/competition/rooms/res_1/operations",
				`{"operationId":"op_submit","generation":"gen_1","grantVersion":2,"expectedRevision":13,"type":"start_match","args":{"kickoff":"now"}}`, "Bearer tok")
			if submit.Code != http.StatusAccepted {
				t.Fatalf("submit status = %d (%s)", submit.Code, submit.Body.String())
			}
			if submit.Body.String() != string(receipt) {
				t.Fatalf("submit receipt was re-encoded\n--- got ---\n%s\n--- want ---\n%s", submit.Body.String(), receipt)
			}
			if service.principals[0] != "cup" || service.ids[0] != "res_1" {
				t.Fatalf("submit routing = %v %v", service.principals, service.ids)
			}
			if string(service.bodies[0]) != `{"operationId":"op_submit","generation":"gen_1","grantVersion":2,"expectedRevision":13,"type":"start_match","args":{"kickoff":"now"}}` {
				t.Fatalf("operation body was not forwarded verbatim: %s", service.bodies[0])
			}

			service.status = http.StatusOK
			read := competitionRequest(router, http.MethodGet, "/api/competition/rooms/res_1/operations/op%20submit", "", "Bearer tok")
			if read.Code != http.StatusOK || read.Body.String() != string(receipt) {
				t.Fatalf("read receipt = %d %s", read.Code, read.Body.String())
			}
			if len(service.opIDs) != 1 || service.opIDs[0] != "op submit" {
				t.Fatalf("operationId = %q (escaped path segment was not decoded)", service.opIDs)
			}
		})
	}
}

// TestCompetitionPresenceLifecycle checks the lease renewal body the facade
// builds, the 204 delete shape and the bearer principal isolation.
func TestCompetitionPresenceLifecycle(t *testing.T) {
	service := &fakeCompetitionService{raw: []byte("{\"renewsUntil\":\"2026-12-16T10:00:00Z\"}\n"), status: http.StatusOK}
	router := newCompetitionRouter(service, competitionTokens(
		grant("renew-tok", "cup-renew", "renew"),
		grant("control-tok", "cup-control", "control"),
	))

	recorder := competitionRequest(router, http.MethodPost, "/api/competition/rooms/res_1/renew",
		`{"grantVersion":4,"leaseSeconds":900}`, "Bearer renew-tok")
	if recorder.Code != http.StatusOK || strings.TrimSpace(recorder.Body.String()) != `{"renewsUntil":"2026-12-16T10:00:00Z"}` {
		t.Fatalf("renew = %d %s", recorder.Code, recorder.Body.String())
	}
	forwarded, err := json.Marshal(service.renews[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(forwarded) != `{"grantVersion":4,"leaseSeconds":900}` {
		t.Fatalf("renew body = %s", forwarded)
	}
	if service.principals[0] != "cup-renew" {
		t.Fatalf("principal = %q", service.principals[0])
	}

	competitionRequest(router, http.MethodPost, "/api/competition/rooms/res_2/renew", `{"grantVersion":2}`, "Bearer renew-tok")
	forwarded, err = json.Marshal(service.renews[1])
	if err != nil {
		t.Fatal(err)
	}
	if string(forwarded) != `{"grantVersion":2}` {
		t.Fatalf("renew body without a lease = %s, want no leaseSeconds key", forwarded)
	}
	assertErrorEnvelope(t,
		competitionRequest(router, http.MethodPost, "/api/competition/rooms/res_2/renew", `{"leaseSeconds":60}`, "Bearer renew-tok"),
		http.StatusBadRequest, codeInvalidJSONBody)

	service.raw, service.status, service.err = nil, http.StatusNoContent, nil
	deleted := competitionRequest(router, http.MethodDelete, "/api/competition/rooms/res_1", "", "Bearer control-tok")
	if deleted.Code != http.StatusNoContent || deleted.Body.Len() != 0 {
		t.Fatalf("delete = %d %q", deleted.Code, deleted.Body.String())
	}
	if service.ids[len(service.ids)-1] != "res_1" || service.principals[len(service.principals)-1] != "cup-control" {
		t.Fatalf("delete routing = %v %v", service.principals, service.ids)
	}

	// Ownership is decided with the bearer principal, never a caller-supplied id.
	service.err = backend.ErrCompetitionDenied
	assertErrorEnvelope(t,
		competitionRequest(router, http.MethodGet, "/api/competition/rooms/res_1", "", "Bearer control-tok"),
		http.StatusForbidden, codeCascadeCompetitionDenied)
	if service.principals[len(service.principals)-1] != "cup-control" {
		t.Fatalf("ownership check used %q", service.principals[len(service.principals)-1])
	}
}

// TestCompetitionGetWithoutManagerBodyKeepsSuccessShape confirms an empty
// manager body still yields the facade's success document instead of an empty
// 200, and that an oversized body is refused before it is parsed.
func TestCompetitionGetWithoutManagerBodyKeepsSuccessShape(t *testing.T) {
	service := &fakeCompetitionService{status: http.StatusOK}
	router := newCompetitionRouter(service, competitionTokens(grant("tok", "cup", "control")))
	recorder := competitionRequest(router, http.MethodGet, "/api/competition/rooms/res_1", "", "Bearer tok")
	if recorder.Code != http.StatusOK || strings.TrimSpace(recorder.Body.String()) != `{"success":true}` {
		t.Fatalf("empty manager body = %d %s", recorder.Code, recorder.Body.String())
	}

	oversized := `{"operationId":"op1","generation":"gen","grantVersion":1,"type":"start","args":{"blob":"` +
		strings.Repeat("x", competitionBodyLimit) + `"}}`
	assertErrorEnvelope(t,
		competitionRequest(router, http.MethodPost, "/api/competition/rooms/res_1/operations", oversized, "Bearer tok"),
		http.StatusBadRequest, codeInvalidJSONBody)

	assertErrorEnvelope(t,
		competitionRequest(router, http.MethodPost, "/api/competition/rooms/res_1/operations", ``, "Bearer tok"),
		http.StatusBadRequest, codeInvalidJSONBody)
	assertErrorEnvelope(t,
		competitionRequest(router, http.MethodPost, "/api/competition/rooms/res_1/operations", `[1,2]`, "Bearer tok"),
		http.StatusBadRequest, codeInvalidJSONBody)
}

// TestCompetitionRoutesAbsentWithoutSurface proves the control plane is not
// mounted at all when no competition service is wired, and that mounting with
// an empty token table yields 401 instead of a misleading 404.
func TestCompetitionRoutesAbsentWithoutSurface(t *testing.T) {
	gin.SetMode(gin.TestMode)
	plain := ProxyRouter(&fakeProxyService{ready: true}, nil, nil)
	assertErrorEnvelope(t,
		doRequest(plain, http.MethodPost, "/api/competition/rooms", `{"requestId":"r1"}`),
		http.StatusNotFound, codeRouteNotFound)

	denying := newCompetitionRouter(&fakeCompetitionService{}, nil)
	assertErrorEnvelope(t,
		competitionRequest(denying, http.MethodGet, "/api/competition/rooms/res_1", "", "Bearer whatever"),
		http.StatusUnauthorized, codeCascadeCompetitionDenied)
}
