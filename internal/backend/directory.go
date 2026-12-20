package backend

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"cascade/internal/config"
)

var (
	ErrUnknownRoom  = errors.New("room is not present in the backend directory")
	ErrRoomConflict = errors.New("room is claimed by multiple backends")
	ErrBackendDown  = errors.New("backend is not healthy")
)

type BackendState struct {
	Client       *Client
	Config       config.BackendConfig
	Healthy      bool
	Failures     int
	Successes    int
	LastProbe    time.Time
	Snapshot     Snapshot
	LastSnapshot time.Time
}

type Directory struct {
	mu            sync.RWMutex
	backends      map[string]*BackendState
	defaultID     string
	healthEvery   time.Duration
	snapshotEvery time.Duration
}

func NewDirectory(cfg config.Config) (*Directory, error) {
	if cfg.DefaultBackendID == "" {
		return nil, errors.New("default_backend_id is required")
	}
	d := &Directory{
		backends:      make(map[string]*BackendState),
		defaultID:     cfg.DefaultBackendID,
		healthEvery:   time.Duration(cfg.HealthIntervalSec) * time.Second,
		snapshotEvery: time.Duration(cfg.RoomSnapshotIntervalSec) * time.Second,
	}
	if d.healthEvery <= 0 {
		d.healthEvery = 5 * time.Second
	}
	if d.snapshotEvery <= 0 {
		d.snapshotEvery = 5 * time.Second
	}
	for _, item := range cfg.Backends {
		if item.ID == "" || item.ControlURL == "" || item.GameAddress == "" {
			return nil, errors.New("each backend requires id, control_url, and game_address")
		}
		if _, exists := d.backends[item.ID]; exists {
			return nil, fmt.Errorf("duplicate backend ID %q", item.ID)
		}
		client, err := NewClient(item, cfg.BackendClientCert, cfg.BackendClientKey, cfg.BackendCAPool)
		if err != nil {
			return nil, fmt.Errorf("configure backend %s: %w", item.ID, err)
		}
		if cfg.CommandCutover {
			client.commandCatalog = PlayerCatalogDigest
		}
		d.backends[item.ID] = &BackendState{Client: client, Config: item}
	}
	if d.backends[d.defaultID] == nil {
		return nil, fmt.Errorf("default backend %q is not configured", d.defaultID)
	}
	if err := d.validatePrefixes(); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *Directory) validatePrefixes() error {
	type prefixOwner struct{ prefix, id string }
	var prefixes []prefixOwner
	for id, state := range d.backends {
		for _, prefix := range state.Config.Prefixes {
			prefix = strings.ToUpper(strings.TrimSpace(prefix))
			if prefix == "" {
				return fmt.Errorf("backend %s has an empty room prefix", id)
			}
			for _, prior := range prefixes {
				if strings.HasPrefix(prefix, prior.prefix) || strings.HasPrefix(prior.prefix, prefix) {
					return fmt.Errorf("overlapping room prefixes %q (%s) and %q (%s)", prefix, id, prior.prefix, prior.id)
				}
			}
			prefixes = append(prefixes, prefixOwner{prefix: prefix, id: id})
		}
	}
	return nil
}

func (d *Directory) Start(ctx context.Context) {
	d.refreshHealth(ctx)
	d.refreshSnapshots(ctx)
	go func() {
		ticker := time.NewTicker(d.healthEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				d.refreshHealth(ctx)
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(d.snapshotEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				d.refreshSnapshots(ctx)
			}
		}
	}()
}

func (d *Directory) refreshHealth(ctx context.Context) {
	d.mu.RLock()
	states := make([]*BackendState, 0, len(d.backends))
	for _, state := range d.backends {
		states = append(states, state)
	}
	d.mu.RUnlock()

	var wg sync.WaitGroup
	for _, state := range states {
		state := state
		wg.Add(1)
		go func() {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			healthErr := state.Client.Health(probeCtx)
			now := time.Now().UTC()
			d.mu.Lock()
			recordHealthResult(state, healthErr, now)
			d.mu.Unlock()

		}()
	}
	wg.Wait()
}

func recordHealthResult(state *BackendState, probeErr error, at time.Time) {
	state.LastProbe = at
	if probeErr != nil {
		state.Failures++
		state.Successes = 0
		if state.Failures >= 3 || errors.Is(probeErr, errCommandCatalogMismatch) {
			state.Healthy = false
		}
		return
	}
	state.Failures = 0
	state.Successes++
	if state.Successes >= 2 {
		state.Healthy = true
	}
}

func (d *Directory) refreshSnapshots(ctx context.Context) {
	d.mu.RLock()
	states := make([]*BackendState, 0, len(d.backends))
	for _, state := range d.backends {
		states = append(states, state)
	}
	d.mu.RUnlock()

	var wg sync.WaitGroup
	for _, state := range states {
		state := state
		wg.Add(1)
		go func() {
			defer wg.Done()
			snapshotCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			snapshot, err := state.Client.Rooms(snapshotCtx)
			if err != nil {
				return
			}
			d.mu.Lock()
			state.Snapshot = snapshot
			state.LastSnapshot = time.Now().UTC()
			d.mu.Unlock()
		}()
	}
	wg.Wait()
}

func (d *Directory) Ready() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	state := d.backends[d.defaultID]
	return state != nil && state.Healthy
}

func (d *Directory) Default() (*Client, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	state := d.backends[d.defaultID]
	if state == nil {
		return nil, errors.New("default backend is not configured")
	}
	if !state.Healthy {
		return nil, ErrBackendDown
	}
	return state.Client, nil
}

// HealthyBackends returns a stable snapshot with the default backend first.
func (d *Directory) HealthyBackends() []*Client {
	d.mu.RLock()
	defer d.mu.RUnlock()
	clients := make([]*Client, 0, len(d.backends))
	for _, state := range d.backends {
		if state.Healthy {
			clients = append(clients, state.Client)
		}
	}
	sort.Slice(clients, func(i, j int) bool {
		a, b := clients[i].ID, clients[j].ID
		if a == d.defaultID || b == d.defaultID {
			return a == d.defaultID && b != d.defaultID
		}
		return a < b
	})
	return clients
}

func (d *Directory) RouteRoom(code string) (*Client, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	d.mu.RLock()
	defer d.mu.RUnlock()
	owner := ""
	for id, state := range d.backends {
		for _, room := range state.Snapshot.Rooms {
			if strings.EqualFold(room.Code, code) {
				if owner != "" && owner != id {
					return nil, ErrRoomConflict
				}
				owner = id
			}
		}
	}
	if owner == "" {
		bestLen := -1
		for id, state := range d.backends {
			for _, prefix := range state.Config.Prefixes {
				prefix = strings.ToUpper(strings.TrimSpace(prefix))
				if strings.HasPrefix(code, prefix) && len(prefix) > bestLen {
					owner = id
					bestLen = len(prefix)
				}
			}
		}
	}
	if owner == "" {
		owner = d.defaultID
	}
	state := d.backends[owner]
	if state == nil {
		return nil, errors.New("room route references an unknown backend")
	}
	if !state.Healthy {
		return nil, ErrBackendDown
	}
	return state.Client, nil
}

func (d *Directory) RouteInitial(code string) (*Client, error) {
	if strings.TrimSpace(code) == "" {
		return d.Default()
	}
	return d.RouteRoom(code)
}

// JumpRoom is a room whose backend's jump port targets that room alone.
type JumpRoom struct {
	Room
	Port         int
	Backend      *Client
	ExactBinding bool
}

// JumpRooms returns the current, unambiguous rooms reachable by a backend jump
// port. A backend-level listener cannot select a room on a multi-room backend.
func (d *Directory) JumpRooms(currentBackendID string) []JumpRoom {
	d.mu.RLock()
	defer d.mu.RUnlock()

	cutoff := time.Now().Add(-2 * d.snapshotEvery)
	claims := make(map[string]int)
	rooms := make([]JumpRoom, 0)
	for id, state := range d.backends {
		if state.LastSnapshot.Before(cutoff) || state.Snapshot.GeneratedAt.Before(cutoff) || state.Snapshot.BackendID != id {
			continue
		}
		for _, room := range state.Snapshot.Rooms {
			claims[strings.ToUpper(room.Code)]++
		}
		if id == currentBackendID || !state.Healthy || state.Config.JumpPort <= 0 || len(state.Snapshot.Rooms) != 1 {
			continue
		}
		room := state.Snapshot.Rooms[0]
		if room.Code == "" || room.InGame || room.MaxPlayers <= room.Players {
			continue
		}
		if room.ChatDiscoverable != nil && !*room.ChatDiscoverable {
			continue
		}
		room.Members = nil
		rooms = append(rooms, JumpRoom{
			Room: room, Port: state.Config.JumpPort, Backend: state.Client,
			ExactBinding: state.Snapshot.ExactJumpRoomBinding && !room.CreatedAt.IsZero(),
		})
	}
	rooms = slices.DeleteFunc(rooms, func(room JumpRoom) bool {
		return claims[strings.ToUpper(room.Code)] != 1
	})
	slices.SortFunc(rooms, func(a, b JumpRoom) int {
		return strings.Compare(strings.ToUpper(a.Code), strings.ToUpper(b.Code))
	})
	return rooms
}

// PublicationRoute is a backend's current claim to an exact published room.
type PublicationRoute struct {
	Room
	Backend      *Client
	RewriteQuery bool
}

// PublishedRoom requires a fresh, unique claim by the configured backend and
// an explicit guarantee that it verifies the selected room during binding.
func (d *Directory) PublishedRoom(backendID, code string) (PublicationRoute, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	cutoff := time.Now().Add(-2 * d.snapshotEvery)
	var route PublicationRoute
	claims := 0
	for id, state := range d.backends {
		if state.LastSnapshot.Before(cutoff) || state.Snapshot.GeneratedAt.Before(cutoff) || state.Snapshot.BackendID != id {
			continue
		}
		for _, room := range state.Snapshot.Rooms {
			if !strings.EqualFold(room.Code, code) {
				continue
			}
			claims++
			if id != backendID || !state.Healthy || !state.Snapshot.ExactRoomBinding ||
				!state.Snapshot.ExactRoomInstanceBinding || room.CreatedAt.IsZero() {
				continue
			}
			rewriteQuery := len(state.Snapshot.Rooms) > 1
			if rewriteQuery && state.Snapshot.RoomSelection != "preregister-query" {
				continue
			}
			switch room.ExternalRoomAccess {
			case "code-only", "code-and-lobby":
				route = PublicationRoute{Room: room, Backend: state.Client, RewriteQuery: rewriteQuery}
			}
		}
	}
	return route, claims == 1 && route.Backend != nil
}

// RoomCreatedAt returns the fresh instance creation time of an unambiguous
// room with this code, without requiring publication or jump bindings.
func (d *Directory) RoomCreatedAt(code string) (time.Time, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	cutoff := time.Now().Add(-2 * d.snapshotEvery)
	var created time.Time
	claims := 0
	for id, state := range d.backends {
		if state.LastSnapshot.Before(cutoff) || state.Snapshot.GeneratedAt.Before(cutoff) || state.Snapshot.BackendID != id {
			continue
		}
		for _, room := range state.Snapshot.Rooms {
			if strings.EqualFold(room.Code, code) {
				claims++
				created = room.CreatedAt
			}
		}
	}
	if claims != 1 || created.IsZero() {
		return time.Time{}, false
	}
	return created, true
}

func (d *Directory) SnapshotRooms() []Room {
	d.mu.RLock()
	defer d.mu.RUnlock()
	rooms := make([]Room, 0)
	for _, state := range d.backends {
		for _, room := range state.Snapshot.Rooms {
			room.Members = nil
			rooms = append(rooms, room)
		}
	}
	sort.Slice(rooms, func(i, j int) bool {
		return strings.ToUpper(rooms[i].Code) < strings.ToUpper(rooms[j].Code)
	})
	return rooms
}

func (d *Directory) Statuses() []Status {
	d.mu.RLock()
	defer d.mu.RUnlock()
	items := make([]Status, 0, len(d.backends))
	for id, state := range d.backends {
		items = append(items, Status{
			ID: id, Healthy: state.Healthy, Failures: state.Failures,
			Successes: state.Successes, LastProbe: state.LastProbe,
			LastSnapshot: state.LastSnapshot, RoomCount: len(state.Snapshot.Rooms),
			ControlURL: state.Client.ControlURL, GameAddress: state.Client.GameAddress,
			Transport:     state.Client.Transport.String(),
			ConflictRooms: d.conflictsForBackendLocked(id),
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items
}

func (d *Directory) conflictsForBackendLocked(backendID string) []string {
	owners := make(map[string]map[string]struct{})
	for id, state := range d.backends {
		for _, room := range state.Snapshot.Rooms {
			code := strings.ToUpper(room.Code)
			if owners[code] == nil {
				owners[code] = make(map[string]struct{})
			}
			owners[code][id] = struct{}{}
		}
	}
	var conflicts []string
	for code, ids := range owners {
		if _, belongs := ids[backendID]; belongs && len(ids) > 1 {
			conflicts = append(conflicts, code)
		}
	}
	sort.Strings(conflicts)
	return conflicts
}

func (d *Directory) BackendHealthy(id string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	state := d.backends[id]
	return state != nil && state.Healthy
}

func (d *Directory) Client(id string) (*Client, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	state, ok := d.backends[id]
	if !ok {
		return nil, false
	}
	return state.Client, true
}

func (d *Directory) SnapshotInterval() time.Duration {
	return d.snapshotEvery
}

// LobbyReturn resolves the healthy default lobby independently of player
// browsing. The destination still makes the live admission decision.
func (d *Directory) LobbyReturn(port int) (JumpRoom, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	state := d.backends[d.defaultID]
	cutoff := time.Now().Add(-2 * d.snapshotEvery)
	if port <= 0 || state == nil || !state.Healthy || state.LastSnapshot.Before(cutoff) ||
		state.Snapshot.GeneratedAt.Before(cutoff) || state.Snapshot.BackendID != d.defaultID ||
		!state.Snapshot.ExactJumpRoomBinding || len(state.Snapshot.Rooms) != 1 {
		return JumpRoom{}, false
	}
	room := state.Snapshot.Rooms[0]
	if room.Code == "" || room.CreatedAt.IsZero() || room.InGame || room.Players >= room.MaxPlayers {
		return JumpRoom{}, false
	}
	room.Members = nil
	return JumpRoom{Room: room, Port: port, Backend: state.Client, ExactBinding: true}, true
}
