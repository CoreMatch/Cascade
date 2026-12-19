package backend

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"cascade/internal/config"
)

type Room struct {
	Code               string       `json:"code"`
	Title              string       `json:"title"`
	MapName            string       `json:"mapName"`
	MaxPlayers         int          `json:"maxPlayers"`
	Players            int          `json:"players"`
	InGame             bool         `json:"inGame"`
	ChatDiscoverable   *bool        `json:"chatDiscoverable,omitempty"`
	ExternalRoomAccess string       `json:"externalRoomAccess,omitempty"`
	OwnerID            string       `json:"ownerId"`
	OwnerName          string       `json:"ownerName"`
	AdminCount         int          `json:"adminCount"`
	CreatedAt          time.Time    `json:"createdAt"`
	Members            []RoomPlayer `json:"members,omitempty"`
	DirectJoinCode     string       `json:"directJoinCode,omitempty"`
	MultiplayerListed  *bool        `json:"multiplayerListed,omitempty"`
}

type RoomPlayer struct {
	PlayerID string `json:"playerId"`
	Name     string `json:"name"`
	Slot     int    `json:"slot"`
	IsOwner  bool   `json:"isOwner"`
	IsAdmin  bool   `json:"isAdmin"`
	IsAI     bool   `json:"isAi"`
}

type Snapshot struct {
	BackendID                string    `json:"backendId"`
	GeneratedAt              time.Time `json:"generatedAt"`
	Rooms                    []Room    `json:"rooms"`
	ExactRoomBinding         bool      `json:"exactRoomBinding,omitempty"`
	ExactRoomInstanceBinding bool      `json:"exactRoomInstanceBinding,omitempty"`
	ExactJumpRoomBinding     bool      `json:"exactJumpRoomBinding,omitempty"`
	RoomSelection            string    `json:"roomSelection,omitempty"`
}

// PlayerCatalogDigest is verified against MC-Contract's player command catalog in CI.
const PlayerCatalogDigest = "b6714048b9c8cc6dbb700a867ad8f5b4586a5b1d8f89a63be4f06a8dceb3864a"

const previousPlayerCatalog = "456baf3198dc32b417c770903793867c55c1e63889e71c04b4368408a174833e"

var errCommandCatalogMismatch = errors.New("incompatible player command catalog")

type Health struct {
	TransferNamespaces    []string `json:"transferNamespaces"`
	AdmissionStatus       string   `json:"admissionStatus"`
	HostedIdentityBinding string   `json:"hostedIdentityBinding"`
	HostedTunnel          string   `json:"hostedTunnel"`
	HostedWorkflow        string   `json:"hostedWorkflow"`
	LobbyWorkflow         string   `json:"lobbyWorkflow"`
	PlayerNavigation      string   `json:"playerNavigation"`
	ForwardedSession      string   `json:"forwardedSession"`
	BackendID             string   `json:"backendId"`
	Status                string   `json:"status"`
	PlayerCommandCatalog  string   `json:"playerCommandCatalog"`
	PlayerCommandCatalogs []string `json:"playerCommandCatalogs"`
}

type Status struct {
	ID            string    `json:"id"`
	Healthy       bool      `json:"healthy"`
	Failures      int       `json:"failures"`
	Successes     int       `json:"successes"`
	LastProbe     time.Time `json:"lastProbe,omitempty"`
	LastSnapshot  time.Time `json:"lastSnapshot,omitempty"`
	RoomCount     int       `json:"roomCount"`
	ControlURL    string    `json:"controlUrl"`
	GameAddress   string    `json:"gameAddress"`
	Transport     string    `json:"transport"`
	ConflictRooms []string  `json:"conflictRooms,omitempty"`
}

type APIError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

type Client struct {
	ID          string
	ControlURL  string
	GameAddress string
	// Transport is the resolved transport toward this backend (contract v1.2,
	// "Proxy transport selection"): mtls or plain.
	Transport             TransportMode
	http                  *http.Client
	tlsConfig             *tls.Config
	hostedGameDial        func(context.Context) (net.Conn, error)
	hostedTunnel          atomic.Bool
	commandCatalog        string
	negotiatedCatalog     atomic.Pointer[string]
	forwardedSession      atomic.Bool
	hostedIdentityBinding atomic.Bool
	hostedWorkflow        atomic.Bool
	lobbyWorkflow         atomic.Bool
	playerNavigation      atomic.Bool
	admissionStatus       atomic.Bool
	tournamentTransfer    atomic.Bool
}

func NewClient(cfg config.BackendConfig, certPath, keyPath, caPath string) (*Client, error) {
	transportMode, err := ResolveTransport(cfg)
	if err != nil {
		return nil, err
	}
	controlURL, err := url.Parse(cfg.ControlURL)
	if err != nil || controlURL.Host == "" {
		return nil, errors.New("backend control_url must be an absolute URL")
	}
	var tlsConfig *tls.Config
	switch transportMode {
	case TransportMTLS:
		if controlURL.Scheme != "https" {
			return nil, fmt.Errorf(
				"backend %s: control_url must use https when the transport is mtls (declared trust_mode %q, tls_mode %q)",
				cfg.ID, cfg.TrustMode, cfg.TLSMode)
		}
		tlsConfig, err = makeTLSConfig(certPath, keyPath, caPath)
		if err != nil {
			return nil, err
		}
	case TransportPlain:
		if controlURL.Scheme != "http" {
			return nil, fmt.Errorf(
				"backend %s: control_url must use http when the transport is plain (declared trust_mode %q, tls_mode %q)",
				cfg.ID, cfg.TrustMode, cfg.TLSMode)
		}
	}
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   3 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
	}
	if tlsConfig != nil {
		transport.TLSClientConfig = tlsConfig.Clone()
	}
	log.Printf("[backend] %s: transport=%s (trust_mode %q, tls_mode %q)",
		cfg.ID, transportMode, cfg.TrustMode, cfg.TLSMode)
	return &Client{
		ID:          cfg.ID,
		ControlURL:  strings.TrimRight(cfg.ControlURL, "/"),
		GameAddress: cfg.GameAddress,
		Transport:   transportMode,
		http:        &http.Client{Transport: transport, Timeout: 4 * time.Second},
		tlsConfig:   tlsConfig,
	}, nil
}

func makeTLSConfig(certPath, keyPath, caPath string) (*tls.Config, error) {
	if certPath == "" || keyPath == "" || caPath == "" {
		return nil, errors.New("backend mTLS client certificate, key, and CA paths are required")
	}
	keyInfo, err := os.Stat(keyPath)
	if err != nil {
		return nil, fmt.Errorf("stat backend client key: %w", err)
	}
	if keyInfo.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("backend client private key permissions must not allow group or other access")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load backend client certificate: %w", err)
	}
	pem, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("read backend CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("backend CA file contains no valid certificates")
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		RootCAs:      roots,
	}, nil
}

func (c *Client) DialGame(ctx context.Context) (net.Conn, error) {
	if c.hostedGameDial != nil {
		return c.hostedGameDial(ctx)
	}
	if c.GameAddress == "" {
		return nil, errors.New("backend game address is empty")
	}
	netDialer := &net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}
	if c.Transport == TransportPlain {
		return netDialer.DialContext(ctx, "tcp", c.GameAddress)
	}
	dialer := &tls.Dialer{
		NetDialer: netDialer,
		Config:    c.tlsConfig.Clone(),
	}
	return dialer.DialContext(ctx, "tcp", c.GameAddress)
}

func (c *Client) Health(ctx context.Context) error {
	var result Health
	if err := c.do(ctx, http.MethodGet, "/health", nil, &result, true); err != nil {
		return err
	}
	if result.Status != "ready" || result.BackendID != c.ID {
		return errors.New("backend is not ready or returned a mismatched backend ID")
	}
	catalog := result.PlayerCommandCatalog
	if catalog != c.commandCatalog {
		if c.commandCatalog != PlayerCatalogDigest || catalog != previousPlayerCatalog {
			return errCommandCatalogMismatch
		}
		if slices.Contains(result.PlayerCommandCatalogs, c.commandCatalog) {
			catalog = c.commandCatalog
		}
	}
	c.negotiatedCatalog.Store(&catalog)
	c.tournamentTransfer.Store(result.ForwardedSession == "v1" && slices.Contains(result.TransferNamespaces, "tournament"))
	c.admissionStatus.Store(result.AdmissionStatus == "v1" && result.ForwardedSession == "v1")
	c.hostedIdentityBinding.Store(result.ForwardedSession == "v1" && result.HostedIdentityBinding == "v1")
	c.hostedTunnel.Store(c.Transport == TransportMTLS && result.HostedTunnel == "v1")
	c.hostedWorkflow.Store(result.ForwardedSession == "v1" && result.HostedWorkflow == "v1")
	c.lobbyWorkflow.Store(result.ForwardedSession == "v1" && result.LobbyWorkflow == "v1")
	c.playerNavigation.Store(result.ForwardedSession == "v1" && result.PlayerNavigation == "v1")
	c.forwardedSession.Store(result.ForwardedSession == "v1")
	return nil
}

type ForwardedState struct {
	BackendID string    `json:"backendId"`
	PlayerID  string    `json:"playerId"`
	Revision  int64     `json:"revision"`
	ExpiresAt time.Time `json:"expiresAt"`
	Method    string    `json:"method"`
	Locale    string    `json:"locale"`
	ClientIP  string    `json:"clientIp,omitempty"`
}

func (c *Client) SupportsForwardedSession() bool { return c.forwardedSession.Load() }

func (c *Client) UpdateForwardedSession(ctx context.Context, sessionID string, state ForwardedState) error {
	state.BackendID = c.ID
	return c.do(ctx, http.MethodPut, "/sessions/"+url.PathEscape(sessionID)+"/forwarded-state", state, nil, true)
}

func (c *Client) Rooms(ctx context.Context) (Snapshot, error) {
	var snapshot Snapshot
	err := c.do(ctx, http.MethodGet, "/rooms", nil, &snapshot, true)
	if err != nil {
		return Snapshot{}, err
	}
	if snapshot.BackendID != c.ID {
		return Snapshot{}, errors.New("room snapshot backend ID mismatch")
	}
	if snapshot.GeneratedAt.IsZero() || snapshot.Rooms == nil {
		return Snapshot{}, errors.New("room snapshot is missing generatedAt or rooms")
	}
	return snapshot, nil
}

func (c *Client) BindIdentity(ctx context.Context, sessionID, token string) error {
	return c.BindRoomIdentity(ctx, sessionID, token, "", "", time.Time{})
}

func (c *Client) BindRoomIdentity(ctx context.Context, sessionID, token, expectedRoom, externalJoinType string, createdAt time.Time) error {
	body := map[string]string{"token": token}
	if expectedRoom != "" {
		body["expectedRoomCode"] = expectedRoom
		if externalJoinType != "" {
			body["externalJoinType"] = externalJoinType
		}
		if !createdAt.IsZero() {
			body["expectedRoomCreatedAt"] = createdAt.UTC().Format(time.RFC3339Nano)
		}
	}
	catalog := c.commandCatalog
	if negotiated := c.negotiatedCatalog.Load(); negotiated != nil {
		catalog = *negotiated
	}
	if catalog != "" {
		body["playerCommandCatalog"] = catalog
	}
	return c.do(ctx, http.MethodPut, "/sessions/"+url.PathEscape(sessionID)+"/identity", body, nil, true)
}

// ConfirmBattleroom asks a compatible backend to queue its private guidance.
func (c *Client) ConfirmBattleroom(ctx context.Context, sessionID, locale string) (confirmed bool, roomCode string, err error) {
	body := map[string]string{"locale": locale}
	status, headers, err := c.doStatusWithHeaders(ctx, http.MethodPut, "/sessions/"+url.PathEscape(sessionID)+"/battleroom-guidance", body, nil, false)
	if err != nil || status != http.StatusNoContent {
		return false, "", err
	}
	return true, headers.Get("Cascade-Room-Code"), nil
}

// RoomJoinEligible asks the exact room's backend for its current player policy.
func (c *Client) RoomJoinEligible(ctx context.Context, room Room, playerID, playerName string) bool {
	body := map[string]string{"playerId": playerID, "playerName": playerName}
	if !room.CreatedAt.IsZero() {
		body["expectedRoomCreatedAt"] = room.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	var result struct {
		Eligible bool `json:"eligible"`
	}
	err := c.do(ctx, http.MethodPost, "/rooms/"+url.PathEscape(room.Code)+"/join-eligibility", body, &result, false)
	return err == nil && result.Eligible
}

func (c *Client) Request(ctx context.Context, method, path string, body any) (json.RawMessage, int, error) {
	var raw json.RawMessage
	retry := method == http.MethodGet || method == http.MethodPut || method == http.MethodDelete
	status, err := c.doStatus(ctx, method, path, body, &raw, retry)
	return raw, status, err
}

func (c *Client) do(ctx context.Context, method, path string, body, out any, retry bool) error {
	_, err := c.doStatus(ctx, method, path, body, out, retry)
	return err
}

func (c *Client) doStatus(ctx context.Context, method, path string, body, out any, retry bool) (int, error) {
	status, _, err := c.doStatusWithHeaders(ctx, method, path, body, out, retry)
	return status, err
}

func (c *Client) doStatusWithHeaders(ctx context.Context, method, path string, body, out any, retry bool) (int, http.Header, error) {
	payload, err := json.Marshal(body)
	if body == nil {
		payload = nil
	}
	if err != nil {
		return 0, nil, err
	}
	attempts := 1
	if retry {
		attempts = 3
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, c.ControlURL+"/v1"+path, bytes.NewReader(payload))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.http.Do(req)
		if err != nil {
			lastErr = err
		} else {
			responseBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			_ = resp.Body.Close()
			if readErr != nil {
				lastErr = readErr
			} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				var apiErr APIError
				apiErr.Status = resp.StatusCode
				if json.Unmarshal(responseBody, &apiErr) != nil {
					apiErr.Code = "BACKEND_ERROR"
					apiErr.Message = strings.TrimSpace(string(responseBody))
				}
				if apiErr.Code == "" {
					apiErr.Code = "BACKEND_ERROR"
				}
				return resp.StatusCode, nil, &apiErr
			} else {
				if out != nil && len(responseBody) != 0 {
					if err := json.Unmarshal(responseBody, out); err != nil {
						return resp.StatusCode, nil, fmt.Errorf("decode backend response: %w", err)
					}
				}
				return resp.StatusCode, resp.Header, nil
			}
		}
		if attempt+1 < attempts {
			delay := time.Duration(attempt+1) * 100 * time.Millisecond
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return 0, nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	return 0, nil, fmt.Errorf("backend request failed after %d attempt(s): %w", attempts, lastErr)
}
