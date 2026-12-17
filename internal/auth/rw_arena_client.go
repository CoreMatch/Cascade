package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const rwArenaServiceScopes = "rw_challenge_register rw_challenge_consume rw_binding_submit"

var (
	ErrRWArenaDenied      = errors.New("Arena RW service request denied")
	ErrRWArenaUnavailable = errors.New("Arena RW service unavailable")
)

type RWArenaSelection struct {
	Lobby             string `json:"lobby_id"`
	Host              string `json:"host"`
	Port              int    `json:"port"`
	PreviousAttemptID string `json:"previous_attempt_id,omitempty"`
}

type RWArenaAttempt struct {
	ID         string `json:"attempt_id"`
	Challenge  string `json:"challenge"`
	Connection string `json:"connection_id"`
}

type RWArenaGrant struct {
	CoreUUID string `json:"core_uuid"`
	LaunchID string `json:"launch_id"`
}

type RWArenaClient struct {
	apiURL, issuer, resource, clientID, secret, scope string
	http                                              *http.Client
	mu                                                sync.Mutex
	token                                             string
	refreshAt                                         time.Time
}

type RWArenaDecisionError struct {
	Status int
	Code   string
}

func (e *RWArenaDecisionError) Error() string {
	if e.Code == "" {
		return "Arena RW service request refused"
	}
	return "Arena RW service request refused: " + e.Code
}

func NewRWArenaClient(apiURL, issuer, resource, clientID, secret string) (*RWArenaClient, error) {
	api, err := url.Parse(apiURL)
	if err != nil || api.Hostname() == "" || api.User != nil || api.RawQuery != "" || api.Fragment != "" ||
		!validRWArenaHTTPS(api) || !ValidArenaResource(issuer) || !ValidArenaResource(resource) ||
		clientID == "" || secret == "" {
		return nil, ErrRWArenaUnavailable
	}
	return &RWArenaClient{
		apiURL: strings.TrimRight(apiURL, "/"), issuer: strings.TrimRight(issuer, "/"),
		resource: resource, clientID: clientID, secret: secret, scope: rwArenaServiceScopes,
		http: &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

func validRWArenaHTTPS(parsed *url.URL) bool {
	if parsed.Scheme == "https" {
		return true
	}
	if parsed.Scheme != "http" {
		return false
	}
	host := strings.Trim(parsed.Hostname(), "[]")
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback())
}

func (c *RWArenaClient) RegisterChallenge(ctx context.Context, selection RWArenaSelection, attempt RWArenaAttempt) error {
	body := struct {
		RWArenaSelection
		RWArenaAttempt
	}{selection, attempt}
	_, err := c.post(ctx, "/api/rw/service/challenges/register", body, http.StatusOK)
	return err
}

// ConsumeChallenge returns pending=true for HTTP 202. A grant is returned
// only after the Arena service confirms that the one-time consume committed.
func (c *RWArenaClient) ConsumeChallenge(ctx context.Context, attempt RWArenaAttempt) (*RWArenaGrant, bool, error) {
	resp, body, err := c.do(ctx, "/api/rw/service/challenges/consume", attempt)
	if err != nil {
		return nil, false, err
	}
	switch resp.StatusCode {
	case http.StatusAccepted:
		if !validRWArenaEnvelope(body) {
			return nil, false, ErrRWArenaUnavailable
		}
		return nil, true, nil
	case http.StatusOK:
		var envelope struct {
			Success bool         `json:"success"`
			Data    RWArenaGrant `json:"data"`
		}
		if !decodeRWArenaJSON(body, &envelope) || !envelope.Success ||
			!validRWArenaCoreUUID(envelope.Data.CoreUUID) || !validRWArenaOpaque(envelope.Data.LaunchID) {
			return nil, false, ErrRWArenaUnavailable
		}
		return &envelope.Data, false, nil
	default:
		return nil, false, parseRWArenaError(resp.StatusCode, body)
	}
}

func (c *RWArenaClient) SubmitPendingBinding(ctx context.Context, attempt RWArenaAttempt, gameUUID, gameName string) error {
	body := struct {
		RWArenaAttempt
		GameUUID string `json:"game_uuid"`
		GameName string `json:"game_name"`
	}{attempt, gameUUID, gameName}
	_, err := c.post(ctx, "/api/rw/service/bindings/pending", body, http.StatusOK)
	return err
}

func (c *RWArenaClient) post(ctx context.Context, path string, value any, wantStatus int) ([]byte, error) {
	resp, body, err := c.do(ctx, path, value)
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

func (c *RWArenaClient) do(ctx context.Context, path string, value any) (*http.Response, []byte, error) {
	token, err := c.credential(ctx)
	if err != nil {
		return nil, nil, err
	}
	body, err := json.Marshal(value)
	if err != nil {
		return nil, nil, ErrRWArenaUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, ErrRWArenaUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, ErrRWArenaUnavailable
	}
	defer resp.Body.Close()
	const maxResponse = 16 << 10
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(responseBody) > maxResponse {
		return nil, nil, ErrRWArenaUnavailable
	}
	return resp, responseBody, nil
}

func (c *RWArenaClient) credential(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.refreshAt) {
		return c.token, nil
	}
	form := url.Values{
		"grant_type": {"client_credentials"},
		"resource":   {c.resource},
		"scope":      {c.scope},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.issuer+"/oauth/token", strings.NewReader(form.Encode()))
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
	const maxResponse = 16 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse {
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
	c.token = reply.Data.Token
	c.refreshAt = time.Now().Add(time.Duration(max(1, min(reply.Data.ExpiresIn/2, 1800))) * time.Second)
	return c.token, nil
}

func validRWArenaEnvelope(body []byte) bool {
	var envelope struct {
		Success bool `json:"success"`
	}
	return decodeRWArenaJSON(body, &envelope) && envelope.Success
}

func decodeRWArenaJSON(body []byte, dst any) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(dst); err != nil {
		return false
	}
	return decoder.Decode(new(any)) == io.EOF
}

func parseRWArenaError(status int, body []byte) error {
	var envelope struct {
		Code string `json:"code"`
	}
	if !decodeRWArenaJSON(body, &envelope) {
		return ErrRWArenaUnavailable
	}
	if envelope.Code == "" {
		return ErrRWArenaUnavailable
	}
	return &RWArenaDecisionError{Status: status, Code: envelope.Code}
}

func validRWArenaCoreUUID(value string) bool {
	if len(value) != 32 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && hex.EncodeToString(decoded) == value
}

func validRWArenaOpaque(value string) bool {
	if len(value) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(decoded) == 32 && base64.RawURLEncoding.EncodeToString(decoded) == value
}
