package backend

import (
	"context"
	"net/http"
	"net/url"
)

type LobbyListing struct {
	Code       string `json:"code"`
	Title      string `json:"title"`
	Players    int    `json:"players"`
	MaxPlayers int    `json:"maxPlayers"`
}

type LobbyStep struct {
	Event    string         `json:"event"`
	Prompt   int32          `json:"prompt,omitempty"`
	Input    string         `json:"input,omitempty"`
	Capacity string         `json:"capacity"`
	Rooms    []LobbyListing `json:"rooms"`
}

type LobbyAction struct {
	Action string `json:"action"`
	Prompt int32  `json:"prompt"`
	Text   string `json:"text"`
	Code   string `json:"code"`
}

func (c *Client) SupportsLobbyWorkflow() bool { return c.lobbyWorkflow.Load() }

// SupportsPlayerNavigation reports that the backend can resolve the player's
// navigation commands even when attached to an admitted room.
func (c *Client) SupportsPlayerNavigation() bool { return c.playerNavigation.Load() }

// InheritHostedPlayerNavigation carries the manager's negotiated capability to
// a child launched by that manager. The child comes from the same deployment;
// its one-shot readiness probe may precede the manager's rolling capability
// update. Without this, hosted room commands fall back to Cascade's legacy
// chooser.
func (c *Client) InheritHostedPlayerNavigation(manager *Client) {
	if manager != nil && manager.SupportsPlayerNavigation() {
		c.playerNavigation.Store(true)
	}
}

func (c *Client) SupportsHostedWorkflow() bool { return c.hostedWorkflow.Load() }

func (c *Client) LobbyStep(ctx context.Context, sessionID string, step LobbyStep) (LobbyAction, error) {
	var action LobbyAction
	err := c.do(ctx, http.MethodPost, "/sessions/"+url.PathEscape(sessionID)+"/lobby-step", step, &action, false)
	return action, err
}
