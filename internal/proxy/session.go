package proxy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cascade/internal/backend"
	"cascade/internal/database"
	"cascade/internal/i18n"
	"cascade/internal/plugin"
	"cascade/internal/protocol"
	"cascade/internal/transfer"
)

type session struct {
	server                   *Server
	client                   net.Conn
	backend                  net.Conn
	backendClient            *backend.Client
	sessionID                string
	writeMu                  *sync.Mutex
	playerID                 string
	playerName               string
	haUserUUID               string
	authenticated            bool
	locale                   string
	chatMessages             []time.Time
	expectedRoom             string
	expectedRoomCreatedAt    time.Time
	publicationIngress       *publicationIngress
	hostedEntry              *hostedTicket
	hostedTarget             *hostedRoom
	arenaAdmission           *arenaAdmission
	nativePlayerID           string
	arenaServerUUID          string
	nativeServerUUIDVerified atomic.Bool
	observedNativeServerUUID atomic.Pointer[string]
	arenaVerified            atomic.Bool
	bound                    atomic.Bool
	guidanceIdentity         atomic.Pointer[guidanceIdentity]
	forwarded                *forwardedConnection
	admittedRoom             atomic.Pointer[string]
	readAdmission            bool
	lobbyReady               atomic.Pointer[lobbyArrival]
	interactiveAuthStage     authPromptStage
	interactiveAuthValue     string
	lobbyRoomChooser         bool
	initialLobby             bool
	avalonLobby              bool
	avalonPrompt             int32
	roomPromptOpen           bool
	lobbyPage                int
	promptID                 int32
	dialogs                  dialogState
	entryCommitted           atomic.Bool
	ended                    atomic.Bool
	movement                 *transferRecord
	invitationCapability     bool
	invitationDestination    string
	invitationGeneration     string
	invitationNonce          string
	invitationRevision       int64
	invitationStop           chan struct{}
}

func (s *session) run(ctx context.Context) {
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer s.stopInvitationState()
	type endedStream struct {
		err     error
		backend bool
	}
	errs := make(chan endedStream, 2)
	go func() { errs <- endedStream{err: s.clientToBackend(sessionCtx)} }()
	go func() { errs <- endedStream{err: s.backendToClient(sessionCtx), backend: true} }()
	returnToLobby := false
	if s.server.cfg.RequireChatSignIn || s.readAdmission {
		go s.waitForBattleroom(sessionCtx)
	}
	healthInterval := time.Duration(s.server.cfg.HealthIntervalSec) * time.Second
	if healthInterval <= 0 {
		healthInterval = 5 * time.Second
	}
	healthTicker := time.NewTicker(healthInterval)
	defer healthTicker.Stop()
	done := false
	var firstErr error
	var hostedClosing <-chan struct{}
	if room := s.activeHostedRoom(); room != nil {
		hostedClosing = room.done
	}
	for !done {
		select {
		case <-ctx.Done():
			done = true
		case <-hostedClosing:
			returnToLobby = true
			done = true
		case stream := <-errs:
			firstErr = stream.err
			returnToLobby = stream.backend
			done = true
		case <-healthTicker.C:
			if s.activeHostedRoom() == nil && !s.server.directory.BackendHealthy(s.backendClient.ID) {
				s.kick("Backend unavailable")
				done = true
			}
		}
	}
	if s.shouldReturnFromHostedRoom(returnToLobby, ctx.Err() == nil) {
		returnCtx, finishReturn := context.WithTimeout(ctx, 3*time.Second)
		s.returnFromHostedRoom(returnCtx)
		finishReturn()
	}
	s.server.transfers.remove(s)
	s.logSessionEnd(firstErr)
	cancel()
	_ = s.client.Close()
	_ = s.backend.Close()
}

// shouldReturnFromHostedRoom rejects an automatic return after this session
// has already committed to an outgoing transfer. The backend may close first
// while the player handles the native disconnect, but the new session owns
// the return and a second redirect would form a loop.
func (s *session) activeHostedRoom() *hostedRoom {
	if s.hostedEntry != nil && s.hostedEntry.room != nil {
		return s.hostedEntry.room
	}
	return s.hostedTarget
}

func (s *session) inHostedSession() bool {
	return s.hostedEntry != nil || s.hostedTarget != nil
}

func (s *session) shouldReturnFromHostedRoom(returnToLobby, active bool) bool {
	return returnToLobby && active && s.activeHostedRoom() != nil && s.bound.Load() &&
		!s.entryCommitted.Load() && (s.movement == nil || s.admittedRoom.Load() != nil)
}

func (s *session) clientToBackend(ctx context.Context) error {
	for {
		if deadline, ok := ctx.Deadline(); ok {
			_ = s.client.SetReadDeadline(deadline)
		} else if s.server.cfg.ReadTimeoutSec > 0 {
			readTimeout := s.server.cfg.ReadTimeoutSec
			// Avalon keeps relay input prompts alive for up to five minutes.
			// Match that window while the native credential dialog is active.
			if (s.interactiveAuthStage != authPromptIdle || s.roomPromptOpen) && readTimeout < 300 {
				readTimeout = 300
			}
			_ = s.client.SetReadDeadline(time.Now().Add(time.Duration(readTimeout) * time.Second))
		}
		packet, raw, err := protocol.ReadPacketRaw(s.client)
		if err != nil {
			return err
		}
		s.trace("c->b", packet.Type, len(raw))
		if packet.Type == protocol.TypeSessionInvitationState {
			// The extension is server-to-client only. Never forward client bytes.
			continue
		}
		if packet.Type == protocol.TypeRegisterPlayer {
			if s.bound.Load() {
				return errors.New("duplicate player registration packet")
			}
			if s.expectedNativeServerUUID() != "" && !s.nativeServerUUIDVerified.Load() {
				return errors.New("registration arrived before backend server UUID verification")
			}
			projected, err := s.projectArmorialRegistration(packet)
			if err != nil {
				s.kick("Player identity could not be verified")
				return err
			}
			if err := s.bindRegisteredPlayer(ctx, projected.Body); err != nil {
				s.logBindFailure(err)
				if s.movement != nil {
					s.kick(s.server.transferFailureMessage(s.arenaAdmission != nil))
				} else {
					s.kick("Player identity could not be verified")
				}
				return err
			}
			// A backend may answer as soon as a successful registration is
			// forwarded. Publish the completed identity bind before that write.
			s.bound.Store(true)
			if s.movement != nil {
				s.server.transfers.advance(s.movement, "redirected", "bound")
			}
			if s.forwarded != nil {
				go s.forwarded.maintain(ctx, s)
			}
			if projectedErr := s.forwardArmorialRegistration(projected); projectedErr != nil {
				return projectedErr
			}
			s.emitPlayerRegistered()
			if s.server.cfg.RequireChatSignIn && !s.authenticated {
				s.beginInteractiveAuth()
			} else if s.movement == nil || !s.movement.returnToLobby {
				s.beginLobbySelection(ctx)
			}
			s.maybeEmitLobbyReady()
			if s.isArmorial() {
				continue
			}
		} else if !s.bound.Load() {
			return errors.New("client sent game data before identity binding")
		}
		if packet.Type == protocol.TypeDisconnect && s.inHostedSession() {
			// A native client may leave its socket open after declaring that it has left.
			// Stop the hosted session promptly so a departing creator closes the room.
			_ = s.backend.SetWriteDeadline(time.Now().Add(time.Second))
			return writeFull(s.backend, raw)
		}
		if packet.Type == protocol.TypeRelayServerTypeReply || packet.Type == protocol.TypeChatReceive {
			var handled bool
			if packet.Type == protocol.TypeRelayServerTypeReply && s.forwarded != nil {
				packet, handled = s.routeDialogReply(ctx, packet)
				raw = nil
			} else {
				handled = packet.Type == protocol.TypeRelayServerTypeReply && s.handleInputReply(ctx, packet.Body) ||
					packet.Type == protocol.TypeChatReceive && s.handleAuthChat(ctx, packet.Body)
			}
			if s.forwarded != nil {
				if err := s.forwarded.send(ctx, s, false); err != nil {
					return fmt.Errorf("refresh backend session state: %w", err)
				}
			}
			if handled {
				continue
			}
		}
		if raw == nil {
			if err := protocol.WritePacket(s.backend, packet); err != nil {
				return err
			}
		} else if err := writeFull(s.backend, raw); err != nil {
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
			if s.movement != nil && s.server.transfers.finish(s.movement, "failed", "destination_disconnected") {
				s.kick(s.server.transferFailureMessage(s.arenaAdmission != nil))
			}
			return err
		}
		s.trace("b->c", packet.Type, len(raw))
		if packet.Type == protocol.TypeSessionInvitationState {
			// The entry owns extension delivery; never relay backend bytes.
			continue
		}
		if packet.Type == protocol.TypeRelayServerType {
			if s.bound.Load() && s.forwarded != nil {
				if err := s.forwardBackendDialog(packet); err != nil {
					return err
				}
				continue
			}
			if s.lobbyRoomChooser {
				continue
			}
		}
		if packet.Type == protocol.TypeKick && s.movement != nil &&
			s.server.transfers.finish(s.movement, "failed", "destination_not_admitted") {
			s.kick(s.server.transferFailureMessage(s.arenaAdmission != nil))
			return errors.New("destination disconnected the transferring player before admission")
		}
		if !s.bound.Load() && packet.Type != protocol.TypePreregister {
			return errors.New("backend sent game data before identity binding")
		}
		if packet.Type == protocol.TypePreregister {
			actual, err := protocol.DecodePreregisterServerUUID(packet.Body)
			if expected := s.expectedNativeServerUUID(); expected != "" {
				if err != nil || actual != expected {
					if s.movement != nil {
						s.kick(s.server.transferFailureMessage(s.arenaAdmission != nil))
					} else if s.arenaServerUUID != "" {
						s.kick("Enhanced room is unavailable")
					} else {
						s.kick("Hosted room is unavailable")
					}
					return errors.New("backend server UUID mismatch")
				}
				s.nativeServerUUIDVerified.Store(true)
			}
			if err == nil && actual != "" {
				s.observedNativeServerUUID.CompareAndSwap(nil, &actual)
			}
		}
		s.writeMu.Lock()
		err = writeFull(s.client, raw)
		s.writeMu.Unlock()
		if err != nil {
			return err
		}
	}
}

func (s *session) expectedNativeServerUUID() string {
	if room := s.activeHostedRoom(); room != nil && room.nativeServerUUID != "" {
		return room.nativeServerUUID
	}
	return s.arenaServerUUID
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
	if s.isArmorial() {
		s.authenticated = true
		s.arenaVerified.Store(true)
	} else if s.server.cfg.RWArena.ArmorialRequireOnline {
		return errors.New("this server requires a verified Gyllir profile")
	} else if len(s.server.armorialKey) != 0 && armorialReservedID(playerID) {
		return errors.New("game player ID is reserved for verified profiles")
	} else if s.arenaAdmission != nil {
		if err := s.bindArenaPlayer(ctx, name, playerID); err != nil {
			return err
		}
	} else if s.server.db != nil {
		if err := s.server.db.CreateProxyBinding(playerID, name); err != nil {
			return fmt.Errorf("create player binding: %w", err)
		}
		s.restoreAuth()
		if locale, err := s.server.db.GetLang(playerID); err == nil {
			s.locale = locale
		}
	}
	if s.arenaVerified.Load() {
		s.updateGuidanceIdentity()
	}
	if entry := s.hostedEntry; entry != nil && (!s.authenticated || s.playerID != entry.playerID || s.haUserUUID != entry.accountID || entry.room.closed()) {
		return errors.New("hosted entry does not match the signed-in player or room")
	}
	if s.movement != nil && (!s.authenticated || s.playerID != s.movement.playerID ||
		s.haUserUUID != s.movement.accountID || !s.server.transfers.active(s.movement)) {
		return errors.New("transfer does not match the current signed-in identity")
	}
	token, err := s.server.signer.Sign(s.backendClient.ID, s.sessionID, playerID, time.Now())
	if err != nil {
		return err
	}
	bindCtx, cancel := context.WithTimeout(ctx, time.Duration(s.server.cfg.PendingSessionTimeoutSec)*time.Second)
	defer cancel()
	if s.expectedRoom == "" {
		err = s.backendClient.BindIdentity(bindCtx, s.sessionID, token)
	} else {
		entryType := ""
		if ingress := s.publicationIngress; ingress != nil {
			route, _, available := s.server.publication.active(ingress.room, ingress.lobby)
			if !available || route.Backend != s.backendClient || route.Code != s.expectedRoom || !route.CreatedAt.Equal(s.expectedRoomCreatedAt) {
				return errors.New("published room entry is no longer available")
			}
			entryType = ingress.kind()
		}
		err = s.backendClient.BindRoomIdentity(bindCtx, s.sessionID, token, s.expectedRoom, entryType, s.expectedRoomCreatedAt)
	}
	if err != nil {
		return fmt.Errorf("bind backend session identity: %w", err)
	}
	if s.backendClient.SupportsForwardedSession() {
		s.updateGuidanceIdentity()
		s.forwarded = &forwardedConnection{locale: s.locale}
		s.avalonLobby = s.lobbyRoomChooser && s.backendClient.SupportsLobbyWorkflow()
		if err := s.forwarded.send(bindCtx, s, true); err != nil {
			return fmt.Errorf("forward initial backend session state: %w", err)
		}
	}
	if move := s.movement; move != nil && move.request.Extensions != nil {
		if s.forwarded == nil || !s.backendClient.SupportsTournamentTransfer() {
			return errors.New("transfer context receiver is unavailable")
		}
		if err := s.backendClient.DeliverTournamentTransfer(bindCtx, s.sessionID, s.playerID,
			s.expectedRoom, s.expectedRoomCreatedAt, move.expires, *move.request.Extensions.Tournament); err != nil {
			return errors.New("transfer context was not acknowledged")
		}
	}
	return nil
}

func (s *session) bindArenaPlayer(ctx context.Context, name, gameUUID string) error {
	if s.server.db == nil || s.server.arenaAPI == nil {
		return errors.New("Arena identity dependencies unavailable")
	}
	binding, err := s.server.db.GetRWArenaBinding(gameUUID)
	if err != nil {
		return fmt.Errorf("read Arena identity owner: %w", err)
	}
	admission := s.arenaAdmission
	if binding != nil && binding.CBH == 1 && binding.HAUserUUID != "" {
		if binding.HAUserUUID != admission.grant.CoreUUID {
			return errors.New("Arena identity owner mismatch")
		}
		if binding.Lang != "" {
			s.locale = binding.Lang
		}
		s.haUserUUID, s.authenticated = admission.grant.CoreUUID, true
		s.arenaVerified.Store(true)
		return nil
	}
	if binding != nil && (binding.CBH != 0 || binding.HAUserUUID != "") {
		return errors.New("Arena identity binding is inconsistent")
	}
	if admission.transfer {
		return errors.New("Enhanced transfer requires an existing Arena identity binding")
	}
	if err := s.server.db.SubmitRWArenaBinding(
		admission.attempt.ID, admission.grant.CoreUUID, admission.grant.LaunchID,
		s.server.cfg.RWArena.Deployment, gameUUID, name,
	); err != nil {
		return fmt.Errorf("persist Arena first-use binding: %w", err)
	}
	pendingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := s.server.arenaAPI.SubmitPendingBinding(
		pendingCtx, admission.attempt, gameUUID, name,
	); err != nil {
		return fmt.Errorf("submit Arena first-use binding: %w", err)
	}
	return errArenaConsentRequired
}

var errArenaConsentRequired = errors.New("Arena first-use binding requires account confirmation")

func (s *session) authCacheCurrent() bool {
	if s.arenaVerified.Load() {
		return true
	}
	if s.server.rdb == nil {
		return false
	}
	uuid, active := s.server.rdb.IsAuthenticated(s.playerID)
	return active && uuid == s.haUserUUID
}

func (s *session) logSessionEnd(err error) {
	if err == nil {
		return
	}
	if s.arenaAdmission != nil {
		s.server.logger.Printf("[arena] session ended: session=%s backend=%s registered=%t",
			s.sessionID, s.backendClient.ID, s.bound.Load())
		if s.inHostedSession() {
			s.hostedLog("hosted session ended: backend=%s bound=%t uuid_verified=%t", s.backendClient.ID, s.bound.Load(), s.nativeServerUUIDVerified.Load())
		}
		return
	}
	s.server.logger.Printf("[proxy] session %s (backend %s, player %s) ended: %v",
		s.sessionID, s.backendClient.ID, s.playerID, err)
}

// Enhanced binding errors can contain untrusted backend or storage details.
// Log only a fixed outcome and the unrelated backend session correlation.
func (s *session) logBindFailure(err error) {
	if s.arenaAdmission != nil {
		outcome := "refused"
		if errors.Is(err, errArenaConsentRequired) {
			outcome = "consent_required"
		}
		s.server.logger.Printf("[arena] identity binding stopped: session=%s backend=%s outcome=%s",
			s.sessionID, s.backendClient.ID, outcome)
		return
	}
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
			s.updateGuidanceIdentity()
		}
	}
}

var playerCommands = map[string]func(*session, context.Context, string){
	"login":  (*session).commandLogin,
	"logout": (*session).commandLogout,
	"claim":  (*session).commandClaim,
	"whoami": func(s *session, _ context.Context, args string) {
		if strings.TrimSpace(args) != "" {
			s.replyCommandUsage("msg.usage.whoami")
			return
		}
		s.commandWhoAmI()
	},
	"lang": func(s *session, _ context.Context, args string) {
		s.commandLang(strings.Fields(args))
	},
	"goto": func(s *session, ctx context.Context, args string) {
		s.commandGoto(ctx, strings.Fields(args))
	},
	"rooms": func(s *session, ctx context.Context, args string) {
		if strings.TrimSpace(args) != "" {
			s.replyCommandUsage("msg.usage.rooms")
			return
		}
		s.commandRooms(ctx)
	},
}

func (s *session) handleAuthChat(ctx context.Context, body []byte) bool {
	message, err := protocol.DecodeChatReceive(body)
	gated := s.server.cfg.RequireChatSignIn
	if err != nil {
		return gated
	}

	command, validCommand := plugin.ParsePlayerCommand(message)
	localBuiltin := command.Source == "" || command.Source == "cascade"
	if validCommand && localBuiltin && command.Name == "logout" {
		s.commandLogout(ctx, command.Arguments)
		return true
	}
	accountCommand := localBuiltin && (command.Name == "login" || command.Name == "claim")
	if accountCommand && s.arenaAdmission != nil {
		s.reply(i18n.T(s.locale, "msg.already_authenticated"))
		return true
	}
	if gated {
		if s.authenticated && !s.authCacheCurrent() {
			s.clearLocalSignIn("authentication_expired")
		}
		if !s.authenticated && !accountCommand {
			s.replySignInGuidance()
			return true
		}
	}

	if !strings.HasPrefix(message, "/") {
		return false
	}
	if !validCommand {
		s.reply(i18n.T(s.locale, "msg.unknown_command"))
		return true
	}
	if localBuiltin && command.Name == "publish" && s.hostedEntry != nil {
		s.publishHostedRoom(ctx, command.Arguments)
		return true
	}
	if s.server.logger != nil && (command.Name == "rooms" || command.Name == "goto") {
		admitted := s.admittedRoom.Load()
		s.server.logger.Printf("[proxy-navigation] command=%s backend=%s capability=%t designated=%t expected=%q admitted=%t entry_committed=%t",
			command.Name, s.backendClient.ID, s.backendClient.SupportsPlayerNavigation(), s.inDesignatedLobbyWorkflow(),
			s.expectedRoom, admitted != nil, s.entryCommitted.Load())
	}
	if s.ownsRoomNavigation() &&
		(localBuiltin || command.Source == "avalon") &&
		(command.Name == "rooms" || command.Name == "goto") {
		event := "goto"
		if command.Name == "rooms" {
			event = "open"
		}
		s.advanceAvalonNavigation(ctx, event, command.Arguments)
		return true
	}
	if s.avalonLobby && (localBuiltin || command.Source == "avalon") {
		switch command.Name {
		case "rooms":
			if strings.TrimSpace(command.Arguments) != "" {
				s.replyCommandUsage("msg.usage.rooms")
			} else {
				s.beginLobbySelection(ctx)
			}
			return true
		case "goto":
			s.advanceAvalonLobby(ctx, "goto", command.Arguments)
			return true
		}
	}
	run, ok := playerCommands[command.Name]
	if !localBuiltin || !ok {
		roomCode := ""
		if room := s.admittedRoom.Load(); room != nil {
			roomCode = *room
		}
		if handled, reply := s.server.plugins.DispatchPlayerCommand(ctx, command, s.playerID, roomCode); handled {
			s.reply(reply)
			return true
		}
		if command.Source == "" || command.Source == "avalon" || strings.HasPrefix(command.Source, "avalon.") {
			return false
		}
		s.reply(i18n.T(s.locale, "msg.unknown_command"))
		return true
	}
	rateLimit := s.server.cfg.ChatRateLimit
	if rateLimit > 0 && !s.allowCommand(rateLimit) {
		s.reply(i18n.T(s.locale, "msg.rate_limit"))
	} else {
		run(s, ctx, command.Arguments)
	}
	if gated && accountCommand && !s.authenticated {
		s.replySignInGuidance()
	}
	return true
}

func (s *session) replySignInGuidance() {
	s.reply(i18n.T(s.locale, "msg.chat_sign_in", s.server.cfg.ChatRegistrationURL))
}

func (s *session) replyCommandUsage(key string) {
	usage := i18n.T(s.locale, key)
	if s.authenticated {
		usage += " " + i18n.T(s.locale, "msg.command_help")
	}
	s.reply(usage)
}

func (s *session) activateSignIn(uuid string) bool {
	if s.server.rdb != nil {
		if err := s.server.rdb.SetAuthenticated(s.playerID, uuid, 24*time.Hour); err != nil && s.server.cfg.RequireChatSignIn {
			s.reply(i18n.T(s.locale, "msg.auth_failed_service"))
			return false
		}
	}
	s.haUserUUID, s.authenticated = uuid, true
	s.guidanceIdentity.Store(nil)
	s.updateGuidanceIdentity()
	return true
}

type guidanceIdentity struct {
	version string
	uuid    string
	locale  string
}

// updateGuidanceIdentity publishes a read-only snapshot from the client packet loop.
func (s *session) updateGuidanceIdentity() {
	if s.authenticated {
		version := ""
		if old := s.guidanceIdentity.Load(); old != nil && old.uuid == s.haUserUUID {
			version = old.version
		}
		if version == "" {
			version = rand.Text()
		}
		s.guidanceIdentity.Store(&guidanceIdentity{uuid: s.haUserUUID, locale: s.locale, version: version})
	} else {
		s.guidanceIdentity.Store(nil)
	}
}

func (s *session) waitForBattleroom(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !s.bound.Load() {
				continue
			}
			if s.readAdmission && s.admittedRoom.Load() == nil {
				if done, failed := s.readBattleroomAdmission(ctx); failed {
					if s.movement != nil {
						s.kick(s.server.transferFailureMessage(s.arenaAdmission != nil))
					} else {
						s.kick("The selected room is unavailable")
					}
					_ = s.backend.Close()
					return
				} else if !done {
					continue
				}
			}
			if !s.server.cfg.RequireChatSignIn {
				return
			}
			if identity := s.guidanceIdentity.Load(); identity != nil && s.tryBattleroomGuidance(ctx, identity) {
				return
			}
		}
	}
}

func (s *session) readBattleroomAdmission(ctx context.Context) (done, failed bool) {
	request, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	admitted, pending, err := s.backendClient.SessionAdmission(request, s.sessionID)
	if err != nil {
		var apiErr *backend.APIError
		return false, errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500
	}
	if pending || ctx.Err() != nil {
		return false, false
	}
	if admitted.BackendID != s.backendClient.ID || admitted.RoomCode == "" || admitted.RoomCreatedAt.IsZero() ||
		(s.expectedRoom != "" && admitted.RoomCode != s.expectedRoom) ||
		(!s.expectedRoomCreatedAt.IsZero() && !admitted.RoomCreatedAt.Equal(s.expectedRoomCreatedAt)) {
		return false, true
	}
	if s.movement != nil && !s.server.transfers.finish(s.movement, "admitted", "") {
		return false, true
	}
	s.admittedRoom.Store(&admitted.RoomCode)
	s.server.transfers.track(s)
	s.maybeEmitLobbyReady()
	if s.hostedEntry != nil {
		if identity := s.guidanceIdentity.Load(); identity != nil {
			s.confirmHostedAdmission(ctx, identity.locale)
		}
	}
	return true, false
}

// tryBattleroomGuidance returns true when guidance is complete or the backend
// cannot support it for this connection.
func (s *session) tryBattleroomGuidance(ctx context.Context, identity *guidanceIdentity) bool {
	if !s.arenaVerified.Load() {
		if uuid, active := s.server.rdb.IsAuthenticated(s.playerID); !active || uuid != identity.uuid {
			return false
		}
	}
	requestCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	confirmed, roomCode, err := s.backendClient.ConfirmBattleroom(requestCtx, s.sessionID, identity.locale)
	if err != nil {
		var apiErr *backend.APIError
		return errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound ||
			apiErr.Status == http.StatusGone || apiErr.Status == http.StatusForbidden ||
			apiErr.Status == http.StatusMethodNotAllowed)
	}
	if !confirmed {
		return false
	}
	if ctx.Err() == nil {
		if !s.readAdmission && roomCode != "" {
			s.admittedRoom.Store(&roomCode)
		}
		if s.hostedEntry != nil {
			if !s.readAdmission {
				s.confirmHostedAdmission(ctx, identity.locale)
			}
		} else {
			s.reply(s.battleroomGuidance(ctx, identity.locale))
		}
	}
	return true
}

func (s *session) battleroomGuidance(ctx context.Context, locale string) string {
	const previewSize = 2
	rooms := s.availableRooms(ctx)
	if len(rooms) == 0 {
		return i18n.T(locale, "msg.battleroom_empty")
	}
	preview := make([]string, 0, min(previewSize, len(rooms)))
	for _, room := range rooms[:min(previewSize, len(rooms))] {
		preview = append(preview, fmt.Sprintf("%s — %s (%d/%d)", room.Code, room.Title, room.Players, room.MaxPlayers))
	}
	return i18n.T(locale, "msg.battleroom_rooms", strings.Join(preview, ", "), rooms[0].Code)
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

func (s *session) commandLogin(ctx context.Context, args string) {
	if strings.TrimSpace(args) == "" {
		s.startAccountDialog(authPromptChoose)
		return
	}
	args = strings.TrimLeft(args, " \t")
	separator := strings.IndexAny(args, " \t")
	if separator < 1 || separator == len(args)-1 {
		s.replyCommandUsage("msg.login_usage")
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
	identifier, password := args[:separator], args[separator+1:]
	s.loginCredentials(ctx, identifier, password)
}

func (s *session) loginCredentials(ctx context.Context, identifier, password string) {
	if s.server.auth == nil {
		s.reply(i18n.T(s.locale, "msg.ha_not_configured"))
		return
	}
	if s.authenticated {
		s.reply(i18n.T(s.locale, "msg.already_authenticated"))
		return
	}
	user, err := s.server.auth.VerifyCredentials(identifier, password)
	if err != nil {
		s.reply(i18n.T(s.locale, "msg.auth_failed_service"))
		s.beginInteractiveAuth()
		return
	}
	if user == nil {
		s.reply(i18n.T(s.locale, "msg.auth_failed_creds"))
		s.beginInteractiveAuth()
		return
	}
	if strings.TrimSpace(user.UUID) == "" {
		s.reply(i18n.T(s.locale, "msg.auth_failed_service"))
		return
	}
	if s.server.db == nil {
		s.reply(i18n.T(s.locale, "msg.claim_bind_failed", "database unavailable"))
		return
	}
	err = s.server.db.ClaimBinding(s.playerID, user.UUID)
	if errors.Is(err, database.ErrBindingNotFound) {
		// A valid login can renew an existing link after its cache entry expires.
		binding, lookupErr := s.server.db.GetBindingByGameUUID(s.playerID)
		if lookupErr == nil && binding != nil && binding.CBH == 1 && binding.HAUserUUID == user.UUID {
			err = nil
		}
	}
	if err != nil {
		s.reply(i18n.T(s.locale, "msg.claim_bind_failed", i18n.T(s.locale, "msg.auth_failed_service")))
		return
	}
	if !s.activateSignIn(user.UUID) {
		return
	}
	s.reply(i18n.T(s.locale, "msg.auth_success"))
	s.beginLobbySelection(ctx)
	s.maybeEmitLobbyReady()
}

func (s *session) commandClaim(ctx context.Context, args string) {
	if strings.TrimSpace(args) == "" {
		s.startAccountDialog(authPromptClaimEmail)
		return
	}
	args = strings.TrimRight(args, " \t")
	separator := strings.LastIndexAny(args, " \t")
	if separator < 1 || strings.TrimSpace(args[:separator]) == "" {
		s.replyCommandUsage("msg.claim_usage")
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
	password, email := args[:separator], args[separator+1:]
	if len(password) < 6 {
		s.reply(i18n.T(s.locale, "msg.claim_pwd_too_short"))
		return
	}
	s.claimCredentials(ctx, email, password)
}

func (s *session) claimCredentials(ctx context.Context, email, password string) {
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
	if len(password) < 6 {
		s.reply(i18n.T(s.locale, "msg.claim_pwd_too_short"))
		return
	}
	result, err := s.server.auth.ClaimUser(email, s.playerName, password)
	if err != nil || result == nil || strings.TrimSpace(result.UUID) == "" {
		key := "msg.auth_failed_service"
		if result != nil {
			switch result.Code {
			case "captcha_invalid":
				key = "msg.claim_captcha_required"
			case "invalid_email":
				key = "msg.claim_invalid_email"
			case "username_too_short":
				key = "msg.claim_short_name"
			case "password_too_short":
				key = "msg.claim_pwd_too_short"
			case "email_already_registered", "username_already_taken", "username_already_bound":
				key = "msg.claim_account_exists"
			}
		}
		s.reply(i18n.T(s.locale, key))
		s.beginInteractiveAuth()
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
	s.beginLobbySelection(ctx)
	s.maybeEmitLobbyReady()
}

type authPromptStage uint8

const (
	authPromptIdle authPromptStage = iota
	authPromptChoose
	authPromptLoginPassword
	authPromptClaimEmail
	authPromptClaimPassword
)

func (s *session) beginInteractiveAuth() {
	if s.arenaAdmission != nil || s.authenticated || !s.server.cfg.RequireChatSignIn || s.server.auth == nil {
		return
	}
	s.startAccountDialog(authPromptChoose)
}

func (s *session) startAccountDialog(stage authPromptStage) {
	if s.server.auth == nil {
		s.reply(i18n.T(s.locale, "msg.ha_not_configured"))
		return
	}
	if s.authenticated {
		s.reply(i18n.T(s.locale, "msg.already_authenticated"))
		return
	}
	s.roomPromptOpen = false
	s.avalonPrompt = 0
	s.interactiveAuthValue = ""
	s.interactiveAuthStage = stage
	s.sendInteractivePrompt(s.authPromptMessage(stage))
}

func (s *session) sendInteractivePrompt(message string) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.forwarded != nil {
		s.promptID = s.dialogs.open(true, 0)
	} else {
		if s.promptID == 0 {
			s.promptID = 4
			if s.lobbyRoomChooser {
				s.promptID++
			}
		}
		s.promptID++
	}
	id := s.promptID
	packet, err := protocol.EncodeInputPromptWithID(id, message)
	if err != nil {
		return
	}
	_ = protocol.WritePacket(s.client, packet)
}

func (s *session) handleInteractiveAuth(ctx context.Context, body []byte) bool {
	if s.interactiveAuthStage == authPromptIdle {
		return false
	}
	value, err := protocol.DecodeInputPromptReply(body)
	if err != nil {
		s.interactiveAuthStage = authPromptIdle
		s.replySignInGuidance()
		return true
	}
	if s.interactiveAuthStage != authPromptLoginPassword && s.interactiveAuthStage != authPromptClaimPassword {
		value = strings.TrimSpace(value)
	}
	if strings.EqualFold(value, "cancel") {
		s.interactiveAuthStage = authPromptIdle
		s.interactiveAuthValue = ""
		s.replySignInGuidance()
		return true
	}
	if value == "" {
		s.promptCurrentAuthStage()
		return true
	}
	switch s.interactiveAuthStage {
	case authPromptChoose:
		if strings.EqualFold(value, "claim") {
			s.interactiveAuthStage = authPromptClaimEmail
			s.sendInteractivePrompt(s.authPromptMessage(authPromptClaimEmail))
		} else {
			s.interactiveAuthValue = value
			s.interactiveAuthStage = authPromptLoginPassword
			s.sendInteractivePrompt(s.authPromptMessage(authPromptLoginPassword))
		}
	case authPromptLoginPassword:
		identifier, password := s.interactiveAuthValue, value
		s.interactiveAuthValue = ""
		s.interactiveAuthStage = authPromptIdle
		if !s.allowInteractiveAuthAttempt() {
			return true
		}
		s.loginCredentials(ctx, identifier, password)
	case authPromptClaimEmail:
		s.interactiveAuthValue = value
		s.interactiveAuthStage = authPromptClaimPassword
		s.sendInteractivePrompt(s.authPromptMessage(authPromptClaimPassword))
	case authPromptClaimPassword:
		email, password := s.interactiveAuthValue, value
		s.interactiveAuthValue = ""
		s.interactiveAuthStage = authPromptIdle
		if !s.allowInteractiveAuthAttempt() {
			return true
		}
		s.claimCredentials(ctx, email, password)
	}
	return true
}

func (s *session) promptCurrentAuthStage() {
	message := s.authPromptMessage(s.interactiveAuthStage)
	if message != "" {
		s.sendInteractivePrompt(message)
	}
}

func (s *session) allowInteractiveAuthAttempt() bool {
	limit := s.server.cfg.ChatRateLimit
	if limit <= 0 || s.allowCommand(limit) {
		return true
	}
	s.reply(i18n.T(s.locale, "msg.rate_limit"))
	s.beginInteractiveAuth()
	return false
}

func (s *session) authPromptMessage(stage authPromptStage) string {
	if s.locale == i18n.LangZH {
		switch stage {
		case authPromptChoose:
			return "Armorial 登录：输入邮箱或用户名。输入 CLAIM 创建账号，输入 CANCEL 使用聊天命令。"
		case authPromptLoginPassword:
			return "请输入 Armorial 密码以登录。"
		case authPromptClaimEmail:
			return "创建 Armorial 账号：请输入邮箱地址。"
		case authPromptClaimPassword:
			return "创建 Armorial 账号：请输入新密码（至少 6 个字符）。"
		}
		return ""
	}
	switch stage {
	case authPromptChoose:
		return "Armorial sign in: enter your email or username. Type CLAIM to create an account, or CANCEL to use chat commands."
	case authPromptLoginPassword:
		return "Enter your Armorial password to sign in."
	case authPromptClaimEmail:
		return "Create Armorial account: enter your email address."
	case authPromptClaimPassword:
		return "Create Armorial account: enter a new password (at least 6 characters)."
	}
	return ""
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
	if len(args) != 1 {
		s.replyCommandUsage("msg.usage.lang")
		return
	}
	switch strings.ToLower(args[0]) {
	case "en", "zh":
	default:
		s.replyCommandUsage("msg.usage.lang")
		return
	}
	locale := i18n.NormalizeLang(args[0])
	s.locale = locale
	s.updateGuidanceIdentity()
	if s.server.db != nil {
		_ = s.server.db.SetLang(s.playerID, locale)
	}
	s.reply(i18n.T(s.locale, "msg.lang_changed"))
}

// commandGoto only reconnects clients to a jump port with a current exact-room
// route. The new connection still goes through normal backend admission.
func (s *session) commandGoto(ctx context.Context, args []string) {
	if len(args) != 1 {
		s.replyCommandUsage("msg.usage.goto")
		return
	}
	host := strings.TrimSpace(s.server.cfg.PublicGameHost)
	if host == "" {
		s.reply(i18n.T(s.locale, "msg.jump_disabled"))
		return
	}
	for _, room := range s.roomRoutes() {
		if !strings.EqualFold(room.Code, args[0]) {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, time.Second)
		eligible := room.Backend.RoomJoinEligible(probeCtx, room.Room, s.playerID, s.playerName)
		cancel()
		if eligible && s.routeStillAvailable(room) && s.jumpToRoom(ctx, host, room) {
			return
		}
		break
	}
	s.reply(i18n.T(s.locale, "msg.goto_not_found", args[0]))
}

func (s *session) jumpToRoom(ctx context.Context, host string, room backend.JumpRoom) bool {
	return s.jumpToRoomWithReturn(ctx, host, room, false)
}

func (s *session) jumpToRoomWithReturn(ctx context.Context, host string, room backend.JumpRoom, returnToLobby bool) bool {
	if room.ExactBinding && room.Backend.SupportsAdmissionStatus() && s.readAdmission &&
		(s.server.cfg.RequireChatSignIn || s.guidanceIdentity.Load() != nil) {
		req := transfer.Request{
			RequestID: rand.Text(), SourceSessionID: s.sessionID, TargetBackendID: room.Backend.ID,
			Room: &transfer.Room{Code: room.Code, CreatedAt: room.CreatedAt},
		}
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		destination := transferDestination{JumpRoom: room, returnToLobby: returnToLobby}
		result, err := s.server.dispatchTransfer(ctx, s, transferKey{"", req.RequestID}, req, destination)
		return err == nil && result.State != "failed" && result.State != "expired"
	}
	if !s.claimEntry() {
		return false
	}
	s.roomPromptOpen = false
	s.reply(i18n.T(s.locale, "msg.goto_ok", room.Code))
	target := net.JoinHostPort(host, strconv.Itoa(room.Port))
	s.server.logger.Printf("[proxy] session %s goto %s -> %s", s.sessionID, room.Code, target)
	if room.ExactBinding {
		target += "/" + jumpRoomSelector(room)
	}
	s.writeMu.Lock()
	err := protocol.WritePacket(s.client, protocol.EncodeReconnect(target))
	s.writeMu.Unlock()
	if err != nil {
		s.entryCommitted.Store(false)
	}
	return err == nil
}

func (s *session) claimEntry() bool {
	return s.entryCommitted.CompareAndSwap(false, true)
}

func (s *session) roomRoutes() []backend.JumpRoom {
	if strings.TrimSpace(s.server.cfg.PublicGameHost) == "" {
		return nil
	}
	routes := s.server.directory.JumpRooms(s.backendClient.ID)
	if !s.arenaVerified.Load() {
		return routes
	}
	compatible := arenaBackendCompatible(s.server.cfg, s.backendClient.ID)
	if room := s.activeHostedRoom(); room != nil {
		compatible = s.server.enhancedHostedIdentity(room)
	}
	if !compatible {
		return nil
	}
	routes = slices.DeleteFunc(routes, func(room backend.JumpRoom) bool {
		return !arenaBackendCompatible(s.server.cfg, room.Backend.ID)
	})
	if s.backendClient.ID != s.server.cfg.DefaultBackendID {
		if lobby, ok := s.server.arenaLobbyReturn(); ok {
			for i, route := range routes {
				if route.Backend == lobby.Backend {
					routes[i] = lobby
					return routes
				}
			}
			routes = append(routes, lobby)
		}
	}
	return routes
}

type roomRouteKey struct {
	backend      *backend.Client
	code         string
	port         int
	createdAt    time.Time
	exactBinding bool
}

func routeKey(room backend.JumpRoom) roomRouteKey {
	return roomRouteKey{
		backend: room.Backend, code: room.Code, port: room.Port,
		createdAt: room.CreatedAt.UTC(), exactBinding: room.ExactBinding,
	}
}

func (s *session) routeStillAvailable(room backend.JumpRoom) bool {
	for _, fresh := range s.roomRoutes() {
		if routeKey(fresh) == routeKey(room) {
			return true
		}
	}
	return false
}

func (s *session) availableRooms(ctx context.Context) []backend.JumpRoom {
	routes := s.roomRoutes()
	if len(routes) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	eligible := make([]bool, len(routes))
	var probes sync.WaitGroup
	for i, route := range routes {
		probes.Go(func() {
			eligible[i] = route.Backend.RoomJoinEligible(ctx, route.Room, s.playerID, s.playerName)
		})
	}
	probes.Wait()

	allowed := make(map[roomRouteKey]bool, len(routes))
	for i, route := range routes {
		if eligible[i] {
			allowed[routeKey(route)] = true
		}
	}
	var available []backend.JumpRoom
	for _, current := range s.roomRoutes() {
		if allowed[routeKey(current)] {
			available = append(available, current)
		}
	}
	return available
}

func (s *session) commandRooms(ctx context.Context) {
	if s.lobbyRoomChooser {
		s.beginLobbySelection(ctx)
		return
	}
	rooms := s.availableRooms(ctx)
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
