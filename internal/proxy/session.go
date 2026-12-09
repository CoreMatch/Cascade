package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cascade/internal/backend"
	"cascade/internal/i18n"
	"cascade/internal/plugin"
	"cascade/internal/protocol"
)

type session struct {
	server        *Server
	client        net.Conn
	backend       net.Conn
	backendClient *backend.Client
	sessionID     string
	writeMu       *sync.Mutex
	playerID      string
	playerName    string
	haUserUUID    string
	authenticated bool
	locale        string
	chatMessages  []time.Time
	bound         atomic.Bool
	// routeOnce guarantees the MCA assignment query runs at most once per
	// session even though it can be triggered from two places (identity
	// binding with restored auth, and a successful /login or /claim).
	routeOnce atomic.Bool
}

func (s *session) run(ctx context.Context) {
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, 2)
	go func() { errs <- s.clientToBackend(sessionCtx) }()
	go func() { errs <- s.backendToClient(sessionCtx) }()
	healthInterval := time.Duration(s.server.cfg.HealthIntervalSec) * time.Second
	if healthInterval <= 0 {
		healthInterval = 5 * time.Second
	}
	healthTicker := time.NewTicker(healthInterval)
	defer healthTicker.Stop()
	done := false
	var firstErr error
	for !done {
		select {
		case <-ctx.Done():
			done = true
		case err := <-errs:
			if firstErr == nil {
				firstErr = err
			}
			done = true
		case <-healthTicker.C:
			if !s.server.directory.BackendHealthy(s.backendClient.ID) {
				s.kick("Backend unavailable")
				done = true
			}
		}
	}
	if firstErr != nil {
		s.server.logger.Printf("[proxy] session %s (backend %s, player %s) ended: %v",
			s.sessionID, s.backendClient.ID, s.playerID, firstErr)
	}
	cancel()
	_ = s.client.Close()
	_ = s.backend.Close()
}

func (s *session) clientToBackend(ctx context.Context) error {
	for {
		if deadline, ok := ctx.Deadline(); ok {
			_ = s.client.SetReadDeadline(deadline)
		} else if s.server.cfg.ReadTimeoutSec > 0 {
			_ = s.client.SetReadDeadline(time.Now().Add(time.Duration(s.server.cfg.ReadTimeoutSec) * time.Second))
		}
		packet, raw, err := protocol.ReadPacketRaw(s.client)
		if err != nil {
			return err
		}
		s.trace("c->b", packet.Type, len(raw))
		if packet.Type == protocol.TypeRegisterPlayer {
			if s.bound.Load() {
				return errors.New("duplicate player registration packet")
			}
			if err := s.bindRegisteredPlayer(ctx, packet.Body); err != nil {
				s.logBindFailure(err)
				s.kick("Player identity could not be verified")
				return err
			}
			s.bound.Store(true)
			s.emitPlayerRegistered()
			s.maybeRouteToMatch(ctx)
		} else if !s.bound.Load() {
			return errors.New("client sent game data before identity binding")
		}
		if packet.Type == protocol.TypeChatReceive && s.handleAuthChat(ctx, packet.Body) {
			continue
		}
		if err := writeFull(s.backend, raw); err != nil {
			return err
		}
	}
}

func (s *session) backendToClient(ctx context.Context) error {
	for {
		if s.server.cfg.ReadTimeoutSec > 0 {
			_ = s.backend.SetReadDeadline(time.Now().Add(time.Duration(s.server.cfg.ReadTimeoutSec) * time.Second))
		}
		packet, raw, err := protocol.ReadPacketRaw(s.backend)
		if err != nil {
			return err
		}
		s.trace("b->c", packet.Type, len(raw))
		if !s.bound.Load() && packet.Type != protocol.TypePreregister {
			return errors.New("backend sent game data before identity binding")
		}
		s.writeMu.Lock()
		err = writeFull(s.client, raw)
		s.writeMu.Unlock()
		if err != nil {
			return err
		}
	}
}

// trace 是临时 E2E 诊断: CASCADE_TRACE=1 时逐包记录方向/类型/长度.
func (s *session) trace(dir string, ptype int32, n int) {
	if os.Getenv("CASCADE_TRACE") == "" {
		return
	}
	s.server.logger.Printf("[trace] session %s %s type=%d len=%d",
		s.sessionID[:8], dir, ptype, n)
}

func (s *session) bindRegisteredPlayer(ctx context.Context, body []byte) error {
	name, playerID, err := protocol.DecodeRegister(body)
	if err != nil {
		return fmt.Errorf("decode player registration: %w", err)
	}
	if playerID == "" {
		return errors.New("empty game player ID")
	}
	s.playerID = playerID
	s.playerName = name
	s.locale = i18n.LangEN
	if s.server.db != nil {
		if err := s.server.db.CreateProxyBinding(playerID, name); err != nil {
			return fmt.Errorf("create player binding: %w", err)
		}
		if locale, err := s.server.db.GetLang(playerID); err == nil {
			s.locale = locale
		}
	}
	s.restoreAuth()
	token, err := s.server.signer.Sign(s.backendClient.ID, s.sessionID, playerID, time.Now())
	if err != nil {
		return err
	}
	bindCtx, cancel := context.WithTimeout(ctx, time.Duration(s.server.cfg.PendingSessionTimeoutSec)*time.Second)
	defer cancel()
	if err := s.backendClient.BindIdentity(bindCtx, s.sessionID, token); err != nil {
		return fmt.Errorf("bind backend session identity: %w", err)
	}
	return nil
}

// logBindFailure records why a player's identity binding failed. Only the
// session ID, target backend, and an error summary are logged; the JWT,
// player identity fields, and key material must never appear here.
func (s *session) logBindFailure(err error) {
	var apiErr *backend.APIError
	if errors.As(err, &apiErr) {
		detail := apiErr.Message
		if len(detail) > 256 {
			detail = detail[:256] + "..."
		}
		s.server.logger.Printf("[proxy] ERROR identity binding failed: session=%s backend=%s http_status=%d code=%s detail=%q",
			s.sessionID, s.backendClient.ID, apiErr.Status, apiErr.Code, detail)
		return
	}
	s.server.logger.Printf("[proxy] ERROR identity binding failed: session=%s backend=%s reason=%v",
		s.sessionID, s.backendClient.ID, err)
}

func (s *session) restoreAuth() {
	if s.server.rdb == nil || s.server.db == nil {
		return
	}
	if uuid, ok := s.server.rdb.IsAuthenticated(s.playerID); ok && uuid != "" {
		if binding, err := s.server.db.GetBindingByGameUUID(s.playerID); err == nil && binding != nil &&
			(!s.server.cfg.RequireChatSignIn || (binding.CBH == 1 && binding.HAUserUUID == uuid)) {
			s.haUserUUID = uuid
			s.authenticated = true
		}
	}
}

func (s *session) handleAuthChat(ctx context.Context, body []byte) bool {
	message, err := protocol.DecodeChatReceive(body)
	gated := s.server.cfg.RequireChatSignIn
	if err != nil {
		return gated
	}

	command, args := cascadeCommand(message)
	accountCommand := command == "login" || command == "claim"
	if gated {
		if s.authenticated {
			uuid, active := s.server.rdb.IsAuthenticated(s.playerID)
			if !active || uuid != s.haUserUUID {
				s.authenticated, s.haUserUUID = false, ""
			}
		}
		if !s.authenticated && !accountCommand {
			s.replySignInGuidance()
			return true
		}
	}

	switch command {
	case "login", "claim", "whoami", "lang", "goto", "rooms":
	default:
		return false
	}
	rateLimit := s.server.cfg.ChatRateLimit
	if rateLimit > 0 && !s.allowCommand(rateLimit) {
		s.reply(i18n.T(s.locale, "msg.rate_limit"))
	} else {
		switch command {
		case "login":
			s.commandLogin(ctx, args)
		case "claim":
			s.commandClaim(ctx, args)
		case "whoami":
			s.commandWhoAmI()
		case "lang":
			s.commandLang(args)
		case "goto":
			s.commandGoto(args)
		case "rooms":
			s.commandRooms()
		}
	}
	if gated && accountCommand && !s.authenticated {
		s.replySignInGuidance()
	}
	return true
}

func cascadeCommand(message string) (string, []string) {
	if !strings.HasPrefix(message, "/") {
		return "", nil
	}
	token, arguments := message[1:], ""
	if separator := strings.IndexAny(token, " \t"); separator >= 0 {
		token, arguments = token[:separator], token[separator+1:]
	}
	for i := 0; i < len(token); i++ {
		if token[i] >= 128 {
			return "", nil
		}
	}
	token = strings.ToLower(token)
	token = strings.TrimPrefix(token, "cascade:")
	return token, strings.Fields(arguments)
}

func (s *session) replySignInGuidance() {
	s.reply(i18n.T(s.locale, "msg.chat_sign_in", s.server.cfg.ChatRegistrationURL))
}

func (s *session) activateSignIn(uuid string) bool {
	if s.server.rdb != nil {
		if err := s.server.rdb.SetAuthenticated(s.playerID, uuid, 24*time.Hour); err != nil && s.server.cfg.RequireChatSignIn {
			s.reply(i18n.T(s.locale, "msg.auth_failed_service"))
			return false
		}
	}
	s.haUserUUID, s.authenticated = uuid, true
	return true
}

func (s *session) allowCommand(limit int) bool {
	now := time.Now()
	cutoff := now.Add(-time.Second)
	valid := s.chatMessages[:0]
	for _, sentAt := range s.chatMessages {
		if sentAt.After(cutoff) {
			valid = append(valid, sentAt)
		}
	}
	s.chatMessages = valid
	if len(s.chatMessages) >= limit {
		return false
	}
	s.chatMessages = append(s.chatMessages, now)
	return true
}

func (s *session) commandLogin(ctx context.Context, args []string) {
	if len(args) != 2 {
		s.reply(i18n.T(s.locale, "msg.login_usage"))
		return
	}
	if s.server.auth == nil {
		s.reply(i18n.T(s.locale, "msg.ha_not_configured"))
		return
	}
	if s.authenticated {
		s.reply(i18n.T(s.locale, "msg.already_authenticated"))
		return
	}
	user, err := s.server.auth.VerifyCredentials(args[0], args[1])
	if err != nil {
		s.reply(i18n.T(s.locale, "msg.auth_failed_service"))
		return
	}
	if user == nil {
		s.reply(i18n.T(s.locale, "msg.auth_failed_creds"))
		return
	}
	if s.server.db == nil {
		s.reply(i18n.T(s.locale, "msg.claim_bind_failed", "database unavailable"))
		return
	}
	if err := s.server.db.ClaimBinding(s.playerID, user.UUID); err != nil {
		s.reply(i18n.T(s.locale, "msg.claim_bind_failed", i18n.T(s.locale, "msg.auth_failed_service")))
		return
	}
	if !s.activateSignIn(user.UUID) {
		return
	}
	s.reply(i18n.T(s.locale, "msg.auth_success", user.Username))
	s.maybeRouteToMatch(ctx)
}

func (s *session) commandClaim(ctx context.Context, args []string) {
	if len(args) != 2 {
		s.reply(i18n.T(s.locale, "msg.claim_usage"))
		return
	}
	if s.server.auth == nil {
		s.reply(i18n.T(s.locale, "msg.ha_not_configured"))
		return
	}
	if s.server.db == nil {
		s.reply(i18n.T(s.locale, "msg.claim_not_found"))
		return
	}
	binding, err := s.server.db.GetBindingByGameUUID(s.playerID)
	if err != nil || binding == nil {
		s.reply(i18n.T(s.locale, "msg.claim_not_found"))
		return
	}
	if binding.CBH == 1 {
		s.reply(i18n.T(s.locale, "msg.claim_already"))
		return
	}
	password, email := args[0], args[1]
	if len(password) < 6 {
		s.reply(i18n.T(s.locale, "msg.claim_pwd_too_short"))
		return
	}
	result, err := s.server.auth.Register(email, s.playerName, password)
	if err != nil {
		s.reply(i18n.T(s.locale, "msg.auth_failed_service"))
		return
	}
	if err := s.server.db.ClaimBinding(s.playerID, result.UUID); err != nil {
		s.reply(i18n.T(s.locale, "msg.claim_bind_failed", i18n.T(s.locale, "msg.auth_failed_service")))
		return
	}
	if !s.activateSignIn(result.UUID) {
		return
	}
	s.reply(i18n.T(s.locale, "msg.claim_success"))
	s.reply(i18n.T(s.locale, "msg.claim_remember"))
	s.maybeRouteToMatch(ctx)
}

func (s *session) commandWhoAmI() {
	if s.server.auth == nil {
		s.reply(i18n.T(s.locale, "msg.ha_not_configured"))
		return
	}
	if s.authenticated {
		s.reply(i18n.T(s.locale, "msg.whoami_authenticated"))
		s.reply(i18n.T(s.locale, "msg.whoami_uuid", s.haUserUUID))
		return
	}
	s.reply(i18n.T(s.locale, "msg.whoami_guest"))
	s.reply(i18n.T(s.locale, "msg.whoami_hint"))
}

func (s *session) commandLang(args []string) {
	if len(args) == 0 {
		s.reply(i18n.T(s.locale, "msg.usage.lang"))
		return
	}
	switch strings.ToLower(args[0]) {
	case "en", "zh":
	default:
		s.reply(i18n.T(s.locale, "msg.usage.lang"))
		return
	}
	locale := i18n.NormalizeLang(args[0])
	s.locale = locale
	if s.server.db != nil {
		_ = s.server.db.SetLang(s.playerID, locale)
	}
	s.reply(i18n.T(s.locale, "msg.lang_changed"))
}

// commandGoto steers the client to another sub-server's lobby. It resolves the
// room code to its owning backend and sends PACKET_RECONNECT_TO pointing at that
// backend's Cascade jump port — never the backend's real address (backends stay
// private; Cascade is the only public ingress). The vanilla client follows the
// reconnect, and the jump-port listener routes the new connection straight to the
// target backend regardless of the room code it (re)sends.
func (s *session) commandGoto(args []string) {
	if len(args) == 0 {
		s.reply(i18n.T(s.locale, "msg.usage.goto"))
		return
	}
	if strings.TrimSpace(s.server.cfg.PublicGameHost) == "" {
		s.reply(i18n.T(s.locale, "msg.jump_disabled"))
		return
	}
	code := strings.ToUpper(strings.TrimSpace(args[0]))
	client, err := s.server.directory.RouteRoom(code)
	if err != nil {
		s.reply(i18n.T(s.locale, "msg.goto_not_found", args[0]))
		return
	}
	jumpPort := s.server.jumpPortFor(client.ID)
	if jumpPort <= 0 {
		s.reply(i18n.T(s.locale, "msg.goto_no_jump", args[0]))
		return
	}
	s.reply(i18n.T(s.locale, "msg.goto_ok", code))
	target := fmt.Sprintf("%s:%d", s.server.cfg.PublicGameHost, jumpPort)
	s.server.logger.Printf("[proxy] session %s goto %s -> %s", s.sessionID, code, target)
	packet := protocol.EncodeReconnect(target)
	s.writeMu.Lock()
	_ = protocol.WritePacket(s.client, packet)
	s.writeMu.Unlock()
}

// commandRooms lists the rooms currently owned by healthy backends, so a player
// in the lobby can see which sub-servers they can /goto.
func (s *session) commandRooms() {
	rooms := s.server.directory.SnapshotRooms()
	if len(rooms) == 0 {
		s.reply(i18n.T(s.locale, "msg.rooms_empty"))
		return
	}
	s.reply(i18n.T(s.locale, "msg.rooms_header"))
	for _, room := range rooms {
		s.reply(i18n.T(s.locale, "msg.rooms_line", room.Code, room.Title, room.Players, room.MaxPlayers))
	}
}

func (s *session) reply(message string) {
	packet, err := protocol.EncodeSystemMessage(message)
	if err != nil {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = protocol.WritePacket(s.client, packet)
}

func (s *session) kick(reason string) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.client.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
	_ = protocol.WritePacket(s.client, protocol.EncodeKick(reason))
}

// emitPlayerRegistered notifies subscribed plugins that identity binding
// completed (observe tier: best-effort, never blocks the session).
func (s *session) emitPlayerRegistered() {
	if s.server.plugins == nil {
		return
	}
	s.server.plugins.EmitPlayerRegistered(s.pluginPlayerInfo(), s.backendClient.ID)
}

// pluginPlayerInfo builds the player block of plugin event envelopes from
// the session state at call time.
func (s *session) pluginPlayerInfo() plugin.PlayerInfo {
	return plugin.PlayerInfo{
		PlayerID:      s.playerID,
		Name:          s.playerName,
		Authenticated: s.authenticated,
		HAUserUUID:    s.haUserUUID,
	}
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}
