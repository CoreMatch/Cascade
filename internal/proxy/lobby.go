package proxy

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	"cascade/internal/auth"
	"cascade/internal/backend"
	"cascade/internal/i18n"
	"cascade/internal/protocol"
)

const lobbyPageSize = 4

func (s *session) handleInputReply(ctx context.Context, body []byte) bool {
	id, err := protocol.InputPromptReplyID(body)
	if !s.lobbyRoomChooser && s.interactiveAuthStage == authPromptIdle && !s.roomPromptOpen {
		return err == nil && id >= 5 && id <= s.promptID
	}
	if err != nil || s.promptID == 0 || id != s.promptID {
		return true
	}
	if s.roomPromptOpen {
		s.roomPromptOpen = false
		s.handleLobbyReply(ctx, body)
	} else {
		s.handleInteractiveAuth(ctx, body)
	}
	return true
}

func (s *session) beginLobbySelection(ctx context.Context) {
	if !s.lobbyRoomChooser || !s.authenticated || s.entryCommitted.Load() {
		return
	}
	s.interactiveAuthStage = authPromptIdle
	s.interactiveAuthValue = ""
	if s.avalonLobby {
		s.advanceAvalonLobby(ctx, "open", "")
		return
	}
	s.lobbyPage = 0
	s.showLobbyRooms(ctx, false)
}

func (s *session) handleLobbyReply(ctx context.Context, body []byte) {
	if !s.authenticated || s.entryCommitted.Load() {
		return
	}
	if !s.authCacheCurrent() {
		s.clearLocalSignIn("authentication_expired")
		s.beginInteractiveAuth()
		return
	}
	value, err := protocol.DecodeInputPromptReply(body)
	if err != nil {
		return
	}
	if s.ownsPlayerNavigation() && s.admittedRoom.Load() != nil && !s.inDesignatedLobbyWorkflow() {
		s.advanceAvalonNavigation(ctx, "input", value)
		return
	}
	if s.avalonLobby {
		s.advanceAvalonLobby(ctx, "input", value)
		return
	}
	code := strings.TrimSpace(value)
	if s.hostedAvailable() && strings.EqualFold(code, "new") {
		if !s.createHostedRoom(ctx, true) {
			s.showLobbyRooms(ctx, false)
		}
		return
	}
	switch strings.ToLower(code) {
	case "0":
		return
	case "list":
		s.lobbyPage++
		s.showLobbyRooms(ctx, false)
	default:
		if !s.joinLobbyRoom(ctx, code) {
			s.showLobbyRooms(ctx, true)
		}
	}
}

func (s *session) joinLobbyRoom(ctx context.Context, code string) bool {
	if s.server.invitations != nil && auth.IsRWInvitationCode(code) {
		return s.joinHostedRoom(ctx, code)
	}
	if s.hostedAvailable() && s.joinHostedRoom(ctx, code) {
		return true
	}
	for _, route := range s.roomRoutes() {
		if !lobbyRoute(route) || !strings.EqualFold(route.Code, code) {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, time.Second)
		eligible := route.Backend.RoomJoinEligible(probeCtx, route.Room, s.playerID, s.playerName)
		cancel()
		if eligible && s.routeStillAvailable(route) {
			return s.jumpToRoom(ctx, strings.TrimSpace(s.server.cfg.PublicGameHost), route)
		}
		break
	}
	return false
}

func lobbyRoute(route backend.JumpRoom) bool {
	switch strings.ToLower(route.Code) {
	case "0", "list":
		return false
	}
	return route.ExactBinding
}

func (s *session) showLobbyRooms(ctx context.Context, unavailable bool) {
	rooms := s.availableRooms(ctx)
	if s.entryCommitted.Load() {
		return
	}
	var listings []string
	for _, room := range rooms {
		if s.canListLobbyRoute(room) {
			title := strings.Map(func(r rune) rune {
				if unicode.IsControl(r) {
					return ' '
				}
				return r
			}, room.Title)
			titleRunes := []rune(title)
			if len(titleRunes) > 32 {
				title = string(titleRunes[:32]) + "…"
			}
			listings = append(listings, fmt.Sprintf("%s  %s  %d/%d", room.Code, title, room.Players, room.MaxPlayers))
		}
	}
	hosted := s.hostedAvailable()
	if hosted {
		for _, room := range s.hostedListings(ctx) {
			listings = append(listings, fmt.Sprintf("%s  %s  %d/%d", room.Code, room.Title, room.Players, room.MaxPlayers))
		}
	}
	first := s.lobbyPage * lobbyPageSize
	if first >= len(listings) {
		s.lobbyPage, first = 0, 0
	}
	last := min(first+lobbyPageSize, len(listings))

	var message []string
	if unavailable {
		message = append(message, i18n.T(s.locale, "lobby.room_unavailable"))
	}
	if hosted {
		manager, supported := s.server.selectHostedManager(ctx, s.arenaAdmission != nil)
		if manager != nil {
			message = append(message, i18n.T(s.locale, "hosted.new"))
		} else if supported {
			message = append(message, i18n.T(s.locale, "hosted.full"))
		}
	}
	if len(listings) == 0 {
		message = append(message, i18n.T(s.locale, "msg.rooms_empty"))
	} else {
		message = append(message, i18n.T(s.locale, "lobby.enter_code"))
		message = append(message, listings[first:last]...)
	}
	if len(listings) > lobbyPageSize {
		message = append(message, i18n.T(s.locale, "lobby.next_page"))
	}
	message = append(message, i18n.T(s.locale, "lobby.stay"))
	s.roomPromptOpen = true
	s.sendInteractivePrompt(strings.Join(message, "\n"))
}

func (s *session) canListLobbyRoute(route backend.JumpRoom) bool {
	return lobbyRoute(route) && (s.server.invitations == nil || !auth.IsRWInvitationCode(route.Code))
}
