package plugin

import (
	"encoding/json"
	"time"

	"cascade/internal/transfer"
)

func (p *Plugin) matchesTransferRecipient(principal string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.disabled && p.ready && p.entry.TransferPrincipal == principal &&
		p.manifest != nil && p.manifest.ID == principal
}

// EmitTransferCompleted notifies the requesting principal's configured
// plugin. The receipt API stays authoritative if delivery is unavailable.
func (h *Hub) EmitTransferCompleted(principal string, receipt transfer.Receipt) {
	if principal == "" {
		return
	}
	switch receipt.State {
	case "admitted", "failed", "expired":
	default:
		return
	}
	for _, p := range h.plugins {
		if !p.matchesTransferRecipient(principal) {
			continue
		}
		if _, ok := p.negotiatedFor(EventTransferCompleted); !ok {
			return
		}
		now := time.Now()
		eventID := newEventID(now)
		body, err := json.Marshal(struct {
			EventID      string           `json:"eventId"`
			Event        string           `json:"event"`
			EventVersion int              `json:"eventVersion"`
			OccurredAt   time.Time        `json:"occurredAt"`
			Proxy        ProxyInfo        `json:"proxy"`
			Receipt      transfer.Receipt `json:"receipt"`
		}{eventID, EventTransferCompleted, emitVersion, now.UTC(), h.proxy, receipt})
		if err == nil {
			p.enqueue(outboxRecord{EventID: eventID, Event: EventTransferCompleted, Body: string(body),
				EnqueuedAtMs: now.UnixMilli(), Recipient: principal, DeadlineMs: now.Add(time.Minute).UnixMilli()})
		}
		return
	}
}
