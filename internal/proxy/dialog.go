package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"math"

	"cascade/internal/protocol"
)

// dialogState is owned by session.writeMu. Rewrite both issuers' IDs into
// one sequence so a reply can only match the dialog visible to the client.
type dialogState struct {
	serial  int32
	current int32
	backend int32
	proxy   bool
}

func (d *dialogState) open(proxy bool, backend int32) int32 {
	if d.serial == math.MaxInt32 {
		d.current = 0
		return 0
	}
	d.serial++
	d.current, d.backend, d.proxy = d.serial, backend, proxy
	return d.current
}

func (d *dialogState) consume(id int32) (proxy bool, backend int32, ok bool) {
	if id == 0 || id != d.current {
		return false, 0, false
	}
	d.current = 0
	return d.proxy, d.backend, true
}

func (s *session) forwardBackendDialog(packet protocol.Packet) error {
	id, err := protocol.InputPromptReplyID(packet.Body)
	if err != nil || packet.Body[0] != 1 {
		return errors.New("invalid backend input dialog")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if (s.server.cfg.RequireChatSignIn && s.guidanceIdentity.Load() == nil) ||
		(s.dialogs.current != 0 && s.dialogs.proxy) {
		return nil
	}
	mapped := s.dialogs.open(false, id)
	if mapped == 0 {
		return errors.New("dialog ID space exhausted")
	}
	binary.BigEndian.PutUint32(packet.Body[1:5], uint32(mapped))
	return protocol.WritePacket(s.client, packet)
}

func (s *session) routeDialogReply(ctx context.Context, packet protocol.Packet) (protocol.Packet, bool) {
	id, err := protocol.InputPromptReplyID(packet.Body)
	if err != nil {
		return packet, true
	}
	s.writeMu.Lock()
	isProxy, original, accepted := s.dialogs.consume(id)
	s.writeMu.Unlock()
	if !accepted {
		return packet, true
	}
	if isProxy {
		s.handleInputReply(ctx, packet.Body)
		return packet, true
	}
	if s.server.cfg.RequireChatSignIn && !s.authCacheCurrent() {
		return packet, true
	}
	binary.BigEndian.PutUint32(packet.Body[1:5], uint32(original))
	return packet, false
}
