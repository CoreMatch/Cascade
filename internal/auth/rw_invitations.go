package auth

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var (
	rwInvitationCode  = regexp.MustCompile(`^[A-Z][0-9]{4}$`)
	rwInvitationInput = regexp.MustCompile(`^[A-Za-z][0-9]{4}$`)
	rwDestinationID   = regexp.MustCompile(`^[A-Z2-7]{26}$`)
)

func IsRWInvitationCode(code string) bool {
	return rwInvitationInput.MatchString(strings.TrimSpace(code))
}

type RWInvitations struct {
	transport *RWArenaClient
	owner     rwInvitationOwner
}

type rwInvitationOwner struct {
	Deployment string `json:"deployment_id"`
	Lobby      string `json:"lobby_id"`
}

type RWInvitation struct {
	Destination string    `json:"destination_id"`
	Revision    int64     `json:"revision"`
	State       string    `json:"state"`
	Expires     time.Time `json:"expires_at"`
	Code        string    `json:"code,omitempty"`
}

func NewRWInvitations(apiURL, coreURL, deployment, lobby, clientID, secret string) (*RWInvitations, error) {
	root := strings.TrimRight(apiURL, "/")
	transport, err := NewRWArenaClient(root, coreURL, root, clientID, secret)
	if err != nil {
		return nil, err
	}
	transport.scope = "rw_invitation_manage"
	clientTransport := http.DefaultTransport.(*http.Transport).Clone()
	clientTransport.Proxy = nil
	transport.http.Transport = clientTransport
	return &RWInvitations{transport: transport, owner: rwInvitationOwner{deployment, lobby}}, nil
}

func (c *RWInvitations) Write(ctx context.Context, destination string, revision int64, state string) (RWInvitation, error) {
	input := struct {
		rwInvitationOwner
		Destination string `json:"destination_id"`
		Revision    int64  `json:"revision"`
		State       string `json:"state"`
	}{c.owner, destination, revision, state}
	body, err := c.transport.post(ctx, "/v1/room-invitations/upsert", input, http.StatusOK)
	if err != nil {
		return RWInvitation{}, err
	}
	var out RWInvitation
	if !decodeArmorialData(body, &out) || out.Destination != destination || out.Revision != revision || out.State != state ||
		(state == "closed" && out.Code != "") || (state != "closed" && (!rwInvitationCode.MatchString(out.Code) ||
		!out.Expires.After(time.Now()))) {
		return RWInvitation{}, ErrRWArenaUnavailable
	}
	return out, nil
}

func (c *RWInvitations) Resolve(ctx context.Context, code string) (string, error) {
	input := struct {
		rwInvitationOwner
		Code string `json:"code"`
	}{c.owner, code}
	body, err := c.transport.post(ctx, "/v1/room-invitations/resolve", input, http.StatusOK)
	if err != nil {
		return "", err
	}
	var out RWInvitation
	if !decodeArmorialData(body, &out) || !rwDestinationID.MatchString(out.Destination) ||
		out.Revision < 1 || (out.State != "private" && out.State != "public") ||
		!out.Expires.After(time.Now()) || out.Code != "" {
		return "", ErrRWArenaUnavailable
	}
	return out.Destination, nil
}
