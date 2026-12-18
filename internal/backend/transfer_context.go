package backend

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"cascade/internal/transfer"
)

func (c *Client) SupportsTournamentTransfer() bool { return c.tournamentTransfer.Load() }

func (c *Client) DeliverTournamentTransfer(ctx context.Context, sessionID, playerID, room string, createdAt, expiresAt time.Time, params transfer.Tournament) error {
	body := map[string]any{
		"playerId": playerID, "roomCode": room, "roomCreatedAt": createdAt, "expiresAt": expiresAt,
		"fixture": params.Fixture, "team": params.Team,
	}
	return c.do(ctx, http.MethodPost, "/sessions/"+url.PathEscape(sessionID)+"/transfer-context", body, nil, false)
}
