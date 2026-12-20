package proxy

import (
	"context"
	"strings"
	"sync"
	"time"

	"cascade/internal/backend"
)

// ownsPlayerNavigation reports that an admitted Avalon session can resolve
// navigation commands for its current player. The room backend owns validation
// and interaction; Cascade only performs the selected transfer.
func (s *session) ownsPlayerNavigation() bool {
	return s.forwarded != nil && s.backendClient != nil && s.backendClient.SupportsPlayerNavigation()
}

// ownsRoomNavigation is true for a bound room target before Cascade's
// asynchronous admission poll catches up. The room Avalon performs the
// authoritative admission check, and a denial never falls through to the
// legacy proxy handler.
func (s *session) ownsRoomNavigation() bool {
	return s.ownsPlayerNavigation() && !s.inDesignatedLobbyWorkflow() &&
		(s.admittedRoom.Load() != nil || s.expectedRoom != "")
}

// inDesignatedLobbyWorkflow distinguishes the resident lobby room from a
// room hosted by that same backend. The former keeps creation and browsing;
// the latter uses navigation without taking over their prompts.
func (s *session) inDesignatedLobbyWorkflow() bool {
	if !s.avalonLobby {
		return false
	}
	// A session created by a room transfer keeps the lobby chooser capability
	// even when its backend also serves the designated lobby. The bound room is
	// the current target; only an explicit return grants the lobby workflow.
	// An initial entry has no movement, and its expected room is the designated
	// lobby route itself, so it remains in the chooser workflow.
	return s.movement == nil || s.movement.returnToLobby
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
		if !s.joinNavigationRoom(ctx, action.Code) {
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
	for _, entry := range s.navigationRooms(ctx) {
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

// navigationRoutes adds the designated lobby to a target room's directory.
// The lobby does not need its own public jump port: Cascade's main ingress is
// the return route, and admission still happens at the lobby Avalon.
func (s *session) navigationRoutes() []backend.JumpRoom {
	routes := s.roomRoutes()
	lobby, ok := s.server.normalLobbyReturn()
	if !ok {
		return routes
	}
	for i := range routes {
		if routes[i].Backend == lobby.Backend {
			routes[i] = lobby
			return routes
		}
	}
	return append(routes, lobby)
}

func (s *session) navigationRooms(ctx context.Context) []backend.JumpRoom {
	routes := s.navigationRoutes()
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
	available := make([]backend.JumpRoom, 0, len(routes))
	for i, route := range routes {
		if eligible[i] {
			available = append(available, route)
		}
	}
	return available
}

func (s *session) joinNavigationRoom(ctx context.Context, code string) bool {
	code = strings.TrimSpace(code)
	for _, room := range s.navigationRoutes() {
		if !lobbyRoute(room) || !strings.EqualFold(room.Code, code) {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, time.Second)
		eligible := room.Backend.RoomJoinEligible(probeCtx, room.Room, s.playerID, s.playerName)
		cancel()
		if !eligible || !s.server.transferRouteCurrent(room) {
			return false
		}
		return s.jumpToRoomWithReturn(ctx, strings.TrimSpace(s.server.cfg.PublicGameHost), room,
			room.Backend.ID == s.server.cfg.DefaultBackendID)
	}
	return false
}
