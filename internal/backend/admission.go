package backend

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

type SessionAdmission struct {
	BackendID     string    `json:"backendId"`
	RoomCode      string    `json:"roomCode"`
	RoomCreatedAt time.Time `json:"roomCreatedAt"`
}

func (c *Client) SupportsAdmissionStatus() bool { return c.admissionStatus.Load() }

func (c *Client) SessionAdmission(ctx context.Context, sessionID string) (SessionAdmission, bool, error) {
	var admission SessionAdmission
	status, err := c.doStatus(ctx, http.MethodGet, "/sessions/"+url.PathEscape(sessionID)+"/admission", nil, &admission, true)
	return admission, status == http.StatusAccepted, err
}
