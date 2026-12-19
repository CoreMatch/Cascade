package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"cascade/internal/config"
)

type HostedReservation struct {
	NativeServerUUID string      `json:"nativeServerUUID,omitempty"`
	ID               string      `json:"id"`
	State            string      `json:"state"`
	Room             *HostedRoom `json:"room"`
	Listed           *bool       `json:"listed,omitempty"`

	// Competition fields (backend contract v1.11) describe a service-hosted
	// room pinned to a fixture. Every one of them is absent for player-hosted
	// reservations.
	CreatorID    string            `json:"creatorId,omitempty"`
	HostKind     string            `json:"hostKind,omitempty"`
	Generation   string            `json:"generation,omitempty"`
	Revision     *int              `json:"revision,omitempty"`
	GrantVersion *int              `json:"grantVersion,omitempty"`
	ExpiresAt    string            `json:"expiresAt,omitempty"`
	Competition  *CompetitionState `json:"competition,omitempty"`
}

// CompetitionParticipant is one frozen roster entry of a competition
// reservation. Seat is nil when the fixture leaves seating to the room.
type CompetitionParticipant struct {
	ParticipantRef string  `json:"participantRef"`
	Name           string  `json:"name,omitempty"`
	AccountRef     *string `json:"accountRef,omitempty"`
	Team           int     `json:"team"`
	Seat           *int    `json:"seat,omitempty"`
	Bot            bool    `json:"bot,omitempty"`
}

// CompetitionSpec is the fixture binding an authorized competition service
// pins to a hosted room (manager request body "competition").
type CompetitionSpec struct {
	FixtureID      string                   `json:"fixtureId"`
	RosterRevision int                      `json:"rosterRevision"`
	PolicyVersion  string                   `json:"policyVersion"`
	MaxPlayers     int                      `json:"maxPlayers,omitempty"`
	Participants   []CompetitionParticipant `json:"participants"`
}

// CompetitionState is the manager's echo of the frozen competition
// expectation, including per-participant join accounting.
type CompetitionState struct {
	FixtureID      string                        `json:"fixtureId"`
	RosterRevision int                           `json:"rosterRevision"`
	PolicyVersion  string                        `json:"policyVersion"`
	Participants   []CompetitionParticipantState `json:"participants"`
}

type CompetitionParticipantState struct {
	ParticipantRef string `json:"participantRef"`
	Team           int    `json:"team"`
	Seat           *int   `json:"seat,omitempty"`
	Joined         bool   `json:"joined"`
}

// Facade-level competition control-plane conditions. The manager reports its
// own UPPER_SNAKE contract codes (carried by *APIError and forwarded after
// translation), while these sentinels mark checks the proxy itself performs;
// internal/api maps both to the registered cascade_competition_* codes.
var (
	ErrCompetitionDenied          = errors.New("competition caller is not authorized for this reservation")
	ErrCompetitionRequestConflict = errors.New("competition idempotency key was reused with a different request body")
	ErrCompetitionBadOperation    = errors.New("competition operation is malformed")
)

type HostedRoom struct {
	BackendID   string    `json:"backendId"`
	RoomCode    string    `json:"roomCode"`
	GameAddress string    `json:"gameAddress"`
	ControlURL  string    `json:"controlUrl"`
	CreatedAt   time.Time `json:"createdAt"`
}

func NewHostedClient(room HostedRoom, commandCutover bool) (*Client, error) {
	client, err := NewClient(config.BackendConfig{ID: room.BackendID, ControlURL: room.ControlURL, GameAddress: room.GameAddress, TrustMode: "ip"}, "", "", "")
	if err == nil && commandCutover {
		client.commandCatalog = PlayerCatalogDigest
	}
	return client, err
}

func (c *Client) HostedCapacity(ctx context.Context) (int, error) {
	var capacity struct {
		Available int `json:"available"`
	}
	err := c.do(ctx, http.MethodGet, "/hosted-rooms", nil, &capacity, true)
	return capacity.Available, err
}

func (c *Client) SupportsHostedIdentityBinding() bool {
	return c.hostedIdentityBinding.Load()
}

func (c *Client) ReserveHostedRoom(ctx context.Context, creatorID, requestID, nativeServerUUID string) (HostedReservation, error) {
	var reservation HostedReservation
	body := map[string]any{"creatorId": creatorID, "requestId": requestID, "managedVisibility": true}
	if nativeServerUUID != "" {
		body["nativeServerUUID"] = nativeServerUUID
	}
	err := c.do(ctx, http.MethodPost, "/hosted-rooms", body, &reservation, true)
	return reservation, err
}

// ReserveCompetitionRoom asks the manager for an unlisted service-hosted room
// bound to a fixture, frozen roster revision and policy version. The manager
// deduplicates by requestId, so a retry of the same request never creates a
// second room for the same fixture.
func (c *Client) ReserveCompetitionRoom(ctx context.Context, creatorID, requestID string, competition CompetitionSpec) (HostedReservation, error) {
	var reservation HostedReservation
	body := map[string]any{
		"creatorId":   creatorID,
		"requestId":   requestID,
		"hostKind":    "service",
		"competition": competition,
	}
	err := c.do(ctx, http.MethodPost, "/hosted-rooms", body, &reservation, false)
	return reservation, err
}

// SubmitRoomOperation forwards one grant-bound typed operation verbatim and
// returns the raw receipt so its byte order survives the facade.
func (c *Client) SubmitRoomOperation(ctx context.Context, reservationID string, body json.RawMessage) ([]byte, int, error) {
	return c.rawRequest(ctx, http.MethodPost, hostedReservationPath(reservationID)+"/operations", body)
}

// RoomOperationReceipt reads one operation receipt (GET, so it is retried).
func (c *Client) RoomOperationReceipt(ctx context.Context, reservationID, operationID string) ([]byte, int, error) {
	return c.rawRequest(ctx, http.MethodGet, hostedReservationPath(reservationID)+"/operations/"+url.PathEscape(operationID), nil)
}

// RenewRoomPresence extends the service-presence lease of a competition room.
func (c *Client) RenewRoomPresence(ctx context.Context, reservationID string, body any) ([]byte, int, error) {
	return c.rawRequest(ctx, http.MethodPost, hostedReservationPath(reservationID)+"/renew", body)
}

func (c *Client) rawRequest(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	raw, status, err := c.Request(ctx, method, path, body)
	return raw, status, err
}

func (c *Client) HostedReservation(ctx context.Context, id string) (HostedReservation, error) {
	var reservation HostedReservation
	err := c.do(ctx, http.MethodGet, hostedReservationPath(id), nil, &reservation, true)
	return reservation, err
}

func (c *Client) ActivateHostedRoom(ctx context.Context, id, creatorID string) error {
	return c.do(ctx, http.MethodPut, hostedReservationPath(id)+"/admission", map[string]string{"creatorId": creatorID}, nil, true)
}

func (c *Client) SetHostedVisibility(ctx context.Context, id, creatorID string, createdAt time.Time, listed bool) error {
	body := map[string]any{"creatorId": creatorID, "roomCreatedAt": createdAt.UTC(), "listed": listed}
	return c.do(ctx, http.MethodPut, hostedReservationPath(id)+"/visibility", body, nil, true)
}

func (c *Client) CloseHostedRoom(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, hostedReservationPath(id), nil, nil, true)
}

func hostedReservationPath(id string) string {
	return "/hosted-rooms/" + url.PathEscape(id)
}
