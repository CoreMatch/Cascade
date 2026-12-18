package proxy

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"time"

	"cascade/internal/backend"
)

// forwardedConnection serializes refreshes and account transitions in the
// same revision sequence. Only the backend control client sends the state.
type forwardedConnection struct {
	mu     sync.Mutex
	last   backend.ForwardedState
	locale string
}

func (f *forwardedConnection) send(ctx context.Context, s *session, renew bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	method, locale := "anonymous", f.locale
	if identity := s.guidanceIdentity.Load(); identity != nil {
		locale = identity.locale
		if s.arenaVerified.Load() {
			method = "enhanced"
		} else if s.server.rdb != nil {
			if uuid, current := s.server.rdb.IsAuthenticated(s.playerID); current && uuid == identity.uuid {
				method = "local"
			}
		}
	}
	now := time.Now()
	if !renew && method == f.last.Method && locale == f.last.Locale && f.last.ExpiresAt.After(now.Add(5*time.Second)) {
		return nil
	}
	host, _, err := net.SplitHostPort(s.client.RemoteAddr().String())
	var playerIP string
	if address, parseErr := netip.ParseAddr(host); err == nil && parseErr == nil && address.Zone() == "" && !address.IsUnspecified() && !address.IsMulticast() {
		playerIP = address.Unmap().String()
	}
	state := backend.ForwardedState{
		PlayerID: s.playerID, Method: method, Locale: locale, ClientIP: playerIP,
		Revision: f.last.Revision + 1, ExpiresAt: now.Add(25 * time.Second).UTC(),
	}
	// Consume the revision locally before sending. A lost response can leave
	// the receiver at that revision even after all transport retries fail.
	f.last.Revision = state.Revision
	update, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := s.backendClient.UpdateForwardedSession(update, s.sessionID, state); err != nil {
		f.last.ExpiresAt = time.Time{}
		return err
	}
	f.last = state
	return nil
}

func (f *forwardedConnection) maintain(ctx context.Context, s *session) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := f.send(ctx, s, true); err != nil && ctx.Err() == nil {
				s.server.logger.Printf("[proxy] backend session state refresh failed: backend=%s session=%s", s.backendClient.ID, s.sessionID)
			}
		}
	}
}
