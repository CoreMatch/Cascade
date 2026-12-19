package backend

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const hostedTunnelProtocol = "cascade-hosted-v1"

func (c *Client) SupportsHostedTunnel() bool { return c.hostedTunnel.Load() }

func (c *Client) NewTunneledHostedClient(room HostedRoom, commandCutover bool) (*Client, error) {
	if !c.SupportsHostedTunnel() || c.tlsConfig == nil || room.BackendID == "" || room.CreatedAt.IsZero() {
		return nil, errors.New("hosted room requires a pinned manager tunnel")
	}
	manager, err := url.Parse(c.ControlURL)
	if err != nil || manager.Scheme != "https" || manager.User != nil || manager.Hostname() == "" ||
		manager.Path != "" || manager.RawQuery != "" || manager.Fragment != "" {
		return nil, errors.New("invalid hosted manager tunnel endpoint")
	}
	dial := func(ctx context.Context, channel string) (net.Conn, error) {
		return c.dialHostedTunnel(ctx, manager, room, channel)
	}
	transport := &http.Transport{
		DialContext:         func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx, "control") },
		IdleConnTimeout:     30 * time.Second,
		MaxIdleConnsPerHost: 2,
	}
	child := &Client{
		ID: room.BackendID, ControlURL: "http://hosted.invalid", Transport: TransportMTLS,
		http:           &http.Client{Transport: transport, Timeout: 4 * time.Second},
		hostedGameDial: func(ctx context.Context) (net.Conn, error) { return dial(ctx, "game") },
	}
	if commandCutover {
		child.commandCatalog = PlayerCatalogDigest
	}
	return child, nil
}

func (c *Client) dialHostedTunnel(ctx context.Context, manager *url.URL, room HostedRoom, channel string) (net.Conn, error) {
	port := manager.Port()
	if port == "" {
		port = "443"
	}
	tlsConfig := c.tlsConfig.Clone()
	tlsConfig.ServerName = manager.Hostname()
	tlsConfig.NextProtos = []string{"http/1.1"}
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 3 * time.Second}, Config: tlsConfig}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(manager.Hostname(), port))
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = conn.Close()
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, manager.String()+"/v1/hosted-rooms/"+url.PathEscape(room.BackendID)+"/tunnel/"+channel, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Upgrade", hostedTunnelProtocol)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("X-Cascade-Room-Created-At", room.CreatedAt.UTC().Format(time.RFC3339Nano))
	if err := req.Write(conn); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, req)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusSwitchingProtocols || !strings.EqualFold(response.Header.Get("Upgrade"), hostedTunnelProtocol) ||
		!strings.EqualFold(response.Header.Get("Connection"), "upgrade") {
		return nil, fmt.Errorf("hosted manager rejected %s tunnel (HTTP %d)", channel, response.StatusCode)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	if !stop() {
		return nil, ctx.Err()
	}
	keep = true
	return &hostedTunnelConn{Conn: conn, reader: reader}, nil
}

type hostedTunnelConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *hostedTunnelConn) Read(dst []byte) (int, error) { return c.reader.Read(dst) }
