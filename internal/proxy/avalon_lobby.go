package proxy

import (
	"context"
	"time"

	"cascade/internal/backend"
	"cascade/internal/i18n"
)

func (s *session) advanceAvalonLobby(ctx context.Context, event, input string) {
	if !s.authenticated || !s.authCacheCurrent() || s.entryCommitted.Load() {
		return
	}
	step := s.avalonLobbyStep(ctx, event, input)
	action, ok := s.requestLobbyAction(ctx, step)
	if !ok {
		return
	}
	switch action.Action {
	case "create":
		if !s.hostedAvailable() || step.Capacity != "available" {
			return
		}
		s.reply(action.Text)
		if !s.createHostedRoom(ctx, false) {
			s.retryAvalonLobby(ctx, "creation_failed")
		}
	case "join":
		if !s.joinLobbyRoom(ctx, action.Code) {
			s.retryAvalonLobby(ctx, "unavailable")
		}
	case "stay", "prompt":
		s.presentLobbyAction(action)
	}
}

func (s *session) retryAvalonLobby(ctx context.Context, event string) {
	if action, ok := s.requestLobbyAction(ctx, s.avalonLobbyStep(ctx, event, "")); ok {
		s.presentLobbyAction(action)
	}
}

func (s *session) requestLobbyAction(ctx context.Context, step backend.LobbyStep) (backend.LobbyAction, bool) {
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := s.forwarded.send(call, s, false); err == nil {
		action, err := s.backendClient.LobbyStep(call, s.sessionID, step)
		if err == nil {
			return action, true
		}
	}
	s.reply(i18n.T(s.locale, "lobby.room_unavailable"))
	return backend.LobbyAction{}, false
}

func (s *session) presentLobbyAction(action backend.LobbyAction) {
	switch action.Action {
	case "prompt":
		if action.Prompt <= 0 || action.Text == "" || s.entryCommitted.Load() {
			return
		}
		s.avalonPrompt = action.Prompt
		s.roomPromptOpen = true
		s.sendInteractivePrompt(action.Text)
	case "stay":
		if action.Text != "" {
			s.reply(action.Text)
		}
	}
}

func (s *session) avalonLobbyStep(ctx context.Context, event, input string) backend.LobbyStep {
	step := backend.LobbyStep{
		Event: event, Input: input, Capacity: "unsupported", Rooms: []backend.LobbyListing{},
	}
	if event == "input" {
		step.Prompt = s.avalonPrompt
	}
	if s.hostedAvailable() {
		manager, supported := s.server.selectHostedManager(ctx, s.arenaAdmission != nil)
		if manager != nil {
			step.Capacity = "available"
		} else if supported {
			step.Capacity = "full"
			s.hostedLog("lobby step: hosted capacity full event=%s", event)
		} else {
			s.hostedLog("lobby step: hosted manager unavailable event=%s", event)
		}
	} else {
		s.hostedLog("lobby step: hosted disabled for session event=%s enhanced_port=%d", event, s.server.enhancedHostedPort())
	}
	addListing := func(room backend.Room) {
		if len(step.Rooms) >= 256 || room.Code == "" || len(room.Code) > 128 {
			return
		}
		title := []rune(room.Title)
		if len(title) > 128 {
			title = title[:128]
		}
		step.Rooms = append(step.Rooms, backend.LobbyListing{
			Code: room.Code, Title: string(title), Players: room.Players, MaxPlayers: room.MaxPlayers,
		})
	}
	for _, entry := range s.availableRooms(ctx) {
		if s.canListLobbyRoute(entry) {
			addListing(entry.Room)
		}
	}
	if s.hostedAvailable() {
		for _, entry := range s.hostedListings(ctx) {
			addListing(entry)
		}
	}
	return step
}
