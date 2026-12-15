package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"cascade/internal/backend"
)

const (
	// competitionStartupWait bounds how long a fresh reservation is polled for
	// starting -> ready before the facade answers with the state it has.
	competitionStartupWait = 5 * time.Second
	competitionPollEvery   = 250 * time.Millisecond
	// competitionKeyTTL is how long a (principal, requestId) pair remembers the
	// body it was first seen with. The table is in-process only, so after a
	// facade restart the manager's own requestId dedupe carries the guarantee.
	competitionKeyTTL = 24 * time.Hour
)

// competitionService implements the /api/competition control plane against the
// Avalon manager. Every method hands back a body that is already projected for
// the competition contract, so a game address, control URL or player join
// credential cannot reach a competition caller through any path the facade
// does not own.
type competitionService struct {
	logger  *log.Logger
	manager func() (*backend.Client, error)
	ttl     time.Duration
	startup time.Duration
	poll    time.Duration

	mu     sync.Mutex
	claims map[string]competitionClaim
}

type competitionClaim struct {
	digest        string
	reservationID string
	expiresAt     time.Time
}

func newCompetitionService(manager func() (*backend.Client, error), logger *log.Logger) *competitionService {
	return &competitionService{
		logger:  logger,
		manager: manager,
		ttl:     competitionKeyTTL,
		startup: competitionStartupWait,
		poll:    competitionPollEvery,
		claims:  map[string]competitionClaim{},
	}
}

// logf writes control-plane lifecycle lines. Never a token: bearer secrets stay
// out of every log the facade produces.
func (c *competitionService) logf(format string, args ...any) {
	if c.logger != nil {
		c.logger.Printf("competition "+format, args...)
	}
}

// managerClient resolves the manager exactly like the hosted lobby does: room
// reservations and their control plane live on the manager, not on the room's
// own backend, so no per-room client is built here.
func (c *competitionService) managerClient() (*backend.Client, error) {
	if c == nil || c.manager == nil {
		return nil, fmt.Errorf("competition control plane is not wired: %w", backend.ErrBackendDown)
	}
	client, err := c.manager()
	if err != nil {
		return nil, err
	}
	if client == nil {
		return nil, fmt.Errorf("no manager backend for competition control: %w", backend.ErrBackendDown)
	}
	return client, nil
}

// claimKey binds the idempotency key to the calling principal so two services
// that happen to pick the same requestId cannot share a reservation.
func competitionKey(principal, requestID string) string {
	return principal + "\x00" + requestID
}

func (c *competitionService) claim(key string) (competitionClaim, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	claim, found := c.claims[key]
	if !found {
		return competitionClaim{}, false
	}
	if !claim.expiresAt.After(time.Now()) {
		delete(c.claims, key)
		return competitionClaim{}, false
	}
	return claim, true
}

// remember records a claim and schedules its own removal, the same mechanism the
// hosted lobby uses for ticket expiry, so the table cannot grow with matches.
func (c *competitionService) remember(key, digest, reservationID string) {
	c.mu.Lock()
	c.claims[key] = competitionClaim{digest: digest, reservationID: reservationID, expiresAt: time.Now().Add(c.ttl)}
	c.mu.Unlock()
	time.AfterFunc(c.ttl, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if claim, found := c.claims[key]; found && claim.digest == digest && claim.reservationID == reservationID {
			delete(c.claims, key)
		}
	})
}

// competitionDigest canonicalizes a create request. encoding/json walks struct
// fields in declaration order, so the same roster always hashes identically no
// matter how the caller ordered or spaced its JSON keys.
func competitionDigest(principal, requestID string, spec backend.CompetitionSpec) (string, error) {
	canonical, err := json.Marshal(struct {
		Principal   string                  `json:"principal"`
		RequestID   string                  `json:"requestId"`
		Competition backend.CompetitionSpec `json:"competition"`
	}{Principal: principal, RequestID: requestID, Competition: spec})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// reserve answers POST /api/competition/rooms. A retry of the same requestId
// with the same body re-reads the existing reservation instead of asking for a
// second room; the same requestId with a different body is a conflict.
func (c *competitionService) reserve(ctx context.Context, principal, requestID string, spec backend.CompetitionSpec) ([]byte, int, error) {
	manager, err := c.managerClient()
	if err != nil {
		return nil, 0, err
	}
	digest, err := competitionDigest(principal, requestID, spec)
	if err != nil {
		return nil, 0, err
	}
	key := competitionKey(principal, requestID)
	claim, reused := c.claim(key)
	if reused && claim.digest != digest {
		return nil, 0, fmt.Errorf("%w: requestId %q was first used with another competition body", backend.ErrCompetitionRequestConflict, requestID)
	}
	reservationID := claim.reservationID
	if reservationID == "" {
		reservation, err := manager.ReserveCompetitionRoom(ctx, principal, requestID, spec)
		if err != nil {
			if !reused {
				// Even a refused create burns the requestId: the caller must not
				// be able to swap the roster under an id the manager has seen.
				c.remember(key, digest, "")
			}
			return nil, 0, err
		}
		if reservation.ID == "" {
			return nil, 0, fmt.Errorf("competition manager returned no reservation id: %w", backend.ErrBackendDown)
		}
		reservationID = reservation.ID
		c.remember(key, digest, reservationID)
		c.logf("principal %s reserved room %s (requestId %s)", principal, reservationID, requestID)
	}
	reservation, err := c.awaitReady(ctx, manager, reservationID)
	if err != nil {
		return nil, 0, err
	}
	raw, err := competitionReservationBytes(reservation)
	if err != nil {
		return nil, 0, err
	}
	return raw, http.StatusOK, nil
}

// awaitReady gives a starting room a bounded window to become ready. A
// reservation that is still starting when the window closes is reported as-is:
// the caller can retry the same requestId, and a failed state must stay visible
// rather than be rewritten into a facade error.
func (c *competitionService) awaitReady(ctx context.Context, manager *backend.Client, reservationID string) (backend.HostedReservation, error) {
	reservation, err := manager.HostedReservation(ctx, reservationID)
	if err != nil {
		return backend.HostedReservation{}, err
	}
	deadline := time.Now().Add(c.startup)
	for reservation.State == "starting" && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return reservation, nil
		case <-time.After(c.poll):
		}
		latest, err := manager.HostedReservation(ctx, reservationID)
		if err != nil {
			if ctx.Err() != nil {
				return reservation, nil
			}
			return backend.HostedReservation{}, err
		}
		reservation = latest
	}
	return reservation, nil
}

// authorize reads the reservation first so ownership is decided by the
// manager's own creatorId, never by facade-side memory. A reservation owned by
// another principal is refused with the same denial shape as an unauthorized
// caller, while a missing one keeps the manager's not-found mapping.
func (c *competitionService) authorize(ctx context.Context, principal, reservationID string) (*backend.Client, backend.HostedReservation, error) {
	manager, err := c.managerClient()
	if err != nil {
		return nil, backend.HostedReservation{}, err
	}
	reservation, err := manager.HostedReservation(ctx, reservationID)
	if err != nil {
		return nil, backend.HostedReservation{}, err
	}
	if reservation.CreatorID != principal {
		return nil, backend.HostedReservation{}, fmt.Errorf("%w: reservation %s belongs to another principal", backend.ErrCompetitionDenied, reservationID)
	}
	return manager, reservation, nil
}

func (c *competitionService) read(ctx context.Context, principal, reservationID string) ([]byte, int, error) {
	_, reservation, err := c.authorize(ctx, principal, reservationID)
	if err != nil {
		return nil, 0, err
	}
	raw, err := competitionReservationBytes(reservation)
	if err != nil {
		return nil, 0, err
	}
	return raw, http.StatusOK, nil
}

func (c *competitionService) close(ctx context.Context, principal, reservationID string) ([]byte, int, error) {
	manager, _, err := c.authorize(ctx, principal, reservationID)
	if err != nil {
		return nil, 0, err
	}
	err = manager.CloseHostedRoom(ctx, reservationID)
	if err != nil {
		var apiErr *backend.APIError
		// A room reclaimed between the ownership read and the close already sits
		// in the state the caller asked for.
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			return nil, http.StatusNoContent, nil
		}
		return nil, 0, err
	}
	return nil, http.StatusNoContent, nil
}

func (c *competitionService) operation(ctx context.Context, principal, reservationID string, body json.RawMessage) ([]byte, int, error) {
	if err := validateCompetitionOperation(body); err != nil {
		return nil, 0, err
	}
	manager, _, err := c.authorize(ctx, principal, reservationID)
	if err != nil {
		return nil, 0, err
	}
	return manager.SubmitRoomOperation(ctx, reservationID, body)
}

func (c *competitionService) receipt(ctx context.Context, principal, reservationID, operationID string) ([]byte, int, error) {
	manager, _, err := c.authorize(ctx, principal, reservationID)
	if err != nil {
		return nil, 0, err
	}
	if operationID == "" {
		return nil, 0, fmt.Errorf("%w: operationId is required", backend.ErrCompetitionBadOperation)
	}
	return manager.RoomOperationReceipt(ctx, reservationID, operationID)
}

func (c *competitionService) renew(ctx context.Context, principal, reservationID string, body any) ([]byte, int, error) {
	manager, _, err := c.authorize(ctx, principal, reservationID)
	if err != nil {
		return nil, 0, err
	}
	return manager.RenewRoomPresence(ctx, reservationID, body)
}

// competitionOperationRequest is the control envelope every typed operation
// must carry. Args stays raw so the document the caller sent is forwarded
// byte-for-byte and host-side validation owns its contents.
type competitionOperationRequest struct {
	OperationID      string          `json:"operationId"`
	Generation       string          `json:"generation"`
	GrantVersion     int             `json:"grantVersion"`
	ExpectedRevision *int            `json:"expectedRevision"`
	Type             string          `json:"type"`
	Args             json.RawMessage `json:"args"`
}

// validateCompetitionOperation checks the envelope only. An operation whose
// grant counter is absent or negative cannot be attributed to a grant revision,
// so it is refused before the manager is consulted at all.
func validateCompetitionOperation(body json.RawMessage) error {
	var operation competitionOperationRequest
	if err := json.Unmarshal(body, &operation); err != nil {
		return fmt.Errorf("%w: %s", backend.ErrCompetitionBadOperation, err)
	}
	missing := []string{}
	if strings.TrimSpace(operation.OperationID) == "" {
		missing = append(missing, "operationId")
	}
	if strings.TrimSpace(operation.Generation) == "" {
		missing = append(missing, "generation")
	}
	if strings.TrimSpace(operation.Type) == "" {
		missing = append(missing, "type")
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s are required", backend.ErrCompetitionBadOperation, strings.Join(missing, ", "))
	}
	if operation.GrantVersion < 1 {
		return fmt.Errorf("%w: grantVersion must be at least 1", backend.ErrCompetitionBadOperation)
	}
	if operation.ExpectedRevision == nil {
		return fmt.Errorf("%w: expectedRevision is required", backend.ErrCompetitionBadOperation)
	}
	if *operation.ExpectedRevision < 0 {
		return fmt.Errorf("%w: expectedRevision must not be negative", backend.ErrCompetitionBadOperation)
	}
	if len(operation.Args) > 0 && !json.Valid(operation.Args) {
		return fmt.Errorf("%w: args is not valid JSON", backend.ErrCompetitionBadOperation)
	}
	return nil
}

type competitionParticipantView struct {
	ParticipantRef string `json:"participantRef"`
	Team           int    `json:"team"`
	Seat           *int   `json:"seat,omitempty"`
	Joined         bool   `json:"joined"`
}

// competitionReservationView is the CompetitionReservation projection: field
// order, presence and omission are pinned to the MC-Contract cascade-control
// fixtures, and it deliberately has no slot for an address, control URL or
// credential of any kind.
type competitionReservationView struct {
	ReservationID  string                       `json:"reservationId"`
	State          string                       `json:"state"`
	FixtureID      string                       `json:"fixtureId"`
	RosterRevision int                          `json:"rosterRevision"`
	PolicyVersion  string                       `json:"policyVersion"`
	Generation     string                       `json:"generation"`
	Revision       *int                         `json:"revision,omitempty"`
	GrantVersion   *int                         `json:"grantVersion,omitempty"`
	RoomCode       string                       `json:"roomCode,omitempty"`
	ExpiresAt      string                       `json:"expiresAt,omitempty"`
	Participants   []competitionParticipantView `json:"participants,omitempty"`
}

func projectCompetitionReservation(reservation backend.HostedReservation) competitionReservationView {
	view := competitionReservationView{
		ReservationID: reservation.ID,
		State:         reservation.State,
		Generation:    reservation.Generation,
		Revision:      reservation.Revision,
		GrantVersion:  reservation.GrantVersion,
		ExpiresAt:     reservation.ExpiresAt,
	}
	if reservation.Room != nil {
		view.RoomCode = reservation.Room.RoomCode
	}
	competition := reservation.Competition
	if competition == nil {
		return view
	}
	view.FixtureID = competition.FixtureID
	view.RosterRevision = competition.RosterRevision
	view.PolicyVersion = competition.PolicyVersion
	view.Participants = make([]competitionParticipantView, 0, len(competition.Participants))
	for _, participant := range competition.Participants {
		view.Participants = append(view.Participants, competitionParticipantView{
			ParticipantRef: participant.ParticipantRef,
			Team:           participant.Team,
			Seat:           participant.Seat,
			Joined:         participant.Joined,
		})
	}
	return view
}

func competitionReservationBytes(reservation backend.HostedReservation) ([]byte, error) {
	// The fixture-verified projection is reproduced byte-for-byte, including the
	// two-space indentation the cascade-control fixtures are written with.
	raw, err := json.MarshalIndent(projectCompetitionReservation(reservation), "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// competitionPlane resolves the control plane so a Server assembled without
// NewServer fails closed rather than panicking on a nil service.
func (s *Server) competitionPlane() (*competitionService, error) {
	if s == nil || s.competition == nil {
		return nil, fmt.Errorf("competition control plane is not configured: %w", backend.ErrBackendDown)
	}
	return s.competition, nil
}

// ReserveCompetitionRoom serves POST /api/competition/rooms.
func (s *Server) ReserveCompetitionRoom(ctx context.Context, principal, requestID string, spec backend.CompetitionSpec) ([]byte, int, error) {
	plane, err := s.competitionPlane()
	if err != nil {
		return nil, 0, err
	}
	return plane.reserve(ctx, principal, requestID, spec)
}

// GetCompetitionRoom serves GET /api/competition/rooms/{reservationId}.
func (s *Server) GetCompetitionRoom(ctx context.Context, principal, reservationID string) ([]byte, int, error) {
	plane, err := s.competitionPlane()
	if err != nil {
		return nil, 0, err
	}
	return plane.read(ctx, principal, reservationID)
}

// DeleteCompetitionRoom serves DELETE /api/competition/rooms/{reservationId}.
func (s *Server) DeleteCompetitionRoom(ctx context.Context, principal, reservationID string) ([]byte, int, error) {
	plane, err := s.competitionPlane()
	if err != nil {
		return nil, 0, err
	}
	return plane.close(ctx, principal, reservationID)
}

// SubmitCompetitionOperation serves POST /api/competition/rooms/{id}/operations.
func (s *Server) SubmitCompetitionOperation(ctx context.Context, principal, reservationID string, body json.RawMessage) ([]byte, int, error) {
	plane, err := s.competitionPlane()
	if err != nil {
		return nil, 0, err
	}
	return plane.operation(ctx, principal, reservationID, body)
}

// GetCompetitionOperation reads one operation receipt.
func (s *Server) GetCompetitionOperation(ctx context.Context, principal, reservationID, operationID string) ([]byte, int, error) {
	plane, err := s.competitionPlane()
	if err != nil {
		return nil, 0, err
	}
	return plane.receipt(ctx, principal, reservationID, operationID)
}

// RenewCompetitionRoom extends a service-presence lease.
func (s *Server) RenewCompetitionRoom(ctx context.Context, principal, reservationID string, body any) ([]byte, int, error) {
	plane, err := s.competitionPlane()
	if err != nil {
		return nil, 0, err
	}
	return plane.renew(ctx, principal, reservationID, body)
}
