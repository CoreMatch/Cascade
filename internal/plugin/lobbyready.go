package plugin

import (
	"encoding/json"
	"time"
)

func (h *Hub) HasLobbyReadyRecipient(principal string) bool {
	if h == nil {
		return false
	}
	for _, p := range h.plugins {
		if p.entry.LobbyReady && (principal == "" || principal == p.entry.TransferPrincipal) &&
			p.matchesTransferRecipient(p.entry.TransferPrincipal) {
			if _, ok := p.negotiatedFor(EventLobbyReady); ok {
				return true
			}
		}
	}
	return false
}

type LobbyReady struct {
	SessionID  string    `json:"sourceSessionId"`
	ArrivalRef string    `json:"lobbyArrivalRef"`
	BackendID  string    `json:"backendId"`
	RoomCode   string    `json:"roomCode"`
	AccountID  string    `json:"coreAccountUuid"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

func (h *Hub) EmitLobbyReady(event LobbyReady) {
	now := time.Now()
	for _, p := range h.plugins {
		principal := p.entry.TransferPrincipal
		if !p.entry.LobbyReady || !p.matchesTransferRecipient(principal) {
			continue
		}
		if _, ok := p.negotiatedFor(EventLobbyReady); !ok {
			continue
		}
		eventID := newEventID(now)
		body, err := json.Marshal(struct {
			EventID      string     `json:"eventId"`
			Event        string     `json:"event"`
			EventVersion int        `json:"eventVersion"`
			OccurredAt   time.Time  `json:"occurredAt"`
			Proxy        ProxyInfo  `json:"proxy"`
			Arrival      LobbyReady `json:"arrival"`
		}{eventID, EventLobbyReady, emitVersion, now.UTC(), h.proxy, event})
		if err == nil {
			p.enqueue(outboxRecord{EventID: eventID, Event: EventLobbyReady, Body: string(body),
				EnqueuedAtMs: now.UnixMilli(), Recipient: principal, DeadlineMs: event.ExpiresAt.UnixMilli()})
		}
	}
}
