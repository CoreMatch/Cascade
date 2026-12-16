package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"time"

	"cascade/internal/config"
)

const arenaIngressTimeout = 5 * time.Second

type arenaIngressStream struct {
	net.Conn
	reader *bufio.Reader
}

func (c arenaIngressStream) Read(p []byte) (int, error) { return c.reader.Read(p) }

func newArenaTLS(cfg config.RWArenaConfig) (*tls.Config, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	if cfg.Certificate == "" || cfg.PrivateKey == "" {
		return nil, errors.New("rw_arena requires a TLS certificate and private key")
	}
	pair, err := tls.LoadX509KeyPair(cfg.Certificate, cfg.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("load rw_arena TLS certificate: %w", err)
	}
	return &tls.Config{
		MinVersion:             tls.VersionTLS12,
		Certificates:           []tls.Certificate{pair},
		SessionTicketsDisabled: true,
	}, nil
}

// classifyArenaIngress never retries a failed TLS connection as stock. Stock
// preregistration starts with a big-endian bounded frame length, whose high
// byte is at most 3, unlike the 0x16 of a TLS handshake record.
func classifyArenaIngress(ctx context.Context, conn net.Conn, cfg *tls.Config, deadline time.Time) (net.Conn, bool, error) {
	return classifyArenaIngressWithTLS(ctx, conn, func() *tls.Config { return cfg }, deadline)
}

// The boolean is true once a TLS handshake is reserved, including handshake failures.
func classifyArenaIngressWithTLS(ctx context.Context, conn net.Conn, selectTLS func() *tls.Config, deadline time.Time) (net.Conn, bool, error) {
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, false, err
	}
	unblock := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer unblock()

	reader := bufio.NewReaderSize(conn, 32)
	stream := arenaIngressStream{Conn: conn, reader: reader}
	first, err := reader.Peek(1)
	if err != nil {
		return nil, false, err
	}
	switch first[0] {
	case 0, 1, 2, 3:
		if _, err := reader.Peek(8); err != nil {
			return nil, false, err
		}
		return stream, false, nil
	case 0x16:
		cfg := selectTLS()
		if cfg == nil {
			return nil, false, errors.New("enhanced negotiation disabled")
		}
		secure := tls.Server(stream, cfg)
		if err := secure.HandshakeContext(ctx); err != nil {
			return nil, true, err
		}
		return secure, true, nil
	default:
		return nil, false, errors.New("unrecognized game protocol")
	}
}
