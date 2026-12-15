package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cascade/internal/backend"
	"cascade/internal/config"
)

type fakeFailure struct {
	status  int
	code    string
	message string
}

// fakeCompetitionManager stands in for the Avalon manager's hosted-room control
// plane: it stores reservations by id, replays scripted states and receipts, and
// answers with the manager's UPPER_SNAKE contract codes.
type fakeCompetitionManager struct {
	server *httptest.Server
	client *backend.Client

	mu              sync.Mutex
	createdBodies   []map[string]any
	operationBodies []json.RawMessage
	renewBodies     []map[string]any
	docs            map[string]map[string]any
	receipts        map[string]json.RawMessage
	getCounts       map[string]int
	closeCount      int
	nextID          string
	docState        string
	startStates     []string
	createFailure   *fakeFailure
	closeFailure    *fakeFailure
	operationStatus int
	operationReply  json.RawMessage
	operationErr    *fakeFailure
	renewReply      json.RawMessage
	renewErr        *fakeFailure
}

func newFakeCompetitionManager(t *testing.T) *fakeCompetitionManager {
	t.Helper()
	manager := &fakeCompetitionManager{
		docs:      map[string]map[string]any{},
		receipts:  map[string]json.RawMessage{},
		getCounts: map[string]int{},
	}
	manager.server = httptest.NewServer(http.HandlerFunc(manager.serve))
	t.Cleanup(manager.server.Close)
	client, err := backend.NewClient(config.BackendConfig{ID: "manager", ControlURL: manager.server.URL, GameAddress: "127.0.0.1:1234", TrustMode: "ip"}, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	manager.client = client
	return manager
}

func (m *fakeCompetitionManager) service() *Server {
	return &Server{competition: newCompetitionService(func() (*backend.Client, error) { return m.client, nil }, log.New(io.Discard, "", 0))}
}

func (m *fakeCompetitionManager) fail(w http.ResponseWriter, failure *fakeFailure) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(failure.status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": failure.code, "message": failure.message})
}

func (m *fakeCompetitionManager) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rest := strings.TrimPrefix(r.URL.Path, "/v1/hosted-rooms")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if parts[0] == "" && !(r.Method == http.MethodPost && len(parts) == 1) {
		m.fail(w, &fakeFailure{status: http.StatusNotFound, code: "RESERVATION_NOT_FOUND", message: "no such route"})
		return
	}
	switch {
	case len(parts) == 1 && parts[0] == "" && r.Method == http.MethodPost:
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			m.fail(w, &fakeFailure{status: http.StatusBadRequest, code: "INVALID_OPERATION", message: err.Error()})
			return
		}
		m.createdBodies = append(m.createdBodies, body)
		if m.createFailure != nil {
			m.fail(w, m.createFailure)
			return
		}
		id := m.nextID
		if id == "" {
			id = fmt.Sprintf("res_%03d", len(m.createdBodies))
		}
		if _, exists := m.docs[id]; !exists {
			state := m.docState
			if state == "" {
				state = "ready"
			}
			m.docs[id] = competitionDoc(id, state, stringField(body, "creatorId"), body)
		}
		writeJSON(w, http.StatusCreated, m.docs[id])
	case len(parts) == 1 && r.Method == http.MethodGet:
		id := parts[0]
		doc, exists := m.docs[id]
		if !exists {
			m.fail(w, &fakeFailure{status: http.StatusNotFound, code: "RESERVATION_NOT_FOUND", message: "reservation " + id + " is unknown"})
			return
		}
		m.getCounts[id]++
		if index := m.getCounts[id] - 1; index < len(m.startStates) {
			copied := map[string]any{}
			for key, value := range doc {
				copied[key] = value
			}
			copied["state"] = m.startStates[index]
			writeJSON(w, http.StatusOK, copied)
			return
		}
		writeJSON(w, http.StatusOK, doc)
	case len(parts) == 1 && r.Method == http.MethodDelete:
		if _, exists := m.docs[parts[0]]; !exists {
			m.fail(w, &fakeFailure{status: http.StatusNotFound, code: "RESERVATION_NOT_FOUND", message: "reservation is unknown"})
			return
		}
		m.closeCount++
		if m.closeFailure != nil {
			m.fail(w, m.closeFailure)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 2 && parts[1] == "operations" && r.Method == http.MethodPost:
		raw, _ := io.ReadAll(r.Body)
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(raw, &probe); err != nil {
			m.fail(w, &fakeFailure{status: http.StatusBadRequest, code: "INVALID_OPERATION", message: "operation body is not a JSON object"})
			return
		}
		if _, exists := m.docs[parts[0]]; !exists {
			m.fail(w, &fakeFailure{status: http.StatusNotFound, code: "RESERVATION_NOT_FOUND", message: "reservation is unknown"})
			return
		}
		m.operationBodies = append(m.operationBodies, json.RawMessage(raw))
		if m.operationErr != nil {
			m.fail(w, m.operationErr)
			return
		}
		reply := m.operationReply
		if len(reply) == 0 {
			reply = json.RawMessage(`{"operationId":"op_1","status":"waiting"}`)
		}
		status := m.operationStatus
		if status == 0 {
			status = http.StatusAccepted
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(reply)
	case len(parts) == 3 && parts[1] == "operations" && r.Method == http.MethodGet:
		if _, exists := m.docs[parts[0]]; !exists {
			m.fail(w, &fakeFailure{status: http.StatusNotFound, code: "RESERVATION_NOT_FOUND", message: "reservation is unknown"})
			return
		}
		key := parts[0] + "/" + parts[2]
		receipt, exists := m.receipts[key]
		if !exists {
			m.fail(w, &fakeFailure{status: http.StatusNotFound, code: "OPERATION_NOT_FOUND", message: "operation " + parts[2] + " is unknown"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(receipt)
	case len(parts) == 2 && parts[1] == "renew" && r.Method == http.MethodPost:
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		m.renewBodies = append(m.renewBodies, body)
		if _, exists := m.docs[parts[0]]; !exists {
			m.fail(w, &fakeFailure{status: http.StatusNotFound, code: "RESERVATION_NOT_FOUND", message: "reservation is unknown"})
			return
		}
		if m.renewErr != nil {
			m.fail(w, m.renewErr)
			return
		}
		reply := m.renewReply
		if len(reply) == 0 {
			reply = json.RawMessage(`{"renewsUntil":"2026-12-16T10:15:00Z","grantVersion":2}`)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(reply)
	default:
		m.fail(w, &fakeFailure{status: http.StatusNotFound, code: "RESERVATION_NOT_FOUND", message: "no such route"})
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func stringField(body map[string]any, key string) string {
	value, _ := body[key].(string)
	return value
}

// competitionDoc is the manager-side reservation document for a fixture-bound
// service room. It deliberately carries a game address and control URL so the
// projection can be proven to drop them.
func competitionDoc(id, state, creator string, createBody map[string]any) map[string]any {
	doc := map[string]any{
		"id":           id,
		"state":        state,
		"creatorId":    creator,
		"hostKind":     "service",
		"generation":   "gen_01JZQ9K7W3T5V8XN2B4CFGHJKM",
		"revision":     0,
		"grantVersion": 1,
		"expiresAt":    "2026-12-16T09:15:00Z",
		"room": map[string]any{
			"backendId":   "child-1",
			"roomCode":    "K7QX2M",
			"gameAddress": "10.0.0.1:7777",
			"controlUrl":  "http://127.0.0.1:9911",
			"createdAt":   "2026-12-16T08:45:00Z",
		},
	}
	if createBody == nil {
		doc["competition"] = map[string]any{
			"fixtureId":      "fx_autumn_cup_r16_m03",
			"rosterRevision": 2,
			"policyVersion":  "autumn-cup-policy-v3",
			"participants": []any{
				map[string]any{"participantRef": "ha:10001", "team": 0, "joined": true},
				map[string]any{"participantRef": "ha:10042", "team": 0, "joined": true},
				map[string]any{"participantRef": "ha:10107", "team": 1, "joined": true},
				map[string]any{"participantRef": "bot:ai-kira", "team": 1, "joined": true},
			},
		}
		return doc
	}
	competition, _ := createBody["competition"].(map[string]any)
	participants, _ := competition["participants"].([]any)
	states := make([]any, 0, len(participants))
	for _, entry := range participants {
		participant, _ := entry.(map[string]any)
		state := map[string]any{"participantRef": participant["participantRef"], "team": participant["team"], "joined": true}
		if seat, ok := participant["seat"]; ok {
			state["seat"] = seat
		}
		states = append(states, state)
	}
	doc["competition"] = map[string]any{
		"fixtureId":      competition["fixtureId"],
		"rosterRevision": competition["rosterRevision"],
		"policyVersion":  competition["policyVersion"],
		"participants":   states,
	}
	return doc
}

func competitionSpec() backend.CompetitionSpec {
	accounts := []string{"10001", "10042", "10107"}
	return backend.CompetitionSpec{
		FixtureID:      "fx_autumn_cup_r16_m03",
		RosterRevision: 2,
		PolicyVersion:  "autumn-cup-policy-v3",
		MaxPlayers:     4,
		Participants: []backend.CompetitionParticipant{
			{ParticipantRef: "ha:10001", Name: "-lnb-", AccountRef: &accounts[0], Team: 0},
			{ParticipantRef: "ha:10042", Name: "Mirror", AccountRef: &accounts[1], Team: 0},
			{ParticipantRef: "ha:10107", Name: "Kestrel", AccountRef: &accounts[2], Team: 1},
			{ParticipantRef: "bot:ai-kira", Name: "AI Kira", Team: 1, Bot: true},
		},
	}
}

// contractFixture resolves an MC-Contract fixture file. The contract checkout is
// a sibling of this repository (and is not vendored), so a machine without it
// skips rather than fails, mirroring internal/backend/contract_test.go.
func contractFixture(t *testing.T, name string) []byte {
	t.Helper()
	candidates := []string{
		filepath.Join("..", "..", "MC-Contract", "docs", "api", "fixtures", "first-release-competition", "cascade-control", name),
		filepath.Join("..", "..", "..", "MC-Contract", "docs", "api", "fixtures", "first-release-competition", "cascade-control", name),
	}
	if root := strings.TrimSpace(os.Getenv("HA_CONTRACT_DIR")); root != "" {
		candidates = append([]string{filepath.Join(root, "docs", "api", "fixtures", "first-release-competition", "cascade-control", name)}, candidates...)
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, "Desktop", "HA", "MC-Contract", "docs", "api", "fixtures", "first-release-competition", "cascade-control", name))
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

func TestCompetitionProjectionMatchesContractFixture(t *testing.T) {
	manager := newFakeCompetitionManager(t)
	manager.nextID = "res_01HZXA2P7QMN3XK9TJYVWZB4CD"
	raw, status, err := manager.service().competition.reserve(context.Background(), "autumn-cup", "fx_autumn_cup_r16_m03@2", competitionSpec())
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	fixture := contractFixture(t, "create-room.response.json")
	if string(raw) != string(fixture) {
		t.Fatalf("projection is not the contract fixture\n--- got ---\n%s\n--- want ---\n%s", raw, fixture)
	}
	for _, leak := range []string{"controlUrl", "gameAddress", "backendId", "10.0.0.1:7777", "127.0.0.1:9911", "accountRef", "token"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("projection leaked %q: %s", leak, raw)
		}
	}
	body, _ := json.Marshal(manager.createdBodies[0])
	var wire struct {
		HostKind string `json:"hostKind"`
		Request  string `json:"requestId"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.HostKind != "service" || wire.Request != "fx_autumn_cup_r16_m03@2" {
		t.Fatalf("manager create body = %s", body)
	}
}

func TestCompetitionSeatsAndCountersSurviveProjection(t *testing.T) {
	manager := newFakeCompetitionManager(t)
	doc := competitionDoc("res_seat", "ready", "autumn-cup", nil)
	doc["revision"] = 13
	doc["grantVersion"] = 4
	doc["expiresAt"] = "2026-12-16T10:00:00Z"
	doc["competition"].(map[string]any)["participants"] = []any{
		map[string]any{"participantRef": "ha:10001", "team": 0, "seat": 0, "joined": false},
		map[string]any{"participantRef": "ha:10042", "team": 1, "joined": true},
	}
	manager.mu.Lock()
	manager.docs["res_seat"] = doc
	manager.mu.Unlock()

	raw, status, err := manager.service().competition.read(context.Background(), "autumn-cup", "res_seat")
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	body := string(raw)
	for _, want := range []string{`"seat": 0`, `"joined": false`, `"joined": true`, `"revision": 13`, `"grantVersion": 4`, `"reservationId": "res_seat"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("projection dropped %s:\n%s", want, body)
		}
	}
	// A seat the fixture never assigned stays absent instead of becoming null.
	if strings.Contains(body, `"seat": null`) || strings.Count(body, `"seat"`) != 1 {
		t.Fatalf("projection invented a seat value:\n%s", body)
	}
}

func TestCompetitionReserveIsIdempotentPerPrincipal(t *testing.T) {
	manager := newFakeCompetitionManager(t)
	service := manager.service().competition
	ctx := context.Background()
	spec := competitionSpec()

	first, _, err := service.reserve(ctx, "autumn-cup", "req-1", spec)
	if err != nil {
		t.Fatal(err)
	}
	second, status, err := service.reserve(ctx, "autumn-cup", "req-1", spec)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	manager.mu.Lock()
	creates := len(manager.createdBodies)
	gets := manager.getCounts["res_001"]
	manager.mu.Unlock()
	if creates != 1 {
		t.Fatalf("manager saw %d creates, want 1 (retry must not build a second room)", creates)
	}
	if status != http.StatusOK || string(second) != string(first) {
		t.Fatalf("retry returned %d %s", status, second)
	}
	if gets < 2 {
		t.Fatalf("retry must re-read the reservation, got %d reads", gets)
	}

	conflict := spec
	conflict.RosterRevision = 3
	if _, _, err := service.reserve(ctx, "autumn-cup", "req-1", conflict); !errors.Is(err, backend.ErrCompetitionRequestConflict) {
		t.Fatalf("same requestId with another roster revision returned %v, want ErrCompetitionRequestConflict", err)
	}
	// A different principal may use the same requestId: keys are scoped.
	if _, _, err := service.reserve(ctx, "spring-cup", "req-1", spec); err != nil {
		t.Fatalf("other principal with the same requestId: %v", err)
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if len(manager.createdBodies) != 2 {
		t.Fatalf("manager saw %d creates, want 2 (principals are isolated)", len(manager.createdBodies))
	}
}

func TestCompetitionReserveWaitsForReady(t *testing.T) {
	manager := newFakeCompetitionManager(t)
	manager.startStates = []string{"starting", "starting", "ready"}
	service := manager.service()
	service.competition.startup = time.Second
	service.competition.poll = 5 * time.Millisecond
	raw, _, err := service.competition.reserve(context.Background(), "autumn-cup", "req-slow", competitionSpec())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"state": "ready"`) {
		t.Fatalf("reservation never left starting: %s", raw)
	}

	// The bounded window answers with the current state instead of hanging.
	fast := newFakeCompetitionManager(t)
	fast.docState = "starting"
	service = fast.service()
	service.competition.startup = 60 * time.Millisecond
	service.competition.poll = 5 * time.Millisecond
	raw, status, err := service.competition.reserve(context.Background(), "autumn-cup", "req-stall", competitionSpec())
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || !strings.Contains(string(raw), `"state": "starting"`) {
		t.Fatalf("stalled reservation returned %d %s", status, raw)
	}
	fast.mu.Lock()
	reads := fast.getCounts["res_001"]
	fast.mu.Unlock()
	if reads < 2 || reads > 40 {
		t.Fatalf("polling read the reservation %d times, want a bounded number", reads)
	}
}

func TestCompetitionOwnershipAndPresence(t *testing.T) {
	manager := newFakeCompetitionManager(t)
	service := manager.service().competition
	ctx := context.Background()
	if _, _, err := service.reserve(ctx, "autumn-cup", "req-own", competitionSpec()); err != nil {
		t.Fatal(err)
	}
	// Another principal cannot read, drive, renew or close the room, and the
	// refusal is the same shape as an unauthorized caller.
	for name, call := range map[string]func() ([]byte, int, error){
		"read":  func() ([]byte, int, error) { return service.read(ctx, "spring-cup", "res_001") },
		"close": func() ([]byte, int, error) { return service.close(ctx, "spring-cup", "res_001") },
		"renew": func() ([]byte, int, error) {
			return service.renew(ctx, "spring-cup", "res_001", map[string]int{"grantVersion": 1})
		},
		"operation": func() ([]byte, int, error) {
			return service.operation(ctx, "spring-cup", "res_001", json.RawMessage(`{"operationId":"op-1","generation":"gen_01JZQ9K7W3T5V8XN2B4CFGHJKM","grantVersion":1,"expectedRevision":0,"type":"room.operation.start"}`))
		},
	} {
		if _, _, err := call(); !errors.Is(err, backend.ErrCompetitionDenied) {
			t.Fatalf("%s by another principal returned %v, want ErrCompetitionDenied", name, err)
		}
	}
	// An unknown reservation keeps the manager's not-found rather than pretending
	// it belongs to somebody else, so the two cases stay distinguishable only to
	// the principal that is allowed to see either.
	if _, _, err := service.read(ctx, "autumn-cup", "res_missing"); err == nil {
		t.Fatal("unknown reservation returned no error")
	} else {
		var apiErr *backend.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound || apiErr.Code != "RESERVATION_NOT_FOUND" {
			t.Fatalf("unknown reservation returned %v, want a 404 RESERVATION_NOT_FOUND from the manager", err)
		}
		if errors.Is(err, backend.ErrCompetitionDenied) {
			t.Fatal("a missing reservation must not surface as a denial")
		}
	}
	manager.mu.Lock()
	closes := manager.closeCount
	manager.mu.Unlock()
	if closes != 0 {
		t.Fatalf("a foreign principal closed the room %d times", closes)
	}
}

func TestCompetitionCloseIsTerminalAndIdempotent(t *testing.T) {
	manager := newFakeCompetitionManager(t)
	service := manager.service().competition
	ctx := context.Background()
	if _, _, err := service.reserve(ctx, "autumn-cup", "req-close", competitionSpec()); err != nil {
		t.Fatal(err)
	}
	// The room is reclaimed between the ownership read and the close.
	manager.mu.Lock()
	manager.closeFailure = &fakeFailure{status: http.StatusNotFound, code: "RESERVATION_NOT_FOUND", message: "already reclaimed"}
	manager.mu.Unlock()
	raw, status, err := service.close(ctx, "autumn-cup", "res_001")
	if err != nil {
		t.Fatalf("close returned %v, want 204 for an already absent room", err)
	}
	if status != http.StatusNoContent || len(raw) != 0 {
		t.Fatalf("close returned %d with body %q", status, raw)
	}
}

func TestCompetitionOperationEnvelope(t *testing.T) {
	manager := newFakeCompetitionManager(t)
	service := manager.service().competition
	ctx := context.Background()
	if _, _, err := service.reserve(ctx, "autumn-cup", "req-op", competitionSpec()); err != nil {
		t.Fatal(err)
	}
	receipt := json.RawMessage(contractFixture(t, "operation.receipt-waiting.json"))
	manager.mu.Lock()
	manager.operationReply = receipt
	manager.operationStatus = http.StatusAccepted
	manager.mu.Unlock()

	for _, malformed := range []string{
		`{"generation":"g","grantVersion":1,"expectedRevision":0,"type":"room.operation.start"}`,
		`{"operationId":"op-1","grantVersion":1,"expectedRevision":0,"type":"room.operation.start"}`,
		`{"operationId":"op-1","generation":"g","expectedRevision":0,"type":"room.operation.start"}`,
		`{"operationId":"op-1","generation":"g","grantVersion":0,"expectedRevision":0,"type":"room.operation.start"}`,
		`{"operationId":"op-1","generation":"g","grantVersion":1,"type":"room.operation.start"}`,
		`{"operationId":"op-1","generation":"g","grantVersion":1,"expectedRevision":-1,"type":"room.operation.start"}`,
		`{"operationId":"op-1","generation":"g","grantVersion":1,"expectedRevision":0}`,
		`{"operationId":"op-1","generation":"g","grantVersion":1,"expectedRevision":0,"type":"room.operation.start","args":{`,
	} {
		if _, _, err := service.operation(ctx, "autumn-cup", "res_001", json.RawMessage(malformed)); !errors.Is(err, backend.ErrCompetitionBadOperation) {
			t.Fatalf("operation %s returned %v, want ErrCompetitionBadOperation", malformed, err)
		}
	}
	manager.mu.Lock()
	attempts := len(manager.operationBodies)
	manager.mu.Unlock()
	if attempts != 0 {
		t.Fatalf("malformed envelopes reached the manager %d times", attempts)
	}

	signed := json.RawMessage(`{"operationId":"op_01HZXA3Q7WE0start0001","generation":"gen_01JZQ9K7W3T5V8XN2B4CFGHJKM","grantVersion":1,"expectedRevision":0,"type":"room.operation.start","args":{"reason":"quorum"}}`)
	raw, status, err := service.operation(ctx, "autumn-cup", "res_001", signed)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusAccepted || strings.TrimSpace(string(raw)) != strings.TrimSpace(string(receipt)) {
		t.Fatalf("operation returned %d %s, want the manager receipt verbatim", status, raw)
	}
	manager.mu.Lock()
	forwarded := manager.operationBodies[0]
	manager.mu.Unlock()
	if string(forwarded) != string(signed) {
		t.Fatalf("manager saw %s, want the request verbatim %s", forwarded, signed)
	}
}

func TestCompetitionReceiptAndRenewPassThrough(t *testing.T) {
	manager := newFakeCompetitionManager(t)
	service := manager.service().competition
	ctx := context.Background()
	if _, _, err := service.reserve(ctx, "autumn-cup", "req-receipt", competitionSpec()); err != nil {
		t.Fatal(err)
	}
	waiting := json.RawMessage(contractFixture(t, "operation.receipt-waiting.json"))
	denied := json.RawMessage(contractFixture(t, "operation.receipt-denied.json"))
	manager.mu.Lock()
	manager.receipts["res_001/op-waiting"] = waiting
	manager.receipts["res_001/op-denied"] = denied
	manager.mu.Unlock()

	for _, want := range []struct {
		operation string
		body      json.RawMessage
	}{
		{operation: "op-waiting", body: waiting},
		{operation: "op-denied", body: denied},
	} {
		raw, status, err := service.receipt(ctx, "autumn-cup", "res_001", want.operation)
		if err != nil {
			t.Fatal(err)
		}
		if status != http.StatusOK || strings.TrimSpace(string(raw)) != strings.TrimSpace(string(want.body)) {
			t.Fatalf("receipt %s returned %d %s", want.operation, status, raw)
		}
	}
	if _, _, err := service.receipt(ctx, "autumn-cup", "res_001", "op-unknown"); err == nil {
		t.Fatal("unknown operation returned no error")
	} else {
		var apiErr *backend.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
			t.Fatalf("unknown operation returned %v", err)
		}
	}

	raw, status, err := service.renew(ctx, "autumn-cup", "res_001", map[string]int{"grantVersion": 1, "leaseSeconds": 600})
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || !strings.Contains(string(raw), "renewsUntil") {
		t.Fatalf("renew returned %d %s", status, raw)
	}
	manager.mu.Lock()
	renew := manager.renewBodies[0]
	manager.mu.Unlock()
	if renew["grantVersion"].(float64) != 1 || renew["leaseSeconds"].(float64) != 600 {
		t.Fatalf("manager saw renew body %v", renew)
	}
}

func TestCompetitionBackendFailuresKeepContractCodes(t *testing.T) {
	manager := newFakeCompetitionManager(t)
	manager.createFailure = &fakeFailure{status: http.StatusServiceUnavailable, code: "CAPACITY_UNAVAILABLE", message: "no child backend can host 4 seats right now"}
	service := manager.service().competition
	if _, _, err := service.reserve(context.Background(), "autumn-cup", "req-full", competitionSpec()); err == nil {
		t.Fatal("capacity exhaustion returned no error")
	} else {
		var apiErr *backend.APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "CAPACITY_UNAVAILABLE" || apiErr.Status != http.StatusServiceUnavailable {
			t.Fatalf("capacity failure surfaced as %v", err)
		}
	}
	// A refused create still pins the requestId to that body.
	stale := competitionSpec()
	stale.RosterRevision = 9
	if _, _, err := service.reserve(context.Background(), "autumn-cup", "req-full", stale); !errors.Is(err, backend.ErrCompetitionRequestConflict) {
		t.Fatalf("reusing a refused requestId with another roster returned %v", err)
	}

	manager.mu.Lock()
	manager.createFailure = nil
	manager.nextID = "res_stale"
	manager.docs["res_stale"] = competitionDoc("res_stale", "ready", "autumn-cup", nil)
	manager.operationErr = &fakeFailure{status: http.StatusConflict, code: "REVISION_STALE", message: "expected revision 13 is below current room revision 14"}
	manager.mu.Unlock()
	if _, _, err := service.operation(context.Background(), "autumn-cup", "res_stale", json.RawMessage(`{"operationId":"op-9","generation":"gen_01JZQ9K7W3T5V8XN2B4CFGHJKM","grantVersion":1,"expectedRevision":13,"type":"room.operation.start"}`)); err == nil {
		t.Fatal("stale revision returned no error")
	} else {
		var apiErr *backend.APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "REVISION_STALE" || apiErr.Message != "expected revision 13 is below current room revision 14" {
			t.Fatalf("stale revision surfaced as %v", err)
		}
	}
}

func TestCompetitionWithoutManagerFailsClosed(t *testing.T) {
	service := newCompetitionService(func() (*backend.Client, error) { return nil, errors.New("no backend configured") }, nil)
	if _, _, err := service.reserve(context.Background(), "autumn-cup", "req-x", competitionSpec()); err == nil {
		t.Fatal("reserve succeeded without a manager")
	}
	if _, _, err := service.read(context.Background(), "autumn-cup", "res_001"); err == nil {
		t.Fatal("read succeeded without a manager")
	}
	// A Server assembled without NewServer must not panic on a nil plane.
	if _, _, err := (&Server{}).GetCompetitionRoom(context.Background(), "autumn-cup", "res_001"); err == nil {
		t.Fatal("nil control plane reported no error")
	}
}
