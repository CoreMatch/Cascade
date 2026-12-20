package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	gyllirInvitationScope = "rw_invitation_manage"
	gyllirBindScope       = "rw_selection_bind"
	gyllirRegisterScope   = "rw_challenge_register"
	gyllirConsumeScope    = "rw_challenge_consume"
	gyllirBuild           = 176
)

type gyllirToken struct {
	value     string
	refreshAt time.Time
}

// RWGyllirClient implements the Gyllir 0.8 publisher, directory and v3
// destination operations. Each write carries an explicit idempotency key from
// the caller; service scopes are requested independently per operation.
type RWGyllirClient struct {
	apiURL, authURL, issuer, deployment, publisher, clientID, secret string
	publisherLobby                                                   string
	http                                                             *http.Client
	mu                                                               sync.Mutex
	tokens                                                           map[string]gyllirToken
}

func NewRWGyllirClient(apiURL, authURL, issuer, deployment, publisher, clientID, secret string) (*RWGyllirClient, error) {
	root := strings.TrimRight(apiURL, "/")
	if !ValidArenaResource(root) || !armorialIssuerPattern.MatchString(issuer) ||
		deployment == "" || len(deployment) > 64 || publisher == "" || len(publisher) > 64 ||
		clientID == "" || secret == "" {
		return nil, ErrRWArenaUnavailable
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &RWGyllirClient{
		apiURL: root, authURL: strings.TrimRight(authURL, "/"), issuer: issuer,
		deployment: deployment, publisher: publisher, clientID: clientID, secret: secret,
		tokens: make(map[string]gyllirToken),
		http: &http.Client{Timeout: 3 * time.Second, Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

func (c *RWGyllirClient) Issuer() string { return c.issuer }

type GyllirPublisherRegisterInput struct {
	RequestID         string `json:"request_id"`
	Deployment        string `json:"deployment_id"`
	Publisher         string `json:"publisher_id"`
	Kind              string `json:"kind"`
	PublicLobby       string `json:"public_lobby_id"`
	Host              string `json:"host"`
	Port              int    `json:"port"`
	ProtocolRevisions []int  `json:"protocol_revisions"`
	Build             int    `json:"build"`
	Mode              string `json:"mode"`
}

type GyllirPublisherRegisterResult struct {
	Deployment             string    `json:"deployment_id"`
	PublicLobby            string    `json:"public_lobby_id"`
	WriterEpoch            int64     `json:"writer_epoch"`
	Code                   string    `json:"code"`
	Deadline               time.Time `json:"deadline"`
	RenewalIntervalSeconds int       `json:"renewal_interval_seconds"`
}

type GyllirInvitationAssignment struct {
	Destination string    `json:"destination_id"`
	Revision    int64     `json:"revision"`
	State       string    `json:"state"`
	Expires     time.Time `json:"expires_at"`
	Code        string    `json:"code,omitempty"`
}

type GyllirPublisherUpsertInput struct {
	RequestID     string     `json:"request_id"`
	Deployment    string     `json:"deployment_id"`
	PublicLobby   string     `json:"public_lobby_id"`
	Publisher     string     `json:"publisher_id"`
	WriterEpoch   int64      `json:"writer_epoch"`
	Revision      int64      `json:"revision"`
	Destination   string     `json:"destination_id"`
	Generation    string     `json:"generation"`
	Kind          string     `json:"kind"`
	State         string     `json:"state"`
	Capacity      int        `json:"capacity"`
	Occupancy     int        `json:"occupancy"`
	Access        string     `json:"access"`
	Label         string     `json:"label"`
	Host          string     `json:"host"`
	Port          int        `json:"port"`
	RouteRevision int64      `json:"route_revision"`
	EvidenceAgeMS int        `json:"evidence_age_ms"`
	Build         int        `json:"build"`
	Mode          string     `json:"mode"`
	CreationTime  *time.Time `json:"creation_time,omitempty"`
}

type GyllirPublisherUpsertResult struct {
	Revision   int64                       `json:"revision"`
	Deadline   time.Time                   `json:"deadline"`
	Assignment *GyllirInvitationAssignment `json:"assignment,omitempty"`
}

type GyllirPublisherWithdrawInput struct {
	RequestID        string `json:"request_id"`
	Deployment       string `json:"deployment_id"`
	PublicLobby      string `json:"public_lobby_id"`
	Publisher        string `json:"publisher_id"`
	WriterEpoch      int64  `json:"writer_epoch"`
	Destination      string `json:"destination_id"`
	Generation       string `json:"generation"`
	ExpectedRevision int64  `json:"expected_revision"`
}

type GyllirPublisherWithdrawResult struct {
	State       string                       `json:"state"`
	Revision    int64                        `json:"revision"`
	Outstanding []GyllirInvitationAssignment `json:"outstanding,omitempty"`
}

type GyllirDirectoryRow struct {
	RowID             string `json:"row_id"`
	Kind              string `json:"kind"`
	Label             string `json:"label"`
	DestinationLabel  string `json:"destination_label"`
	Generation        string `json:"generation"`
	Host              string `json:"host"`
	Port              int    `json:"port"`
	Players           int    `json:"players"`
	Capacity          int    `json:"capacity"`
	GameVersion       int    `json:"game_version"`
	Mode              string `json:"mode"`
	TransportRevision int    `json:"transport_revision"`
	PublicEntry       string `json:"public_entry_id,omitempty"`
}

type GyllirDirectoryBrowseResult struct {
	Issuer     string               `json:"issuer"`
	ObservedAt time.Time            `json:"observed_at"`
	ExpiresAt  time.Time            `json:"expires_at"`
	SnapshotID string               `json:"snapshot_id"`
	Rows       []GyllirDirectoryRow `json:"rows"`
	NextCursor string               `json:"next_cursor,omitempty"`
}

type GyllirSelectInput struct {
	SnapshotID string `json:"snapshot_id"`
	RowID      string `json:"row_id"`
	Generation string `json:"generation"`
	Mode       string `json:"mode"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	Build      int    `json:"build"`
}

type GyllirSelectResult struct {
	Destination       string    `json:"destination_id"`
	Generation        string    `json:"generation"`
	Host              string    `json:"host"`
	Port              int       `json:"port"`
	Mode              string    `json:"mode"`
	Build             int       `json:"build"`
	Selection         string    `json:"selection"`
	Expires           time.Time `json:"expires_at"`
	TransportRevision int       `json:"transport_revision,omitempty"`
	PublicEntry       string    `json:"public_entry_id,omitempty"`
}

type GyllirResolveInput struct {
	Code        string `json:"code"`
	Build       int    `json:"build"`
	Deployment  string `json:"deployment_id,omitempty"`
	PublicLobby string `json:"public_lobby_id,omitempty"`
}

type GyllirSelectionBindInput struct {
	RequestID     string `json:"request_id"`
	Selection     string `json:"selection"`
	Host          string `json:"host"`
	Port          int    `json:"port"`
	Mode          string `json:"mode"`
	CorrelationID string `json:"correlation_id"`
}

type GyllirSelectionBindResult struct {
	Destination       string `json:"destination_id"`
	Generation        string `json:"generation"`
	Host              string `json:"host"`
	Port              int    `json:"port"`
	Mode              string `json:"mode"`
	Build             int    `json:"build"`
	TransportRevision int    `json:"transport_revision,omitempty"`
	PublicEntry       string `json:"public_entry_id,omitempty"`
}

type GyllirDestinationAttemptInput struct {
	RequestID           string `json:"request_id"`
	VerificationVersion int    `json:"verification_version"`
	AttemptID           string `json:"attempt_id"`
	ChallengeDigest     string `json:"challenge_digest"`
	PublicEntry         string `json:"public_entry_id"`
	Host                string `json:"host"`
	Port                int    `json:"port"`
	Build               int    `json:"build"`
	Mode                string `json:"mode"`
	Selection           string `json:"selection,omitempty"`
	TransferReference   string `json:"transfer_reference,omitempty"`
	PreviousAttemptID   string `json:"previous_attempt_id,omitempty"`
}

type GyllirDestinationAttemptResult struct {
	Expires           time.Time `json:"expires_at"`
	Destination       string    `json:"destination_id"`
	Generation        string    `json:"generation"`
	PublicEntry       string    `json:"public_entry_id"`
	Host              string    `json:"host"`
	Port              int       `json:"port"`
	Mode              string    `json:"mode"`
	Build             int       `json:"build"`
	TransportRevision int       `json:"transport_revision"`
}

type GyllirDestinationProof struct {
	VerificationVersion int    `json:"verification_version"`
	AttemptID           string `json:"attempt_id"`
	ChallengeDigest     string `json:"challenge_digest"`
	PublicEntry         string `json:"public_entry_id"`
	Host                string `json:"host"`
	Port                int    `json:"port"`
}

type GyllirDestinationConsumeResult struct {
	AttemptID       string            `json:"attempt_id"`
	Issuer          string            `json:"issuer"`
	SelectedProfile RWArmorialProfile `json:"selected_profile"`
	TransferPorts   []int             `json:"transfer_ports"`
	Destination     string            `json:"destination_id,omitempty"`
	Generation      string            `json:"generation,omitempty"`
}

func (c *RWGyllirClient) RegisterPublisher(ctx context.Context, input GyllirPublisherRegisterInput) (GyllirPublisherRegisterResult, error) {
	var out GyllirPublisherRegisterResult
	body, err := c.post(ctx, gyllirInvitationScope, "/v1/publishers/register", input, http.StatusOK)
	if err != nil {
		return out, err
	}
	if !decodeArmorialData(body, &out) || out.Deployment != c.deployment || out.PublicLobby != input.PublicLobby ||
		out.WriterEpoch < 1 || !rwInvitationCode.MatchString(out.Code) || !out.Deadline.After(time.Now()) ||
		out.RenewalIntervalSeconds < 1 || out.RenewalIntervalSeconds > 15 {
		return GyllirPublisherRegisterResult{}, ErrRWArenaUnavailable
	}
	return out, nil
}

func (c *RWGyllirClient) UpsertDestination(ctx context.Context, input GyllirPublisherUpsertInput) (GyllirPublisherUpsertResult, error) {
	var out GyllirPublisherUpsertResult
	body, err := c.post(ctx, gyllirInvitationScope, "/v1/publishers/upsert", input, http.StatusOK)
	if err != nil {
		return out, err
	}
	if !decodeArmorialData(body, &out) || out.Revision != input.Revision || !out.Deadline.After(time.Now()) ||
		(out.Assignment != nil && (out.Assignment.Destination != input.Destination || out.Assignment.Revision != input.Revision ||
			(out.Assignment.State == "closed" && out.Assignment.Code != "") ||
			(out.Assignment.State != "closed" && !rwInvitationCode.MatchString(out.Assignment.Code)))) {
		return GyllirPublisherUpsertResult{}, ErrRWArenaUnavailable
	}
	return out, nil
}

func (c *RWGyllirClient) WithdrawDestination(ctx context.Context, input GyllirPublisherWithdrawInput) (GyllirPublisherWithdrawResult, error) {
	var out GyllirPublisherWithdrawResult
	body, err := c.post(ctx, gyllirInvitationScope, "/v1/publishers/withdraw", input, http.StatusOK)
	if err != nil {
		return out, err
	}
	if !decodeArmorialData(body, &out) || (out.State != "withdrawn" && out.State != "suspended") ||
		out.Revision < input.ExpectedRevision || len(out.Outstanding) > 64 {
		return GyllirPublisherWithdrawResult{}, ErrRWArenaUnavailable
	}
	return out, nil
}

func (c *RWGyllirClient) ResolveScopedInvitation(ctx context.Context, code string) (GyllirSelectResult, error) {
	input := GyllirResolveInput{Code: code, Build: gyllirBuild, Deployment: c.deployment, PublicLobby: ""}
	input.PublicLobby = c.publisherLobby
	var out GyllirSelectResult
	body, err := c.post(ctx, gyllirInvitationScope, "/v1/invitations/resolve", input, http.StatusOK)
	if err != nil {
		return out, err
	}
	if !decodeArmorialData(body, &out) || !validGyllirSelect(out) {
		return GyllirSelectResult{}, ErrRWArenaUnavailable
	}
	return out, nil
}

// SetPublicLobby supplies the configured public entry ID before concurrent use.
func (c *RWGyllirClient) SetPublicLobby(lobby string) {
	c.mu.Lock()
	c.publisherLobby = lobby
	c.mu.Unlock()
}

func (c *RWGyllirClient) ResolvePublicInvitation(ctx context.Context, code string) (GyllirSelectResult, error) {
	var out GyllirSelectResult
	body, err := c.post(ctx, "", "/v1/invitations/resolve", GyllirResolveInput{Code: code, Build: gyllirBuild}, http.StatusOK)
	if err != nil {
		return out, err
	}
	if !decodeArmorialData(body, &out) || !validGyllirSelect(out) {
		return GyllirSelectResult{}, ErrRWArenaUnavailable
	}
	return out, nil
}

func (c *RWGyllirClient) BindSelection(ctx context.Context, input GyllirSelectionBindInput) (GyllirSelectionBindResult, error) {
	var out GyllirSelectionBindResult
	body, err := c.post(ctx, gyllirBindScope, "/v1/selections/bind", input, http.StatusOK)
	if err != nil {
		return out, err
	}
	if !decodeArmorialData(body, &out) || !rwDestinationID.MatchString(out.Destination) ||
		out.Generation == "" || len(out.Generation) > 128 || out.Host == "" || out.Port < 1 || out.Port > 65535 ||
		(out.Mode != "normal" && out.Mode != "enhanced") || out.Build != gyllirBuild {
		return GyllirSelectionBindResult{}, ErrRWArenaUnavailable
	}
	return out, nil
}

func (c *RWGyllirClient) RegisterDestinationAttempt(ctx context.Context, input GyllirDestinationAttemptInput) (GyllirDestinationAttemptResult, error) {
	var out GyllirDestinationAttemptResult
	body, err := c.post(ctx, gyllirRegisterScope, "/v1/session/destinations/register", input, http.StatusOK)
	if err != nil {
		return out, err
	}
	if !decodeArmorialData(body, &out) || !out.Expires.After(time.Now()) ||
		!rwDestinationID.MatchString(out.Destination) || out.Generation == "" || len(out.Generation) > 128 ||
		out.PublicEntry == "" || len(out.PublicEntry) > 64 || out.PublicEntry != input.PublicEntry ||
		out.Host == "" || out.Host != input.Host || out.Port < 1 || out.Port > 65535 ||
		out.Mode != input.Mode || out.Build != input.Build || out.TransportRevision != 3 {
		return GyllirDestinationAttemptResult{}, ErrRWArenaUnavailable
	}
	return out, nil
}

func (c *RWGyllirClient) ConsumeDestinationApproval(ctx context.Context, proof GyllirDestinationProof) (*GyllirDestinationConsumeResult, bool, error) {
	reply, body, err := c.do(ctx, gyllirConsumeScope, http.MethodPost, "/v1/session/destinations/consume", proof)
	if err != nil {
		return nil, false, err
	}
	switch reply.StatusCode {
	case http.StatusAccepted:
		var empty map[string]json.RawMessage
		if !decodeArmorialData(body, &empty) || len(empty) != 0 {
			return nil, false, ErrRWArenaUnavailable
		}
		return nil, true, nil
	case http.StatusOK:
		var out GyllirDestinationConsumeResult
		if !decodeArmorialData(body, &out) || out.AttemptID != proof.AttemptID || out.Issuer != c.issuer ||
			!validRWArenaCoreUUID(out.SelectedProfile.ID) || out.SelectedProfile.ID == strings.Repeat("0", 32) ||
			out.SelectedProfile.Name == "" || utf8.RuneCountInString(out.SelectedProfile.Name) > 32 || len(out.TransferPorts) > 64 ||
			(out.Destination != "" && (!rwDestinationID.MatchString(out.Destination) ||
				out.Generation == "" || len(out.Generation) > 128)) ||
			(out.Destination == "" && out.Generation != "") {
			return nil, false, ErrRWArenaUnavailable
		}
		for _, port := range out.TransferPorts {
			if port < 1 || port > 65535 {
				return nil, false, ErrRWArenaUnavailable
			}
		}
		return &out, false, nil
	default:
		return nil, false, parseRWArenaError(reply.StatusCode, body)
	}
}

func validGyllirSelect(out GyllirSelectResult) bool {
	if out.TransportRevision != 0 && out.TransportRevision != 2 && out.TransportRevision != 3 {
		return false
	}
	if out.TransportRevision == 3 && (out.PublicEntry == "" || len(out.PublicEntry) > 64) {
		return false
	}
	return rwDestinationID.MatchString(out.Destination) && out.Generation != "" && len(out.Generation) <= 128 &&
		out.Host != "" && out.Port >= 1 && out.Port <= 65535 &&
		(out.Mode == "normal" || out.Mode == "enhanced") && out.Build == gyllirBuild &&
		validRWArenaOpaque(out.Selection) && out.Expires.After(time.Now())
}

func (c *RWGyllirClient) post(ctx context.Context, scope, path string, value any, wantStatus int) ([]byte, error) {
	resp, body, err := c.do(ctx, scope, http.MethodPost, path, value)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != wantStatus {
		return nil, parseRWArenaError(resp.StatusCode, body)
	}
	if !validRWArenaEnvelope(body) {
		return nil, ErrRWArenaUnavailable
	}
	return body, nil
}

func (c *RWGyllirClient) do(ctx context.Context, scope, method, path string, value any) (*http.Response, []byte, error) {
	var bearer string
	if scope != "" {
		token, err := c.credential(ctx, scope)
		if err != nil {
			return nil, nil, err
		}
		bearer = token
	}
	var reader io.Reader
	if value != nil {
		body, err := json.Marshal(value)
		if err != nil {
			return nil, nil, ErrRWArenaUnavailable
		}
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiURL+path, reader)
	if err != nil {
		return nil, nil, ErrRWArenaUnavailable
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if value != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, ErrRWArenaUnavailable
	}
	defer resp.Body.Close()
	const maxResponse = 64 << 10
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(responseBody) > maxResponse {
		return nil, nil, ErrRWArenaUnavailable
	}
	return resp, responseBody, nil
}

func (c *RWGyllirClient) credential(ctx context.Context, scope string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cached, ok := c.tokens[scope]; ok && cached.value != "" && time.Now().Before(cached.refreshAt) {
		return cached.value, nil
	}
	form := url.Values{
		"grant_type": {"client_credentials"},
		"resource":   {c.apiURL},
		"scope":      {scope},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authURL+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", ErrRWArenaUnavailable
	}
	req.SetBasicAuth(c.clientID, c.secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", ErrRWArenaUnavailable
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, (16<<10)+1))
	if err != nil || len(body) > 16<<10 {
		return "", ErrRWArenaUnavailable
	}
	var reply struct {
		Success bool `json:"success"`
		Data    struct {
			Token     string `json:"access_token"`
			Type      string `json:"token_type"`
			ExpiresIn int    `json:"expires_in"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || !decodeRWArenaJSON(body, &reply) || !reply.Success ||
		!strings.EqualFold(reply.Data.Type, "Bearer") || reply.Data.Token == "" ||
		strings.ContainsAny(reply.Data.Token, " \t,\r\n") || reply.Data.ExpiresIn < 1 {
		return "", ErrRWArenaUnavailable
	}
	c.tokens[scope] = gyllirToken{value: reply.Data.Token,
		refreshAt: time.Now().Add(time.Duration(max(1, min(reply.Data.ExpiresIn/2, 1800))) * time.Second)}
	return reply.Data.Token, nil
}
