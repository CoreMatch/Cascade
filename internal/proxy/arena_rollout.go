package proxy

import (
	"crypto/tls"
	"sync"
)

type arenaRollout struct {
	mu          sync.Mutex
	negotiating bool
	publishing  bool
	active      int
}

func (r *arenaRollout) snapshot() (negotiating, publishing bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.negotiating, r.publishing
}

func (s *Server) arenaTLSForConnection() *tls.Config {
	r := &s.arenaRollout
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.negotiating {
		return nil
	}
	r.active++
	return s.arenaTLS
}

func (s *Server) finishArenaConnection() {
	r := &s.arenaRollout
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active--
}

// WithdrawArenaLobby stops initial admission while letting admitted players transfer.
func (s *Server) WithdrawArenaLobby() {
	r := &s.arenaRollout
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publishing = false
}

// StopArenaNegotiation refuses to stop before withdrawal or while TLS sockets
// are active. Stock sockets are never counted or closed by either transition.
func (s *Server) StopArenaNegotiation() (stopped bool, active int) {
	r := &s.arenaRollout
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.publishing || r.active != 0 {
		return false, r.active
	}
	r.negotiating = false
	return true, 0
}

func (s *Server) ArenaLobbyRoutes() (ports []int, enhanced, published bool) {
	negotiating, publishing := s.arenaRollout.snapshot()
	if !negotiating {
		return nil, false, false
	}
	ports, enhanced = s.liveArenaTransferPorts()
	return ports, enhanced, publishing && enhanced
}
