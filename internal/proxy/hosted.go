package proxy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cascade/internal/backend"
	"cascade/internal/config"
	"cascade/internal/i18n"
	"cascade/internal/protocol"
)

const hostedSelectorPrefix = "~hosted~"

type hostedLobby struct {
	mu           sync.Mutex
	lobbyAddress string
	rooms        map[string]*hostedRoom
	tickets      map[string]*hostedTicket
}

type hostedRoom struct {
	code              string
	id                string
	manager           *backend.Client
	client            *backend.Client
	route             backend.HostedRoom
	done              chan struct{}
	active            bool
	public            bool // legacy manager visibility
	managedVisibility bool
}

type hostedTicket struct {
	source    *session
	room      *hostedRoom
	playerID  string
	accountID string
	creator   bool
}

func newHostedLobby(cfg config.Config) (*hostedLobby, error) {
	_, port, err := net.SplitHostPort(cfg.GameListenAddr)
	host := strings.TrimSpace(cfg.PublicGameHost)
	if err != nil || host == "" || !cfg.RequireChatSignIn || !cfg.LobbyRoomChooser {
		return nil, errors.New("hosted rooms require a public game address, chat sign-in and the lobby chooser")
	}
	return &hostedLobby{lobbyAddress: net.JoinHostPort(host, port), rooms: make(map[string]*hostedRoom), tickets: make(map[string]*hostedTicket)}, nil
}

func (r *hostedRoom) closed() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func (h *hostedLobby) closeRoom(room *hostedRoom) {
	h.mu.Lock()
	if room.closed() {
		h.mu.Unlock()
		return
	}
	close(room.done)
	delete(h.rooms, room.code)
	for key, ticket := range h.tickets {
		if ticket.room == room {
			delete(h.tickets, key)
		}
	}
	h.mu.Unlock()
	closeHostedReservation(room.manager, room.id)
}

func closeHostedReservation(client *backend.Client, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_ = client.CloseHostedRoom(ctx, id)
}

func (h *hostedLobby) cancelEntries(source *session) {
	h.mu.Lock()
	var abandon []*hostedRoom
	for key, ticket := range h.tickets {
		if ticket.source == source {
			delete(h.tickets, key)
			if ticket.creator {
				abandon = append(abandon, ticket.room)
			}
		}
	}
	h.mu.Unlock()
	for _, room := range abandon {
		go h.closeRoom(room)
	}
}

func (h *hostedLobby) useTicket(key string) *hostedTicket {
	h.mu.Lock()
	defer h.mu.Unlock()
	ticket := h.tickets[key]
	delete(h.tickets, key)
	if ticket != nil && !ticket.room.closed() {
		return ticket
	}
	return nil
}

// selectHostedManager only considers managers whose child loopback addresses
// are reachable from Cascade. A remote manager needs a registered child route.
func (s *Server) selectHostedManager(ctx context.Context) (*backend.Client, bool) {
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	managers := s.directory.HealthyBackends()
	type result struct {
		index    int
		capacity int
		err      error
	}
	results := make(chan result, len(managers))
	pending := 0
	for i, manager := range managers {
		control, err := url.Parse(manager.ControlURL)
		if err != nil || !loopbackEndpoint(control.Host) || !loopbackEndpoint(manager.GameAddress) {
			continue
		}
		pending++
		go func() {
			capacity, err := manager.HostedCapacity(probe)
			results <- result{i, capacity, err}
		}()
	}
	supported := false
	best := len(managers)
	record := func(reply result) {
		if reply.err != nil {
			return
		}
		supported = true
		if reply.capacity > 0 && reply.index < best {
			best = reply.index
		}
	}
	for pending > 0 && best != 0 {
		select {
		case reply := <-results:
			record(reply)
			pending--
		case <-probe.Done():
			for pending > 0 {
				select {
				case reply := <-results:
					record(reply)
					pending--
				default:
					pending = 0
				}
			}
		}
	}
	if ctx.Err() == nil && best < len(managers) {
		return managers[best], true
	}
	return nil, supported
}

func (s *session) createHostedRoom(ctx context.Context, announce bool) bool {
	manager, _ := s.server.selectHostedManager(ctx)
	if manager == nil || !s.claimEntry() {
		return false
	}
	if announce {
		s.reply(i18n.T(s.locale, "hosted.starting"))
	}
	startupCtx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	room, err := s.reserveHostedRoom(startupCtx, manager)
	if err == nil {
		if s.authCacheCurrent() {
			if s.redirectToHosted(room, true) {
				return true
			}
		}
		go s.server.hosted.closeRoom(room)
	}
	s.entryCommitted.Store(false)
	if announce {
		s.reply(i18n.T(s.locale, "hosted.unavailable"))
	}
	return false
}

func (s *session) reserveHostedRoom(ctx context.Context, manager *backend.Client) (*hostedRoom, error) {
	reservation, err := manager.ReserveHostedRoom(ctx, s.playerID, rand.Text())
	if err != nil || reservation.ID == "" {
		return nil, errors.New("hosted room reservation failed")
	}
	id := reservation.ID
	retained := false
	defer func() {
		if !retained {
			go closeHostedReservation(manager, id)
		}
	}()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for reservation.State == "starting" {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			reservation, err = manager.HostedReservation(ctx, id)
			if err != nil {
				return nil, err
			}
		}
	}
	if reservation.State != "ready" || reservation.Room == nil || reservation.Room.BackendID != id || reservation.Room.CreatedAt.IsZero() {
		return nil, errors.New("hosted room did not become ready")
	}
	route := *reservation.Room
	control, err := url.Parse(route.ControlURL)
	if err != nil || control.Scheme != "http" || control.User != nil || control.Path != "" || control.RawQuery != "" || control.Fragment != "" || !loopbackEndpoint(control.Host) || !loopbackEndpoint(route.GameAddress) {
		return nil, errors.New("invalid hosted room endpoints")
	}
	client, err := backend.NewHostedClient(route, s.server.cfg.CommandCutover)
	if err != nil {
		return nil, err
	}
	// Older children may not advertise optional state capabilities.
	probe, cancel := context.WithTimeout(ctx, time.Second)
	_ = client.Health(probe)
	cancel()
	h := s.server.hosted
	room := &hostedRoom{id: id, manager: manager, client: client, route: route, done: make(chan struct{}), managedVisibility: reservation.Listed != nil}
	var directoryRooms []backend.Room
	if s.server.directory != nil {
		directoryRooms = s.server.directory.SnapshotRooms()
	}
	reservedCodes := make(map[string]bool, len(directoryRooms))
	for _, listed := range directoryRooms {
		reservedCodes[strings.ToUpper(listed.Code)] = true
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	const digits = 10_000
	for range 32 {
		value, err := rand.Int(rand.Reader, big.NewInt(26*digits))
		if err != nil {
			return nil, err
		}
		n := value.Int64()
		code := fmt.Sprintf("%c%04d", 'A'+n/digits, n%digits)
		if h.rooms[code] == nil && !reservedCodes[code] {
			room.code = code
			h.rooms[code] = room
			retained = true
			return room, nil
		}
	}
	return nil, errors.New("could not allocate a hosted room code")
}

func loopbackEndpoint(address string) bool {
	host, portText, err := net.SplitHostPort(address)
	port, portErr := strconv.ParseUint(portText, 10, 16)
	return err == nil && portErr == nil && host == "127.0.0.1" && port > 0
}

func (s *session) joinHostedRoom(ctx context.Context, code string) bool {
	h := s.server.hosted
	h.mu.Lock()
	room := h.rooms[strings.ToUpper(code)]
	eligible := room != nil && room.active
	h.mu.Unlock()
	if !eligible {
		return false
	}
	probe, cancel := context.WithTimeout(ctx, time.Second)
	_, eligible = room.currentListing(probe, false)
	cancel()
	if !eligible || !s.claimEntry() {
		return false
	}
	if s.redirectToHosted(room, false) {
		return true
	}
	s.entryCommitted.Store(false)
	return false
}

func (s *session) redirectToHosted(room *hostedRoom, creator bool) bool {
	h := s.server.hosted
	key := rand.Text()
	h.mu.Lock()
	if room.closed() {
		h.mu.Unlock()
		return false
	}
	h.tickets[key] = &hostedTicket{room: room, source: s, playerID: s.playerID, accountID: s.haUserUUID, creator: creator}
	h.mu.Unlock()
	time.AfterFunc(20*time.Second, func() {
		if ticket := h.useTicket(key); ticket != nil && creator {
			h.closeRoom(room)
		}
	})
	if err := s.writeHostedReconnect(h.lobbyAddress + "/" + hostedSelectorPrefix + key); err != nil {
		h.useTicket(key)
		return false
	}
	return true
}

func (s *session) writeHostedReconnect(address string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.writeReconnectLocked(address)
}

func (s *session) writeReconnectLocked(address string) error {
	_ = s.client.SetWriteDeadline(time.Now().Add(time.Second))
	defer s.client.SetWriteDeadline(time.Time{})
	return protocol.WritePacket(s.client, protocol.EncodeReconnect(address))
}

func (s *session) confirmHostedAdmission(ctx context.Context, locale string) {
	entry := s.hostedEntry
	if !entry.creator {
		return
	}
	room := entry.room
	if err := room.manager.ActivateHostedRoom(ctx, room.id, entry.playerID); err != nil {
		go s.server.hosted.closeRoom(room)
		return
	}
	h := s.server.hosted
	h.mu.Lock()
	if !room.closed() {
		room.active = true
	}
	h.mu.Unlock()
	s.reply(i18n.T(locale, "hosted.invitation", room.code))
}

func (s *session) publishHostedRoom(ctx context.Context, args string) {
	entry := s.hostedEntry
	h := s.server.hosted
	h.mu.Lock()
	allowed := strings.TrimSpace(args) == "" && entry.creator && entry.room.active && !entry.room.closed()
	if allowed && !entry.room.managedVisibility {
		entry.room.public = true
	}
	h.mu.Unlock()
	if allowed && entry.room.managedVisibility {
		request, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		allowed = s.authCacheCurrent() && entry.room.manager.SetHostedVisibility(request, entry.room.id,
			entry.playerID, entry.room.route.CreatedAt, true) == nil && !entry.room.closed()
	}
	if allowed {
		s.reply(i18n.T(s.locale, "hosted.listed", entry.room.code))
	} else {
		s.reply(i18n.T(s.locale, "hosted.publish_denied"))
	}
}

func (h *hostedLobby) publicListings(ctx context.Context) []backend.Room {
	h.mu.Lock()
	var rooms []*hostedRoom
	for _, room := range h.rooms {
		if room.active && (room.managedVisibility || room.public) {
			rooms = append(rooms, room)
		}
	}
	h.mu.Unlock()
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var wg sync.WaitGroup
	results := make([]backend.Room, len(rooms))
	for i, room := range rooms {
		wg.Go(func() {
			if status, ok := room.currentListing(probe, true); ok {
				status.Code = room.code
				results[i] = status
			}
		})
	}
	wg.Wait()
	var listings []backend.Room
	for _, listing := range results {
		if listing.Code != "" {
			listings = append(listings, listing)
		}
	}
	sort.Slice(listings, func(i, j int) bool { return listings[i].Code < listings[j].Code })
	return listings
}

// checkReservation verifies the manager still points to this exact child.
func (r *hostedRoom) checkReservation(ctx context.Context, state string, requireListed bool) bool {
	if !r.managedVisibility {
		return !r.closed()
	}
	reservation, err := r.manager.HostedReservation(ctx, r.id)
	return err == nil && !r.closed() && reservation.ID == r.id && reservation.State == state &&
		reservation.Room != nil && reservation.Room.BackendID == r.route.BackendID &&
		reservation.Room.RoomCode == r.route.RoomCode && reservation.Room.CreatedAt.Equal(r.route.CreatedAt) &&
		reservation.Room.GameAddress == r.route.GameAddress && reservation.Room.ControlURL == r.route.ControlURL &&
		(!requireListed || (reservation.Listed != nil && *reservation.Listed))
}

func (r *hostedRoom) currentListing(ctx context.Context, requireListed bool) (backend.Room, bool) {
	if !r.checkReservation(ctx, "active", requireListed) {
		return backend.Room{}, false
	}
	return r.joinable(ctx)
}

func (r *hostedRoom) joinable(ctx context.Context) (backend.Room, bool) {
	snapshot, err := r.client.Rooms(ctx)
	if err != nil || !snapshot.ExactRoomInstanceBinding || len(snapshot.Rooms) != 1 || r.closed() {
		return backend.Room{}, false
	}
	room := snapshot.Rooms[0]
	return room, room.Code == r.route.RoomCode && room.CreatedAt.Equal(r.route.CreatedAt) && !room.InGame && room.Players < room.MaxPlayers
}
