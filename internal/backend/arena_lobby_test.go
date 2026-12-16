package backend

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestArenaLobbyObservation(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name, backend, want string
		change              func(*BackendState, *BackendState)
	}{
		{name: "open", backend: "default", want: "open"},
		{name: "full", backend: "default", want: "full", change: func(a, _ *BackendState) { a.Snapshot.Rooms[0].Players = 10 }},
		{name: "in game", backend: "default", want: "in_game", change: func(a, _ *BackendState) { a.Snapshot.Rooms[0].InGame = true }},
		{name: "hidden", backend: "default", want: "closed", change: func(a, _ *BackendState) { a.Snapshot.Rooms[0].ChatDiscoverable = nil }},
		{name: "sibling is not default", backend: "sibling"},
		{name: "wrong snapshot identity", backend: "default", change: func(a, _ *BackendState) { a.Snapshot.BackendID = "sibling" }},
		{name: "duplicate room", backend: "default", change: func(a, b *BackendState) { b.Snapshot.Rooms = a.Snapshot.Rooms }},
		{name: "unhealthy default", backend: "default", change: func(a, _ *BackendState) { a.Healthy = false }},
		{name: "failed latest probe", backend: "default", change: func(a, _ *BackendState) { a.Failures = 1 }},
		{name: "stale health", backend: "default", change: func(a, _ *BackendState) { a.LastProbe = now.Add(-15 * time.Second) }},
		{name: "stale generation", backend: "default", change: func(a, _ *BackendState) { a.Snapshot.GeneratedAt = now.Add(-15 * time.Second) }},
		{name: "future generation", backend: "default", change: func(a, _ *BackendState) { a.Snapshot.GeneratedAt = now.Add(time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := &BackendState{
				Healthy: true, LastProbe: now, LastSnapshot: now,
				Snapshot: Snapshot{
					BackendID:   "default",
					GeneratedAt: now.Add(-time.Second),
					Rooms: []Room{{
						Code: "PRIVATE-ROOM", MaxPlayers: 10, Players: 3, ChatDiscoverable: new(true),
						Members: []RoomPlayer{{Name: "PRIVATE-MEMBER"}},
					}},
				},
			}
			sibling := &BackendState{Healthy: true, LastProbe: now}
			if tc.change != nil {
				tc.change(def, sibling)
			}
			d := &Directory{defaultID: "default", backends: map[string]*BackendState{"default": def, "sibling": sibling}}
			got, err := d.ArenaLobbyObservation(tc.backend, "PRIVATE-ROOM", now)
			if tc.want == "" {
				if !errors.Is(err, ErrArenaLobbyUnavailable) {
					t.Fatalf("projection should fail closed: %+v, %v", got, err)
				}
				return
			}
			if err != nil || got.State != tc.want || !got.ObservedAt.Equal(def.Snapshot.GeneratedAt) {
				t.Fatalf("unexpected projection: %+v, %v", got, err)
			}
			raw, err := json.Marshal(got)
			if err != nil || strings.Contains(string(raw), "PRIVATE-") {
				t.Fatalf("status should expose no private room data: %s, %v", raw, err)
			}
		})
	}
}
