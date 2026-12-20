package proxy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cascade/internal/backend"
	"cascade/internal/config"
	"cascade/internal/i18n"
	"cascade/internal/protocol"
	"cascade/internal/transfer"
)

const hostedSelectorPrefix = "~hosted~"

type hostedLobby struct {
	mu           sync.Mutex
	lobbyAddress string
	rooms        map[string]*hostedRoom
	tickets      map[string]*hostedTicket
	onClose      func(*hostedRoom)
}

type hostedRoom struct {
	code              string
	id                string
	nativeServerUUID  string
	manager           *backend.Client
	client            *backend.Client
	route             backend.HostedRoom
	done              chan struct{}
	active            bool
	public            bool // legacy manager visibility
	managedVisibility bool
	invitation        *hostedInvitation
	activating        atomic.Bool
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
	if h.rooms[room.code] == room {
		delete(h.rooms, room.code)
	}
	for key, ticket := range h.tickets {
		if ticket.room == room {
			delete(h.tickets, key)
		}
	}
	h.mu.Unlock()
	if h.onClose != nil {
		h.onClose(room)
	}
	closeHostedReservation(room.manager, room.id)
	if room.invitation != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		_, _ = room.invitation.write(ctx, room, "closed")
	}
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

// selectHostedManager uses direct loopback routes or a pinned manager tunnel.
func (s *Server) selectHostedManager(ctx context.Context, enhanced bool) (*backend.Client, bool) {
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
		if enhanced && !manager.SupportsHostedIdentityBinding() && !arenaBackendCompatible(s.cfg, manager.ID) {
			continue
		}
		if !manager.SupportsHostedTunnel() && !localHostedManager(manager) {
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

func (s *session) hostedLog(format string, args ...any) {
	if s.server != nil {
		s.server.logHosted("session %s "+format, append([]any{s.sessionID}, args...)...)
	}
}

func (s *Server) logHosted(format string, args ...any) {
	if s != nil && s.logger != nil {
		s.logger.Printf("[hosted] "+format, args...)
	}
}

func (s *session) createHostedRoom(ctx context.Context, announce bool) bool {
	if !s.hostedAvailable() {
		s.hostedLog("create refused: enhanced hosted entry unavailable")
		return false
	}
	manager, supported := s.server.selectHostedManager(ctx, s.arenaAdmission != nil)
	if manager == nil {
		s.hostedLog("create refused: no hosted manager with capacity (supported=%t)", supported)
		return false
	}
	if !s.claimEntry() {
		s.hostedLog("create refused: session already committed to entry")
		return false
	}
	if announce {
		s.reply(i18n.T(s.locale, "hosted.starting"))
	}
	startupCtx, cancel := context.WithTimeout(ctx, 50*time.Second)
	defer cancel()
	room, err := s.reserveHostedRoom(startupCtx, manager)
	if err != nil {
		s.hostedLog("reservation failed: manager=%s error=%v", manager.ID, err)
	} else if !s.authCacheCurrent() {
		s.hostedLog("entry refused: authentication changed during startup room=%s", room.id)
	} else if !s.dispatchHostedEntry(startupCtx, room, true) {
		s.hostedLog("entry dispatch failed: room=%s", room.id)
	} else {
		return true
	}
	if room != nil {
		go s.server.hosted.closeRoom(room)
	}
	s.entryCommitted.Store(false)
	if announce {
		s.reply(i18n.T(s.locale, "hosted.unavailable"))
	}
	return false
}

func (s *session) reserveHostedRoom(ctx context.Context, manager *backend.Client) (*hostedRoom, error) {
	var nativeServerUUID string
	if manager.SupportsHostedIdentityBinding() {
		observed := s.observedNativeServerUUID.Load()
		if observed == nil {
			return nil, errors.New("entry backend did not provide a native server UUID")
		}
		nativeServerUUID = *observed
	}
	reservation, err := manager.ReserveHostedRoom(ctx, s.playerID, rand.Text(), nativeServerUUID)
	if err != nil || reservation.ID == "" {
		return nil, fmt.Errorf("reserve hosted room: %w", err)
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
	if reservation.NativeServerUUID != nativeServerUUID || reservation.State != "ready" || reservation.Room == nil || reservation.Room.BackendID != id || reservation.Room.CreatedAt.IsZero() {
		return nil, fmt.Errorf("hosted reservation not ready: state=%s native_uuid_match=%t room_present=%t", reservation.State, reservation.NativeServerUUID == nativeServerUUID, reservation.Room != nil)
	}
	route := *reservation.Room
	client, err := s.server.hostedClient(manager, route)
	if err != nil {
		return nil, err
	}
	probe, cancel := context.WithTimeout(ctx, time.Second)
	err = client.Health(probe)
	cancel()
	// A tunneled route needs a reachable child and independent admission evidence.
	if client.Transport == backend.TransportMTLS {
		if err != nil {
			return nil, err
		}
		if reservation.Listed == nil || !client.SupportsAdmissionStatus() {
			return nil, errors.New("hosted manager tunnel requires exact admission and visibility")
		}
	}
	h := s.server.hosted
	room := &hostedRoom{id: id, nativeServerUUID: nativeServerUUID, manager: manager, client: client, route: route, done: make(chan struct{}), managedVisibility: reservation.Listed != nil}
	if s.server.gyllir != nil {
		if !room.managedVisibility || !room.client.SupportsAdmissionStatus() {
			return nil, errors.New("Gyllir room directories need exact Avalon admission and visibility")
		}
		retained = true
		return room, nil
	}
	if s.server.invitations != nil {
		if !room.managedVisibility || !room.client.SupportsAdmissionStatus() {
			return nil, errors.New("Gyllir room invitations need exact Avalon admission and visibility")
		}
		room.invitation = newHostedInvitation(s.server.invitations)
		retained = true
		return room, nil
	}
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

func localHostedManager(manager *backend.Client) bool {
	control, err := url.Parse(manager.ControlURL)
	return err == nil && loopbackEndpoint(control.Host) && loopbackEndpoint(manager.GameAddress)
}

func (s *Server) hostedClient(manager *backend.Client, route backend.HostedRoom) (*backend.Client, error) {
	var client *backend.Client
	var err error
	if manager.SupportsHostedTunnel() {
		client, err = manager.NewTunneledHostedClient(route, s.cfg.CommandCutover)
	} else {
		control, parseErr := url.Parse(route.ControlURL)
		if parseErr != nil || !localHostedManager(manager) || control.Scheme != "http" || control.User != nil || control.Path != "" ||
			control.RawQuery != "" || control.Fragment != "" || !loopbackEndpoint(control.Host) || !loopbackEndpoint(route.GameAddress) {
			return nil, errors.New("invalid hosted room endpoints")
		}
		client, err = backend.NewHostedClient(route, s.cfg.CommandCutover)
	}
	if err != nil {
		return nil, err
	}
	client.InheritHostedPlayerNavigation(manager)
	return client, nil
}
func loopbackEndpoint(address string) bool {
	host, portText, err := net.SplitHostPort(address)
	port, portErr := strconv.ParseUint(portText, 10, 16)
	return err == nil && portErr == nil && host == "127.0.0.1" && port > 0
}

func (s *session) joinHostedRoom(ctx context.Context, code string) bool {
	if !s.hostedAvailable() {
		return false
	}
	h := s.server.hosted
	h.mu.Lock()
	room := h.rooms[strings.ToUpper(strings.TrimSpace(code))]
	eligible := room != nil && room.active
	h.mu.Unlock()
	if !eligible {
		return false
	}
	if room.invitation != nil {
		request, cancel := context.WithTimeout(ctx, 4*time.Second)
		destination, err := room.invitation.api.Resolve(request, code)
		cancel()
		if err != nil || destination != room.invitation.destination {
			return false
		}
	}
	probe, cancel := context.WithTimeout(ctx, time.Second)
	_, eligible = room.currentListing(probe, false)
	cancel()
	if !eligible || !s.claimEntry() {
		return false
	}
	if s.dispatchHostedEntry(ctx, room, false) {
		return true
	}
	s.entryCommitted.Store(false)
	return false
}

func (s *session) hostedAvailable() bool {
	return s.server.hosted != nil && (s.arenaAdmission == nil || s.server.enhancedHostedPort() != 0)
}

func (s *Server) enhancedHostedPort() int {
	port := arenaMainTransferPort(s.cfg)
	ports, ready := s.liveArenaTransferPorts()
	if ready && slices.Contains(ports, port) {
		return port
	}
	return 0
}

func (s *session) dispatchHostedEntry(ctx context.Context, room *hostedRoom, creator bool) bool {
	enhanced := s.arenaAdmission != nil
	if !enhanced && (!s.readAdmission || !room.client.SupportsAdmissionStatus() || !room.managedVisibility) {
		return s.redirectToHosted(room, creator)
	}
	destination := s.server.hostedDestination(&hostedTicket{room: room, creator: creator})
	destination.entryClaimed = true
	req := transfer.Request{RequestID: rand.Text(), SourceSessionID: s.sessionID, TargetBackendID: room.client.ID,
		Room: &transfer.Room{Code: destination.Code, CreatedAt: destination.CreatedAt}}
	receipt, err := s.server.dispatchTransfer(ctx, s, transferKey{"", req.RequestID}, req, destination)
	if err != nil {
		s.hostedLog("transfer dispatch rejected: room=%s error=%v", room.id, err)
		return false
	}
	if receipt.State == "failed" || receipt.State == "expired" {
		s.hostedLog("transfer dispatch ended: room=%s state=%s reason=%s", room.id, receipt.State, receipt.Reason)
		return false
	}
	return true
}

func (s *Server) hostedDestination(ticket *hostedTicket) transferDestination {
	_, portText, _ := net.SplitHostPort(s.hosted.lobbyAddress)
	port, _ := strconv.Atoi(portText)
	room := ticket.room
	return transferDestination{
		JumpRoom: backend.JumpRoom{
			Backend: room.client, Port: port, ExactBinding: true,
			Room: backend.Room{Code: room.route.RoomCode, CreatedAt: room.route.CreatedAt},
		},
		hosted: ticket,
	}
}

func (s *Server) enhancedHostedIdentity(room *hostedRoom) bool {
	if room.nativeServerUUID != "" {
		return room.nativeServerUUID == arenaNativeServerUUID(s.cfg)
	}
	return arenaBackendCompatible(s.cfg, room.manager.ID)
}

func (s *Server) hostedTransferCurrent(ctx context.Context, target backend.JumpRoom, ticket *hostedTicket, enhanced bool) bool {
	room := ticket.room
	if !room.managedVisibility || !target.Backend.SupportsAdmissionStatus() || !target.ExactBinding ||
		target.Backend != room.client || target.Code != room.route.RoomCode || !target.CreatedAt.Equal(room.route.CreatedAt) {
		s.logHosted("transfer rejected: route binding mismatch visible=%t admission=%t exact=%t",
			room.managedVisibility, target.Backend.SupportsAdmissionStatus(), target.ExactBinding)
		return false
	}
	if enhanced && (target.Port != s.enhancedHostedPort() || !s.enhancedHostedIdentity(room)) {
		s.logHosted("transfer rejected: enhanced route mismatch port=%d expected=%d identity=%t",
			target.Port, s.enhancedHostedPort(), s.enhancedHostedIdentity(room))
		return false
	}
	state := "active"
	if ticket.creator {
		state = "ready"
	}
	if !room.checkReservation(ctx, state, false) {
		s.logHosted("transfer rejected: reservation continuity check failed state=%s", state)
		return false
	}
	if ticket.creator {
		return true
	}
	_, joinable := room.joinable(ctx)
	if !joinable {
		s.logHosted("transfer rejected: hosted room is not joinable")
	}
	return joinable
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
	if !room.activating.CompareAndSwap(false, true) {
		return
	}
	if err := room.manager.ActivateHostedRoom(ctx, room.id, entry.playerID); err != nil {
		go s.server.hosted.closeRoom(room)
		return
	}
	code := room.code
	if s.server.gyllir != nil {
		request, cancel := context.WithTimeout(ctx, 5*time.Second)
		assigned, err := s.server.gyllir.publishRoom(request, room)
		cancel()
		if err != nil {
			s.reply(i18n.T(locale, "hosted.unavailable"))
			go s.server.hosted.closeRoom(room)
			return
		}
		code = assigned
	} else if room.invitation != nil {
		request, cancel := context.WithTimeout(ctx, 5*time.Second)
		assigned, err := room.invitation.write(request, room, "private")
		cancel()
		if err != nil {
			s.reply(i18n.T(locale, "hosted.unavailable"))
			go s.server.hosted.closeRoom(room)
			return
		}
		code = assigned
	}
	h := s.server.hosted
	h.mu.Lock()
	if room.closed() {
		h.mu.Unlock()
		return
	}
	previous := room.code
	room.code, room.active = code, true
	if previous != "" && previous != code && h.rooms[previous] == room {
		delete(h.rooms, previous)
	}
	h.rooms[code] = room
	h.mu.Unlock()
	if room.invitation != nil {
		go room.invitation.renew(room)
	}
	s.reply(i18n.T(locale, "hosted.invitation", code))
}

func (s *session) publishHostedRoom(ctx context.Context, args string) {
	entry := s.hostedEntry
	if entry.room.client.SupportsHostedWorkflow() {
		if s.forwarded == nil {
			s.reply(i18n.T(s.locale, "hosted.publish_denied"))
			return
		}
		action, ok := s.requestLobbyAction(ctx, backend.LobbyStep{
			Event: "publish", Input: args, Capacity: "unsupported", Rooms: []backend.LobbyListing{},
		})
		if !ok {
			return
		}
		if action.Action != "publish" {
			if action.Action == "stay" {
				s.presentLobbyAction(action)
			}
			return
		}
		args = ""
	}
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
		if allowed && s.server.gyllir != nil {
			publish, publishCancel := context.WithTimeout(ctx, 5*time.Second)
			_, err := s.server.gyllir.publishRoom(publish, entry.room)
			publishCancel()
			allowed = err == nil && !entry.room.closed()
		} else if allowed && entry.room.invitation != nil {
			_, err := entry.room.invitation.write(request, entry.room, "public")
			allowed = err == nil && !entry.room.closed()
		}
	}
	if allowed {
		s.reply(i18n.T(s.locale, "hosted.listed", entry.room.code))
	} else {
		s.reply(i18n.T(s.locale, "hosted.publish_denied"))
	}
}

func (s *session) hostedListings(ctx context.Context) []backend.Room {
	return s.server.hosted.publicListingsFiltered(ctx, func(room *hostedRoom) bool {
		return s.arenaAdmission == nil || (room.managedVisibility && room.client.SupportsAdmissionStatus() &&
			s.server.enhancedHostedIdentity(room))
	})
}

func (h *hostedLobby) publicListingsFiltered(ctx context.Context, include func(*hostedRoom) bool) []backend.Room {
	h.mu.Lock()
	var rooms []*hostedRoom
	for _, room := range h.rooms {
		if room.active && (room.managedVisibility || room.public) &&
			(room.invitation == nil || room.invitation.listed()) && include(room) {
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
	return err == nil && !r.closed() && reservation.ID == r.id && reservation.State == state && reservation.NativeServerUUID == r.nativeServerUUID &&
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
