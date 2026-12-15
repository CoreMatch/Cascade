package backend

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"cascade/internal/config"
)

type HostedReservation struct {
	ID    string      `json:"id"`
	State string      `json:"state"`
	Room  *HostedRoom `json:"room"`
}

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

func (c *Client) ReserveHostedRoom(ctx context.Context, creatorID, requestID string) (HostedReservation, error) {
	var reservation HostedReservation
	err := c.do(ctx, http.MethodPost, "/hosted-rooms", map[string]string{"creatorId": creatorID, "requestId": requestID}, &reservation, false)
	return reservation, err
}

func (c *Client) HostedReservation(ctx context.Context, id string) (HostedReservation, error) {
	var reservation HostedReservation
	err := c.do(ctx, http.MethodGet, hostedReservationPath(id), nil, &reservation, true)
	return reservation, err
}

func (c *Client) ActivateHostedRoom(ctx context.Context, id, creatorID string) error {
	return c.do(ctx, http.MethodPut, hostedReservationPath(id)+"/admission", map[string]string{"creatorId": creatorID}, nil, true)
}

func (c *Client) CloseHostedRoom(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, hostedReservationPath(id), nil, nil, true)
}

func hostedReservationPath(id string) string {
	return "/hosted-rooms/" + url.PathEscape(id)
}
