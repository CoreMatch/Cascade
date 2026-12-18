package proxy

import (
	"crypto/rand"
	"time"

	"cascade/internal/plugin"
)

type lobbyArrival struct {
	ref         string
	authVersion string
	expires     time.Time
}

func (s *session) maybeEmitLobbyReady() {
	hub := s.server.plugins
	if s.ended.Load() || s.entryCommitted.Load() || s.lobbyReady.Load() != nil ||
		!s.initialLobby || !s.readAdmission || s.movement != nil || s.hostedEntry != nil ||
		s.publicationIngress != nil || s.backendClient == nil || s.backendClient.ID != s.server.cfg.DefaultBackendID ||
		s.server.mcaRouter != nil || !hub.HasLobbyReadyRecipient("") {
		return
	}
	room := s.admittedRoom.Load()
	identity := s.currentTransferIdentity()
	if room == nil || identity == nil || identity.uuid == "" || identity.version == "" {
		return
	}
	arrival := &lobbyArrival{ref: rand.Text(), authVersion: identity.version, expires: time.Now().Add(30 * time.Second)}
	if !s.lobbyReady.CompareAndSwap(nil, arrival) {
		return
	}
	hub.EmitLobbyReady(plugin.LobbyReady{
		SessionID: s.sessionID, ArrivalRef: arrival.ref, BackendID: s.backendClient.ID, RoomCode: *room,
		AccountID: identity.uuid, ExpiresAt: arrival.expires.UTC(),
	})
}

func (s *session) validLobbyArrival(ref string, identity *guidanceIdentity) bool {
	arrival := s.lobbyReady.Load()
	return identity != nil && arrival != nil && arrival.ref == ref && arrival.authVersion == identity.version &&
		time.Now().Before(arrival.expires)
}
