package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	ErrArenaServiceDenied      = errors.New("Arena service credential denied")
	ErrArenaServiceUnavailable = errors.New("Arena service verifier unavailable")
)

type ArenaServiceVerifier struct {
	issuer, resource, clientID, secret string
	http                               *http.Client
	mu                                 sync.Mutex
	token                              string
	expires                            time.Time
}

func NewArenaServiceVerifier(issuer, resource, clientID, secret string) (*ArenaServiceVerifier, error) {
	if !ValidArenaResource(issuer) || !ValidArenaResource(resource) || clientID == "" || secret == "" {
		return nil, ErrArenaServiceUnavailable
	}
	return &ArenaServiceVerifier{
		issuer: strings.TrimRight(issuer, "/"), resource: resource, clientID: clientID, secret: secret,
		http: &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

func ValidArenaResource(raw string) bool {
	if len(raw) == 0 || len(raw) > 255 || strings.ContainsAny(raw, "?# \t\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

func (v *ArenaServiceVerifier) Verify(ctx context.Context, token, principal, scope string) error {
	if token == "" || len(token) > 1024 || principal == "" || scope == "" {
		return ErrArenaServiceDenied
	}
	verifierToken, err := v.credential(ctx)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]string{"token": token, "resource": v.resource})
	if err != nil {
		return ErrArenaServiceUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.issuer+"/internal/verify-token", bytes.NewReader(body))
	if err != nil {
		return ErrArenaServiceUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+verifierToken)
	resp, err := v.http.Do(req)
	if err != nil {
		return ErrArenaServiceUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		var failure struct {
			Code string `json:"code"`
		}
		if readArenaAuthReply(resp.Body, &failure) {
			switch failure.Code {
			case "oauth_invalid_grant":
				return ErrArenaServiceDenied
			case "oauth_login_required":
				v.mu.Lock()
				if v.token == verifierToken {
					v.token = ""
				}
				v.mu.Unlock()
			}
		}
		return ErrArenaServiceUnavailable
	}
	if resp.StatusCode != http.StatusOK {
		return ErrArenaServiceUnavailable
	}
	var reply struct {
		Success bool `json:"success"`
		Data    struct {
			Service  bool     `json:"is_service"`
			ClientID string   `json:"client_id"`
			Resource string   `json:"resource"`
			Scopes   []string `json:"scopes"`
		} `json:"data"`
	}
	if !readArenaAuthReply(resp.Body, &reply) || !reply.Success {
		return ErrArenaServiceUnavailable
	}
	if !reply.Data.Service || reply.Data.ClientID != principal || reply.Data.Resource != v.resource || !slices.Contains(reply.Data.Scopes, scope) {
		return ErrArenaServiceDenied
	}
	return nil
}

func (v *ArenaServiceVerifier) credential(ctx context.Context) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.token != "" && time.Now().Before(v.expires) {
		return v.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {"ops.token.verify"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.issuer+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", ErrArenaServiceUnavailable
	}
	req.SetBasicAuth(v.clientID, v.secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := v.http.Do(req)
	if err != nil {
		return "", ErrArenaServiceUnavailable
	}
	defer resp.Body.Close()
	var reply struct {
		Success bool `json:"success"`
		Data    struct {
			Token     string `json:"access_token"`
			TokenType string `json:"token_type"`
			ExpiresIn int    `json:"expires_in"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || !readArenaAuthReply(resp.Body, &reply) || !reply.Success ||
		!strings.EqualFold(reply.Data.TokenType, "Bearer") || reply.Data.Token == "" || len(reply.Data.Token) > 1024 ||
		reply.Data.ExpiresIn < 1 {
		return "", ErrArenaServiceUnavailable
	}
	v.token = reply.Data.Token
	v.expires = time.Now().Add(time.Duration(min(reply.Data.ExpiresIn/2, 1800)) * time.Second)
	return v.token, nil
}

func readArenaAuthReply(r io.Reader, dst any) bool {
	const limit = 8192
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	return err == nil && len(body) <= limit && json.Unmarshal(body, dst) == nil
}
