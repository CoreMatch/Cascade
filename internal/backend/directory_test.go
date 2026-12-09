package backend

import (
	"errors"
	"testing"
	"time"

	"cascade/internal/config"
)

func TestRouteRoomUsesSnapshotThenPrefixThenDefault(t *testing.T) {
	a := &Client{ID: "a", ControlURL: "https://a"}
	b := &Client{ID: "b", ControlURL: "https://b"}
	d := &Directory{
		defaultID: "a",
		backends: map[string]*BackendState{
			"a": {Client: a, Healthy: true, Config: config.BackendConfig{ID: "a", Prefixes: []string{"A"}}, Snapshot: Snapshot{Rooms: []Room{{Code: "A123"}}}},
			"b": {Client: b, Healthy: true, Config: config.BackendConfig{ID: "b", Prefixes: []string{"B"}}},
		},
	}
	for code, expected := range map[string]string{"A123": "a", "B999": "b", "X999": "a"} {
		client, err := d.RouteRoom(code)
		if err != nil {
			t.Fatalf("route %s: %v", code, err)
		}
		if client.ID != expected {
			t.Errorf("route %s = %s, want %s", code, client.ID, expected)
		}
	}
}

func TestRouteRejectsConflictingRoomOwnership(t *testing.T) {
	d := &Directory{
		defaultID: "a",
		backends: map[string]*BackendState{
			"a": {Client: &Client{ID: "a"}, Healthy: true, Snapshot: Snapshot{Rooms: []Room{{Code: "DUP"}}}},
			"b": {Client: &Client{ID: "b"}, Healthy: true, Snapshot: Snapshot{Rooms: []Room{{Code: "DUP"}}}},
		},
	}
	if _, err := d.RouteRoom("DUP"); !errors.Is(err, ErrRoomConflict) {
		t.Fatalf("route error = %v, want ErrRoomConflict", err)
	}
}

func TestValidatePrefixesRejectsOverlap(t *testing.T) {
	d := &Directory{backends: map[string]*BackendState{
		"a": {Config: config.BackendConfig{Prefixes: []string{"RW"}}},
		"b": {Config: config.BackendConfig{Prefixes: []string{"RW-EU"}}},
	}}
	if err := d.validatePrefixes(); err == nil {
		t.Fatal("expected overlapping prefixes to fail")
	}
}

func TestSnapshotInterval(t *testing.T) {
	d := &Directory{snapshotEvery: 5 * time.Second}
	if d.SnapshotInterval() != 5*time.Second {
		t.Fatal("snapshot interval not preserved")
	}
}

func TestBackendHealthThresholdsAndRecovery(t *testing.T) {
	state := &BackendState{}
	now := time.Now().UTC()

	for i := 0; i < 2; i++ {
		recordHealthResult(state, errors.New("probe failed"), now.Add(time.Duration(i)*time.Second))
	}
	if state.Healthy {
		t.Fatal("backend became unhealthy before three consecutive failures")
	}
	recordHealthResult(state, errors.New("probe failed"), now.Add(2*time.Second))
	if state.Healthy || state.Failures != 3 {
		t.Fatalf("backend health after three failures: %+v", state)
	}

	recordHealthResult(state, nil, now.Add(3*time.Second))
	if state.Healthy {
		t.Fatal("backend recovered before two consecutive successes")
	}
	recordHealthResult(state, nil, now.Add(4*time.Second))
	if !state.Healthy || state.Successes != 2 || state.Failures != 0 {
		t.Fatalf("backend did not recover after two successes: %+v", state)
	}
}

func TestJumpRoomsRequireFreshAvailableExactRoutes(t *testing.T) {
	now := time.Now()
	state := func(id string, port int, rooms ...Room) *BackendState {
		return &BackendState{
			Config: config.BackendConfig{JumpPort: port}, Healthy: true, LastSnapshot: now,
			Snapshot: Snapshot{BackendID: id, GeneratedAt: now, Rooms: rooms},
		}
	}
	open := func(code string) Room { return Room{Code: code, MaxPlayers: 8} }
	hidden := false
	backends := map[string]*BackendState{
		"current": state("current", 5201, open("CURRENT")),
		"ready":   state("ready", 5202, open("READY")),
		"stale":   state("stale", 5203, open("STALE")),
		"full":    state("full", 5204, Room{Code: "FULL", MaxPlayers: 8, Players: 8}),
		"multi":   state("multi", 5205, open("ONE"), open("TWO")),
		"dup-1":   state("dup-1", 5206, open("dup")),
		"dup-2":   state("dup-2", 5207, open("DUP")),
		"down":    state("down", 5208, open("DOWN")),
		"no-jump": state("no-jump", 0, open("NOJUMP")),
		"hidden":  state("hidden", 5210, Room{Code: "HIDDEN", MaxPlayers: 8, ChatDiscoverable: &hidden}),
		"running": state("running", 5209, Room{Code: "RUNNING", MaxPlayers: 8, InGame: true}),
	}
	backends["stale"].Snapshot.GeneratedAt = now.Add(-time.Minute)
	backends["down"].Healthy = false
	d := &Directory{backends: backends, snapshotEvery: 5 * time.Second}
	got := d.JumpRooms("current")
	if len(got) != 1 || got[0].Code != "READY" || got[0].Port != 5202 {
		t.Fatalf("JumpRooms = %+v", got)
	}
}

func TestPublishedRoomRequiresFreshUniqueExactBackend(t *testing.T) {
	now := time.Now()
	room := Room{Code: "ARENA", ExternalRoomAccess: "code-only", CreatedAt: now}
	state := func(id string, rooms ...Room) *BackendState {
		return &BackendState{
			Client: &Client{ID: id}, Healthy: true, LastSnapshot: now,
			Snapshot: Snapshot{BackendID: id, GeneratedAt: now, Rooms: rooms, ExactRoomBinding: true, ExactRoomInstanceBinding: true},
		}
	}
	arena := state("backend-a", room)
	other := state("backend-b", Room{Code: "OTHER"})
	directory := &Directory{backends: map[string]*BackendState{"backend-a": arena, "backend-b": other}, snapshotEvery: time.Second}

	assertRoutable := func(expected bool) {
		t.Helper()
		route, ok := directory.PublishedRoom("backend-a", "ARENA")
		if ok != expected || (ok && route.Backend != arena.Client) {
			t.Fatalf("published room route = %v, available = %t, want %t", route, ok, expected)
		}
	}
	assertRoutable(true)
	arena.Snapshot.Rooms = append(arena.Snapshot.Rooms, Room{Code: "ANOTHER"})
	assertRoutable(false)
	arena.Snapshot.RoomSelection = "preregister-query"
	assertRoutable(true)

	other.Snapshot.Rooms = append(other.Snapshot.Rooms, room)
	assertRoutable(false)
	other.LastSnapshot = now.Add(-time.Minute)
	assertRoutable(true)

	arena.Snapshot.ExactRoomBinding = false
	assertRoutable(false)
	arena.Snapshot.ExactRoomBinding = true
	arena.Snapshot.Rooms = nil
	assertRoutable(false)
}
