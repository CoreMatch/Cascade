package proxy

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"cascade/internal/i18n"
	"cascade/internal/protocol"
)

const (
	extQueryPrefix            = "~ext~"
	selectionQueryPrefix      = "~sel~"
	invitationStateCapability = "session_invitation_state_v1"
	invitationNonceBytes      = 32
)

var capabilityTokenPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

type preregisterQuery struct {
	capabilities map[string]bool
	selector     string
}

// parsePreregisterQuery separates the reserved capability prefix from any
// route selector. A malformed prefix rejects the connection instead of being
// interpreted as a room code.
func parsePreregisterQuery(raw string) (preregisterQuery, bool) {
	if !strings.HasPrefix(raw, extQueryPrefix) {
		return preregisterQuery{selector: raw}, true
	}
	rest := strings.TrimPrefix(raw, extQueryPrefix)
	tokenPart := rest
	selector := ""
	if index := strings.IndexByte(rest, ' '); index >= 0 {
		tokenPart = rest[:index]
		selector = rest[index+1:]
		if strings.HasPrefix(selector, extQueryPrefix) || selector == "" {
			return preregisterQuery{}, false
		}
	}
	if tokenPart == "" || len(tokenPart) > 256 {
		return preregisterQuery{}, false
	}
	caps := make(map[string]bool)
	for _, token := range strings.Split(tokenPart, ",") {
		if !capabilityTokenPattern.MatchString(token) {
			return preregisterQuery{}, false
		}
		caps[token] = true
	}
	return preregisterQuery{capabilities: caps, selector: selector}, true
}

func selectionReference(selector string) (string, bool) {
	if !strings.HasPrefix(selector, selectionQueryPrefix) {
		return "", false
	}
	value := strings.TrimPrefix(selector, selectionQueryPrefix)
	if !validArenaOpaque(value) {
		return "", false
	}
	return value, true
}

type gyllirSystemHost struct {
	WaitingRoom bool   `json:"waiting_room"`
	NativeRow   bool   `json:"native_row"`
	Label       string `json:"label,omitempty"`
}

type gyllirInvitationState struct {
	V           int               `json:"v"`
	Nonce       string            `json:"nonce"`
	Destination string            `json:"destination"`
	Generation  string            `json:"generation"`
	Revision    int64             `json:"revision"`
	State       string            `json:"state"`
	Code        string            `json:"code,omitempty"`
	LeaseMS     int64             `json:"lease_ms,omitempty"`
	SystemHost  *gyllirSystemHost `json:"system_host,omitempty"`
}

func newInvitationNonce() (string, error) {
	raw := make([]byte, invitationNonceBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func (s *session) startInvitationState(ctx context.Context, destination, generation string) {
	publisher := s.server.gyllir
	if publisher == nil || destination == "" || generation == "" {
		return
	}
	nonce, err := newInvitationNonce()
	if err != nil {
		return
	}
	s.invitationDestination = destination
	s.invitationGeneration = generation
	s.invitationNonce = nonce
	s.invitationStop = make(chan struct{})
	updates := publisher.subscribe()
	go s.relayInvitationState(ctx, publisher, updates)
}

func (s *session) stopInvitationState() {
	if s.invitationStop != nil {
		select {
		case <-s.invitationStop:
		default:
			close(s.invitationStop)
		}
	}
}

func (s *session) relayInvitationState(ctx context.Context, publisher *gyllirPublisher, updates chan gyllirAssignment) {
	defer publisher.unsubscribe(updates)
	stop := s.invitationStop
	stopped := func() bool {
		if ctx.Err() != nil {
			return true
		}
		select {
		case <-stop:
			return true
		default:
			return false
		}
	}
	admitted := func() bool {
		if s.bound.Load() {
			return true
		}
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			if stopped() {
				return false
			}
			if s.bound.Load() {
				return true
			}
			select {
			case <-stop:
				return false
			case <-ctx.Done():
				return false
			case <-ticker.C:
			}
		}
	}
	writeState := func(assignment gyllirAssignment, active bool) bool {
		if stopped() {
			return false
		}
		s.invitationRevision++
		message := gyllirInvitationState{
			V: 1, Nonce: s.invitationNonce, Destination: s.invitationDestination,
			Generation: s.invitationGeneration, Revision: s.invitationRevision,
			State: "cleared",
		}
		if active {
			lease := time.Until(assignment.Expires)
			if lease <= 0 {
				active = false
			} else {
				if lease > 10*time.Minute {
					lease = 10 * time.Minute
				}
				message.State = "active"
				message.Code = assignment.Code
				message.LeaseMS = lease.Milliseconds()
				if message.LeaseMS < 1 {
					message.LeaseMS = 1
				}
			}
		}
		body, err := json.Marshal(message)
		if err != nil || len(body) > 1024 {
			return false
		}
		packet, err := protocol.EncodeSessionInvitationState(body)
		if err != nil {
			return false
		}
		s.writeMu.Lock()
		err = protocol.WritePacket(s.client, packet)
		s.writeMu.Unlock()
		return err == nil
	}
	notifyPrivate := func(code string) bool {
		if stopped() || code == "" {
			return true
		}
		message := i18n.T(s.locale, "invitation.code", code)
		packet, err := protocol.EncodeSystemMessage(message)
		if err != nil {
			return true
		}
		s.writeMu.Lock()
		err = protocol.WritePacket(s.client, packet)
		s.writeMu.Unlock()
		return err == nil
	}
	if !admitted() {
		return
	}
	initial, ok := publisher.assignment(s.invitationDestination)
	lastActive := ok && initial.Code != "" && initial.Expires.After(time.Now())
	var lastCode string
	var lastExpiry time.Time
	if s.invitationCapability {
		if !writeState(initial, lastActive) {
			return
		}
	} else if lastActive {
		if !notifyPrivate(initial.Code) {
			return
		}
		lastCode = initial.Code
		lastExpiry = initial.Expires
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case update := <-updates:
			if update.Destination != s.invitationDestination || update.Generation != s.invitationGeneration {
				continue
			}
			active := update.Code != "" && update.Expires.After(time.Now())
			if s.invitationCapability {
				if active && lastActive && update.Code == lastCode &&
					!update.Expires.After(lastExpiry.Add(time.Second)) {
					continue
				}
				if !active && !lastActive {
					continue
				}
				if !writeState(update, active) {
					return
				}
			} else {
				if !active {
					lastActive = false
					lastCode = ""
					lastExpiry = time.Time{}
					continue
				}
				if lastActive && update.Code == lastCode {
					lastExpiry = update.Expires
					continue
				}
				if !notifyPrivate(update.Code) {
					return
				}
			}
			lastActive = active
			if active {
				lastCode, lastExpiry = update.Code, update.Expires
			} else {
				lastCode, lastExpiry = "", time.Time{}
			}
		}
	}
}
