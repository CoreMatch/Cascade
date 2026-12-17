package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var armorialIssuerPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

type RWArmorialClient struct {
	transport          *RWArenaClient
	issuer, deployment string
}

type RWArmorialProfile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type armorialSocketProof struct {
	Deployment string `json:"deployment_id"`
	Attempt    string `json:"attempt_id"`
	Digest     string `json:"challenge_digest"`
}

func NewRWArmorialClient(apiURL, coreURL, issuer, deployment, clientID, secret string) (*RWArmorialClient, error) {
	root := strings.TrimRight(apiURL, "/")
	if !ValidArenaResource(root) || !armorialIssuerPattern.MatchString(issuer) || deployment == "" || len(deployment) > 64 {
		return nil, ErrRWArenaUnavailable
	}
	transport, err := NewRWArenaClient(root, coreURL, root, clientID, secret)
	if err != nil {
		return nil, err
	}
	transport.scope = "rw_challenge_register rw_challenge_consume"
	clientTransport := http.DefaultTransport.(*http.Transport).Clone()
	clientTransport.Proxy = nil
	transport.http.Transport = clientTransport
	return &RWArmorialClient{transport, issuer, deployment}, nil
}

func (c *RWArmorialClient) proof(attempt RWArenaAttempt) armorialSocketProof {
	raw, _ := base64.RawURLEncoding.DecodeString(attempt.Challenge)
	digest := sha256.Sum256(raw)
	return armorialSocketProof{c.deployment, attempt.ID, base64.RawURLEncoding.EncodeToString(digest[:])}
}

func (c *RWArmorialClient) Register(ctx context.Context, selection RWArenaSelection, attempt RWArenaAttempt) (time.Time, error) {
	body := struct {
		armorialSocketProof
		RWArenaSelection
	}{c.proof(attempt), selection}
	response, err := c.transport.post(ctx, "/v1/session/challenges/register", body, http.StatusOK)
	if err != nil {
		return time.Time{}, err
	}
	var data struct {
		Expires time.Time `json:"expires_at"`
	}
	if !decodeArmorialData(response, &data) || !data.Expires.After(time.Now()) {
		return time.Time{}, ErrRWArenaUnavailable
	}
	return data.Expires, nil
}

func (c *RWArmorialClient) Consume(ctx context.Context, attempt RWArenaAttempt) (*RWArmorialProfile, bool, error) {
	reply, body, err := c.transport.do(ctx, "/v1/session/challenges/consume", c.proof(attempt))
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
		var result struct {
			Issuer  string            `json:"issuer"`
			Profile RWArmorialProfile `json:"selected_profile"`
		}
		if !decodeArmorialData(body, &result) || result.Issuer != c.issuer ||
			!validRWArenaCoreUUID(result.Profile.ID) || result.Profile.ID == strings.Repeat("0", 32) ||
			result.Profile.Name == "" || utf8.RuneCountInString(result.Profile.Name) > 32 ||
			strings.TrimSpace(result.Profile.Name) != result.Profile.Name ||
			strings.IndexFunc(result.Profile.Name, unicode.IsControl) >= 0 {
			return nil, false, ErrRWArenaUnavailable
		}
		return &result.Profile, false, nil
	default:
		return nil, false, parseRWArenaError(reply.StatusCode, body)
	}
}

func decodeArmorialData(body []byte, data any) bool {
	var response struct {
		Success bool            `json:"success"`
		Data    json.RawMessage `json:"data"`
		Meta    struct {
			RequestID string `json:"request_id"`
		} `json:"meta"`
	}
	return decodeRWArenaJSON(body, &response) && response.Success && response.Meta.RequestID != "" &&
		len(response.Data) > 0 && response.Data[0] == '{' && decodeRWArenaJSON(response.Data, data)
}
