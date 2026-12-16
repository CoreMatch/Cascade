package backend

import (
	"errors"
	"strings"
	"time"
)

const arenaObservationMaxAge = 15 * time.Second

var ErrArenaLobbyUnavailable = errors.New("default Arena lobby observation unavailable")

// ArenaLobbyObservation omits routing information and all member data.
type ArenaLobbyObservation struct {
	BackendID  string    `json:"backend_id"`
	Generation string    `json:"generation"`
	ObservedAt time.Time `json:"observed_at"`
	ReceivedAt time.Time `json:"received_at"`
	Players    int       `json:"players"`
	Capacity   int       `json:"capacity"`
	State      string    `json:"state"`
}

func (d *Directory) ArenaLobbyObservation(backendID, roomCode string, now time.Time) (ArenaLobbyObservation, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.arenaLobbyObservation(backendID, roomCode, now)
}

func (d *Directory) arenaLobbyObservation(backendID, roomCode string, now time.Time) (ArenaLobbyObservation, error) {
	state := d.backends[d.defaultID]
	if roomCode == "" || backendID != d.defaultID || state == nil ||
		!state.Healthy || state.Failures != 0 || state.Snapshot.BackendID != backendID ||
		!freshArenaTime(now, state.LastProbe) ||
		!freshArenaTime(now, state.LastSnapshot) ||
		!freshArenaTime(now, state.Snapshot.GeneratedAt) ||
		state.Snapshot.GeneratedAt.After(state.LastSnapshot) {
		return ArenaLobbyObservation{}, ErrArenaLobbyUnavailable
	}
	var lobby *Room
	for id, source := range d.backends {
		for i := range source.Snapshot.Rooms {
			candidate := &source.Snapshot.Rooms[i]
			if !strings.EqualFold(candidate.Code, roomCode) {
				continue
			}
			if id != d.defaultID || lobby != nil {
				return ArenaLobbyObservation{}, ErrArenaLobbyUnavailable
			}
			lobby = candidate
		}
	}
	if lobby == nil || lobby.MaxPlayers <= 0 || lobby.Players < 0 {
		return ArenaLobbyObservation{}, ErrArenaLobbyUnavailable
	}
	phase := "closed"
	switch {
	case lobby.InGame:
		phase = "in_game"
	case lobby.Players >= lobby.MaxPlayers:
		phase = "full"
	case lobby.ChatDiscoverable != nil && *lobby.ChatDiscoverable:
		phase = "open"
	}
	observed := state.Snapshot.GeneratedAt.UTC()
	return ArenaLobbyObservation{
		BackendID: backendID, Generation: observed.Format(time.RFC3339Nano),
		ObservedAt: observed, ReceivedAt: state.LastSnapshot.UTC(),
		Players: lobby.Players, Capacity: lobby.MaxPlayers, State: phase,
	}, nil
}

func freshArenaTime(now, observation time.Time) bool {
	return !observation.IsZero() && !observation.After(now) && now.Sub(observation) < arenaObservationMaxAge
}

// ArenaLobbyReturn is independent of publication, so admitted players can
// return during withdrawal. Require the same exact-instance guarantee as a jump.
func (d *Directory) ArenaLobbyReturn(backendID, roomCode string, port int, now time.Time) (JumpRoom, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	observation, err := d.arenaLobbyObservation(backendID, roomCode, now)
	if err != nil || observation.State != "open" || port <= 0 {
		return JumpRoom{}, false
	}
	state := d.backends[backendID]
	if !state.Snapshot.ExactJumpRoomBinding || len(state.Snapshot.Rooms) != 1 {
		return JumpRoom{}, false
	}
	room := state.Snapshot.Rooms[0]
	if room.CreatedAt.IsZero() {
		return JumpRoom{}, false
	}
	room.Members = nil
	return JumpRoom{Room: room, Port: port, Backend: state.Client, ExactBinding: true}, true
}
