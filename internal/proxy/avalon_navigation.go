package proxy

import (
	"context"

	"cascade/internal/backend"
)

// ownsPlayerNavigation reports that an admitted Avalon session can resolve
// navigation commands for its current player. The room backend owns validation
// and interaction; Cascade only performs the selected transfer.
func (s *session) ownsPlayerNavigation() bool {
	return s.forwarded != nil && s.backendClient != nil && s.backendClient.SupportsPlayerNavigation()
}

func (s *session) advanceAvalonNavigation(ctx context.Context, event, input string) {
	if !s.authenticated || !s.authCacheCurrent() || s.entryCommitted.Load() {
		return
	}
	action, ok := s.requestLobbyAction(ctx, s.avalonNavigationStep(ctx, event, input))
	if !ok {
		return
	}
	switch action.Action {
	case "join":
		if !s.joinLobbyRoom(ctx, action.Code) {
			s.retryAvalonNavigation(ctx)
		}
	case "prompt", "stay":
		s.presentLobbyAction(action)
	}
}

func (s *session) retryAvalonNavigation(ctx context.Context) {
	if action, ok := s.requestLobbyAction(ctx, s.avalonNavigationStep(ctx, "unavailable", "")); ok {
		s.presentLobbyAction(action)
	}
}

// avalonNavigationStep gives the current room Avalon the eligible routes
// without offering creation or taking over its room publication workflow.
func (s *session) avalonNavigationStep(ctx context.Context, event, input string) backend.LobbyStep {
	step := backend.LobbyStep{
		Event: event, Input: input, Capacity: "unsupported", Rooms: []backend.LobbyListing{},
	}
	if event == "input" {
		step.Prompt = s.avalonPrompt
	}
	if event == "goto" {
		return step
	}
	for _, entry := range s.availableRooms(ctx) {
		if len(step.Rooms) >= 256 {
			break
		}
		if !s.canListLobbyRoute(entry) || entry.Code == "" || len(entry.Code) > 128 {
			continue
		}
		title := []rune(entry.Title)
		if len(title) > 128 {
			title = title[:128]
		}
		step.Rooms = append(step.Rooms, backend.LobbyListing{
			Code: entry.Code, Title: string(title), Players: entry.Players, MaxPlayers: entry.MaxPlayers,
		})
	}
	return step
}
