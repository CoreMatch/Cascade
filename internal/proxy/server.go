package proxy

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cascade/internal/auth"
	"cascade/internal/backend"
	"cascade/internal/config"
	"cascade/internal/database"
	"cascade/internal/plugin"
	"cascade/internal/protocol"
	"cascade/internal/redis"
)

// authCache is the subset of the Redis auth-state operations the session
// logic needs; tests substitute a fake.
type authCache interface {
	IsAuthenticated(gameUUID string) (string, bool)
	SetAuthenticated(gameUUID, haUserUUID string, ttl time.Duration) error
	RevokeAuthentication(context.Context, string, string) error
}

type rwArenaAdmissionClient interface {
	RegisterChallenge(context.Context, auth.RWArenaSelection, auth.RWArenaAttempt) error
	ConsumeChallenge(context.Context, auth.RWArenaAttempt) (*auth.RWArenaGrant, bool, error)
	SubmitPendingBinding(context.Context, auth.RWArenaAttempt, string, string) error
}

type Server struct {
	cfg       config.Config
	logger    *log.Logger
	db        database.Store
	rdb       authCache
	auth      *auth.Client
	directory *backend.Directory
	signer    *tokenSigner
	// plugins is the out-of-process plugin hub (Plugins.json); nil when no
	// manifest could be loaded is a startup error, an empty manifest yields a
	// hub that does nothing (zero regression).
	plugins      *plugin.Hub
	publication  *publication
	hosted       *hostedLobby
	competition  *competitionService
	arenaTLS     *tls.Config
	arenaAPI     rwArenaAdmissionClient
	armorialAPI  rwArmorialAdmission
	gyllirClient *auth.RWGyllirClient
	gyllir       *gyllirPublisher
	invitations  hostedInvitations
	armorialKey  []byte
	arenaRollout arenaRollout
	arenaPortsMu sync.RWMutex
	arenaPorts   map[int]context.Context
	connections  atomic.Int32
	transfers    transfers
}

func NewServer(cfg config.Config, logger *log.Logger, db database.Store, rdb *redis.Client, authClient *auth.Client, plugins *plugin.Hub) (*Server, error) {
	directory, err := backend.NewDirectory(cfg)
	if err != nil {
		return nil, err
	}
	signer, err := loadSigner(cfg.ProxyIssuer, cfg.ProxyKeyID, cfg.ProxyPrivateKeyPath)
	if err != nil {
		return nil, err
	}
	var cache authCache
	if rdb != nil {
		cache = rdb
	}
	arenaTLS, err := newArenaTLS(cfg.RWArena)
	if err != nil {
		return nil, err
	}
	var arenaAPI rwArenaAdmissionClient
	var armorialAPI rwArmorialAdmission
	var gyllirClient *auth.RWGyllirClient
	var gyllirPub *gyllirPublisher
	var invitations hostedInvitations
	var armorialKey []byte
	if settings := cfg.RWArena; settings.Enabled {
		if !auth.ValidArenaResource(settings.Resource) || settings.Resource == settings.AuthorizationResource ||
			settings.Principal == "" || settings.VerifierID == "" || settings.VerifierKey == "" ||
			settings.Principal == settings.AuthorizationClientID || settings.Principal == settings.VerifierID ||
			settings.AuthorizationClientID == settings.VerifierID {
			return nil, fmt.Errorf("configure rw_arena: independent management, authorization and verifier credentials are required")
		}
		if settings.ArmorialIssuer == "" {
			arenaAPI, err = auth.NewRWArenaClient(settings.APIURL, cfg.HRPAuthURL, settings.AuthorizationResource,
				settings.AuthorizationClientID, settings.ServiceKey)
		} else {
			if strings.TrimRight(settings.APIURL, "/") != settings.AuthorizationResource || arenaNativeServerUUID(cfg) == "" {
				return nil, errors.New("Gyllir requires the satellite resource and a pinned native server UUID")
			}
			armorialKey, err = hex.DecodeString(settings.ArmorialIdentityKey)
			if err != nil || len(armorialKey) != 32 {
				return nil, errors.New("Gyllir requires a 32-byte identity key")
			}
			armorialAPI, err = auth.NewRWArmorialClient(settings.APIURL, cfg.HRPAuthURL, settings.ArmorialIssuer,
				settings.Deployment, settings.AuthorizationClientID, settings.ServiceKey)
			if err == nil && cfg.HostedRoomsEnabled {
				invitations, err = auth.NewRWInvitations(settings.APIURL, cfg.HRPAuthURL,
					settings.Deployment, settings.Lobby, settings.AuthorizationClientID, settings.ServiceKey)
			}
			if err == nil {
				publisherID := settings.PublisherID
				if publisherID == "" {
					publisherID = settings.Deployment
				}
				gyllirClient, err = auth.NewRWGyllirClient(settings.APIURL, cfg.HRPAuthURL, settings.ArmorialIssuer,
					settings.Deployment, publisherID, settings.AuthorizationClientID, settings.ServiceKey)
				if err == nil {
					publisher, pubErr := newGyllirPublisher(cfg, gyllirClient, directory, armorialKey, logger, arenaTLS != nil)
					if pubErr != nil {
						return nil, fmt.Errorf("configure Gyllir publisher: %w", pubErr)
					}
					gyllirPub = publisher
				}
			}
		}
		if err != nil {
			return nil, fmt.Errorf("configure RW authorization client: %w", err)
		}
	}
	server := &Server{
		cfg: cfg, logger: logger, db: db, rdb: cache, auth: authClient,
		directory: directory, signer: signer, plugins: plugins,
		arenaTLS: arenaTLS, arenaAPI: arenaAPI, armorialAPI: armorialAPI,
		gyllirClient: gyllirClient, gyllir: gyllirPub, armorialKey: armorialKey,
		invitations: invitations,
		arenaRollout: arenaRollout{
			negotiating: arenaTLS != nil, publishing: arenaTLS != nil && cfg.RWArena.PublishLobby,
		},
	}
	if err := server.validate(); err != nil {
		return nil, err
	}
	if cfg.HostedRoomsEnabled {
		server.hosted, err = newHostedLobby(cfg)
		if err != nil {
			return nil, err
		}
	}
	if server.gyllir != nil {
		server.gyllir.hostedRooms = server.hostedRoomsSnapshot
		if server.hosted != nil {
			server.hosted.onClose = server.gyllir.roomClosed
		}
	}
	server.publication, err = newPublication(cfg, directory, logger)
	if err != nil {
		return nil, err
	}
	// The competition control plane exists whether or not any token is granted:
	// an empty grant table denies every request at the HTTP boundary instead of
	// making the surface look unimplemented.
	server.competition = newCompetitionService(server.DefaultBackend, logger)
	return server, nil
}

// jumpPortFor returns the configured public jump port of a backend (0 when
// the backend has no jump entry). Used by /goto and by MCA assignment
// routing — both steer clients through the proxy's own jump ports so backend
// addresses stay private.
func (s *Server) jumpPortFor(backendID string) int {
	for _, be := range s.cfg.Backends {
		if be.ID == backendID {
			return be.JumpPort
		}
	}
	return 0
}

func (s *Server) Directory() *backend.Directory { return s.directory }

// PluginStatuses 返回进程外插件的状态快照（/api/plugins 的数据源）。
// 无 hub（测试形态）时返回空切片，端点形状保持 {"plugins": []}。
func (s *Server) PluginStatuses() []plugin.PluginStatus {
	if s.plugins == nil {
		return []plugin.PluginStatus{}
	}
	return s.plugins.Status()
}

func (s *Server) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.directory.Start(ctx)

	// Lobby jump listeners: one extra public port per backend that declares
	// jump_port. A connection landing on a jump port routes straight to that
	// backend regardless of the Preregister room code — this is how a vanilla
	// client is steered from the lobby to a sub-server without the jump packet
	// ever carrying the backend's real address.
	for _, be := range s.cfg.Backends {
		if be.JumpPort <= 0 {
			continue
		}
		jumpAddr := net.JoinHostPort(be.JumpBindHost, strconv.Itoa(be.JumpPort))
		jln, err := net.Listen("tcp", jumpAddr)
		if err != nil {
			return err
		}
		s.logger.Printf("proxy jump listener for backend %s on %s", be.ID, jumpAddr)
		go func(l net.Listener) {
			<-ctx.Done()
			_ = l.Close()
		}(jln)
		go func(l net.Listener, backendID string) {
			if err := s.serveGame(ctx, l, backendID); err != nil {
				s.logger.Printf("proxy jump listener for backend %s exited: %v", backendID, err)
			}
		}(jln, be.ID)
	}

	ln, err := net.Listen("tcp", s.cfg.GameListenAddr)
	if err != nil {
		return err
	}
	s.logger.Printf("proxy game listener started on %s", s.cfg.GameListenAddr)
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	if s.publication != nil {
		s.listenForPublications(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.publication.run(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()
	}
	if s.gyllir != nil {
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.gyllir.Run(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()
	}
	return s.serveGame(ctx, ln, "")
}

func (s *Server) hostedRoomsSnapshot() []*hostedRoom {
	if s.hosted == nil {
		return nil
	}
	s.hosted.mu.Lock()
	defer s.hosted.mu.Unlock()
	rooms := make([]*hostedRoom, 0, len(s.hosted.rooms))
	for _, room := range s.hosted.rooms {
		rooms = append(rooms, room)
	}
	return rooms
}

// serveGame accepts game connections on ln until it closes. forcedBackendID is
// empty for the main listener (route by Preregister room code) and a backend ID
// for a jump listener (route straight to that backend).
func (s *Server) serveGame(ctx context.Context, ln net.Listener, forcedBackendID string) error {
	if s.arenaTLS != nil {
		if addr, ok := ln.Addr().(*net.TCPAddr); ok {
			s.arenaPortsMu.Lock()
			if s.arenaPorts == nil {
				s.arenaPorts = make(map[int]context.Context)
			}
			s.arenaPorts[addr.Port] = ctx
			s.arenaPortsMu.Unlock()
			defer func() {
				s.arenaPortsMu.Lock()
				delete(s.arenaPorts, addr.Port)
				s.arenaPortsMu.Unlock()
			}()
		}
	}
	return s.acceptGame(ctx, ln, func(conn net.Conn) {
		if s.arenaTLS != nil {
			deadline := time.Now().Add(arenaIngressTimeout)
			stream, enhanced, err := classifyArenaIngressWithTLS(ctx, conn, s.arenaTLSForConnection, deadline)
			if enhanced {
				defer s.finishArenaConnection()
			}
			if err != nil || ctx.Err() != nil {
				_ = conn.Close()
				return
			}
			if enhanced {
				v3 := s.handleRWConnectionV3
				if s.gyllirClient == nil || s.gyllir == nil {
					v3 = nil
				}
				admission, ok := handleRWConnectionWithV3(ctx, stream, s.cfg, forcedBackendID, s.arenaAPI, s.armorialAPI, s.liveArenaTransferPorts, func() bool {
					_, publishing := s.arenaRollout.snapshot()
					return publishing
				}, v3)
				if ok {
					_ = stream.SetDeadline(time.Time{})
					s.handleRoutedConnectionWithArena(ctx, stream, forcedBackendID, nil, admission)
				}
				_ = conn.Close()
				return
			}
			if err := conn.SetDeadline(time.Time{}); err != nil {
				_ = conn.Close()
				return
			}
			conn = stream
		}
		s.handleConnection(ctx, conn, forcedBackendID)
	})
}

func (s *Server) acceptGame(ctx context.Context, ln net.Listener, handle func(net.Conn)) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if !s.acquireConnection() {
			_ = conn.Close()
			continue
		}
		go func() {
			defer s.connections.Add(-1)
			handle(conn)
		}()
	}
}

func (s *Server) acquireConnection() bool {
	if s.cfg.MaxConnections <= 0 {
		s.connections.Add(1)
		return true
	}
	limit := int32(s.cfg.MaxConnections)
	for {
		current := s.connections.Load()
		if current >= limit {
			return false
		}
		if s.connections.CompareAndSwap(current, current+1) {
			return true
		}
	}
}

func (s *Server) Ready() bool { return s.directory.Ready() }

func (s *Server) Rooms() []backend.Room {
	rooms := s.directory.SnapshotRooms()
	for i := range rooms {
		rooms[i].DirectJoinCode, rooms[i].MultiplayerListed = "", nil
		if s.publication == nil {
			continue
		}
		if room, exists := s.publication.rooms[strings.ToUpper(rooms[i].Code)]; exists {
			if _, lease, ok := s.publication.active(room, false); ok {
				rooms[i].DirectJoinCode = lease.DirectJoinCode
				rooms[i].MultiplayerListed = new(lease.Listed)
			}
		}
	}
	return rooms
}

func (s *Server) BackendStatuses() []backend.Status { return s.directory.Statuses() }

func (s *Server) ArenaLobbyObservation() (backend.ArenaLobbyObservation, error) {
	return s.directory.ArenaLobbyObservation(s.cfg.DefaultBackendID, s.cfg.RWArena.Room, time.Now().UTC())
}

func (s *Server) liveArenaTransferPorts() ([]int, bool) {
	main := arenaMainTransferPort(s.cfg)
	if s.arenaTLS == nil || (s.armorialAPI == nil && (s.arenaAPI == nil || s.db == nil)) || main == 0 {
		return nil, false
	}
	ports, ok := arenaTransferPorts(s.cfg)
	if !ok {
		return nil, false
	}
	s.arenaPortsMu.RLock()
	defer s.arenaPortsMu.RUnlock()
	if ctx := s.arenaPorts[main]; ctx == nil || ctx.Err() != nil {
		return nil, false
	}
	for _, port := range ports {
		if ctx := s.arenaPorts[port]; ctx == nil || ctx.Err() != nil {
			return nil, false
		}
	}
	return ports, true
}

func (s *Server) DefaultBackend() (*backend.Client, error) { return s.directory.Default() }

func (s *Server) BackendForRoom(code string) (*backend.Client, error) {
	return s.directory.RouteRoom(code)
}

func (s *Server) CreateRoom(ctx context.Context, code string, body any) ([]byte, int, error) {
	client, err := s.directory.RouteInitial(code)
	if err != nil {
		return nil, 0, err
	}
	raw, status, err := client.Request(ctx, "POST", "/rooms/create", body)
	return raw, status, err
}

func (s *Server) RoomRequest(ctx context.Context, method, code, suffix string, body any) ([]byte, int, error) {
	client, err := s.directory.RouteRoom(code)
	if err != nil {
		return nil, 0, err
	}
	path := "/rooms/" + url.PathEscape(code) + suffix
	return client.Request(ctx, method, path, body)
}

func (s *Server) handleConnection(ctx context.Context, clientConn net.Conn, forcedBackendID string) {
	s.handleRoutedConnection(ctx, clientConn, forcedBackendID, nil)
}

const jumpRoomSelectorPrefix = "~goto~"

func jumpRoomSelector(room backend.JumpRoom) string {
	instance := room.CreatedAt.UTC().Format(time.RFC3339Nano) + " " + room.Code
	return jumpRoomSelectorPrefix + base64.RawURLEncoding.EncodeToString([]byte(instance))
}

func (s *Server) selectedJumpRoom(client *backend.Client, selector string) (backend.JumpRoom, bool) {
	for _, room := range s.directory.JumpRooms("") {
		if room.Backend == client && room.ExactBinding && jumpRoomSelector(room) == selector {
			return room, true
		}
	}
	return backend.JumpRoom{}, false
}

func (s *Server) arenaLobbyReturn() (backend.JumpRoom, bool) {
	ports, available, _ := s.ArenaLobbyRoutes()
	main := arenaMainTransferPort(s.cfg)
	if !available || !slices.Contains(ports, main) {
		return backend.JumpRoom{}, false
	}
	return s.directory.ArenaLobbyReturn(s.cfg.DefaultBackendID, s.cfg.RWArena.Room, main, time.Now().UTC())
}

func (s *Server) handleRoutedConnection(ctx context.Context, clientConn net.Conn, forcedBackendID string, ingress *publicationIngress) {
	s.handleRoutedConnectionWithArena(ctx, clientConn, forcedBackendID, ingress, nil)
}

func (s *Server) handleRoutedConnectionWithArena(ctx context.Context, clientConn net.Conn, forcedBackendID string, ingress *publicationIngress, arena *arenaAdmission) {
	defer clientConn.Close()
	if s.cfg.RegisterTimeoutSec > 0 {
		_ = clientConn.SetReadDeadline(time.Now().Add(time.Duration(s.cfg.RegisterTimeoutSec) * time.Second))
	}
	first, _, err := protocol.ReadPacketRaw(clientConn)
	if err != nil {
		return
	}
	if first.Type != protocol.TypePreregisterReceive {
		return
	}
	info, err := protocol.DecodePreregister(first.Body)
	if err != nil {
		s.sendKick(clientConn, "Invalid handshake")
		return
	}
	parsedQuery, queryOK := parsePreregisterQuery(info.Query)
	if !queryOK {
		s.sendKick(clientConn, "Invalid handshake")
		return
	}
	invitationCapability := parsedQuery.capabilities[invitationStateCapability]
	if strings.HasPrefix(info.Query, extQueryPrefix) {
		first, err = protocol.WithPreregisterQuery(first, parsedQuery.selector)
		if err != nil {
			return
		}
		info.Query = parsedQuery.selector
	}
	armorial := arena != nil && arena.profile != nil
	if armorial {
		if info.ClientVersion != 176 ||
			(info.Query != "" && ((!arena.transfer && !arena.v3) || !strings.HasPrefix(info.Query, jumpRoomSelectorPrefix))) {
			s.sendKick(clientConn, "Gyllir requires the selected lobby and game build")
			return
		}
	}

	// The main listener routes by the preregistration query. A jump port
	// targets its configured backend and can also pin a room instance.
	var upstream *backend.Client
	var expectedRoom string
	var lobbyRoomChooser, initialLobby bool
	var expectedRoomCreatedAt time.Time
	var hostedEntry *hostedTicket
	var movement *transferRecord
	var boundDestination *gyllirDestination
	if arena != nil && arena.v3 && arena.destination == nil {
		s.sendKick(clientConn, "This room entry is unavailable")
		return
	}
	var routedHostedRoom *hostedRoom
	if arena == nil {
		if selection, ok := selectionReference(info.Query); ok {
			destination, bindErr := s.bindNormalSelection(ctx, clientConn, selection)
			if bindErr != nil {
				s.sendKick(clientConn, "This room entry is unavailable")
				return
			}
			boundDestination = destination
			info.Query = ""
		}
	}
	if usesGyllirAdmissionDestination(arena, info.Query) {
		d := arena.destination
		client, code, createdAt, hosted, routeErr := s.routeGyllirDestination(ctx, d)
		if routeErr != nil {
			s.sendKick(clientConn, "This room entry is unavailable")
			return
		}
		upstream, expectedRoom, expectedRoomCreatedAt, routedHostedRoom = client, code, createdAt, hosted
		if d.Kind == "public_lobby" {
			initialLobby = true
			lobbyRoomChooser = (s.cfg.RequireChatSignIn || armorial) && s.cfg.LobbyRoomChooser
		}
		boundDestination = d
		first, err = protocol.WithPreregisterQuery(first, expectedRoom)
		if err != nil {
			return
		}
	} else if boundDestination != nil {
		client, code, createdAt, hosted, routeErr := s.routeGyllirDestination(ctx, boundDestination)
		if routeErr != nil {
			s.sendKick(clientConn, "This room entry is unavailable")
			return
		}
		upstream, expectedRoom, expectedRoomCreatedAt, routedHostedRoom = client, code, createdAt, hosted
		if boundDestination.Kind == "public_lobby" {
			initialLobby = true
			lobbyRoomChooser = (s.cfg.RequireChatSignIn || armorial) && s.cfg.LobbyRoomChooser
		}
		first, err = protocol.WithPreregisterQuery(first, expectedRoom)
		if err != nil {
			return
		}
	} else if ingress == nil && strings.HasPrefix(info.Query, transferPrefix) {
		port, ok := clientConn.LocalAddr().(*net.TCPAddr)
		if ok {
			movement = s.transfers.take(info.Query, port.Port, arena)
		}
		if movement == nil {
			s.logHosted("transfer ticket rejected: port=%d enhanced=%t", port.Port, arena != nil)
			s.sendKick(clientConn, s.transferFailureMessage(arena != nil))
			return
		}
		defer func() { s.transfers.finish(movement, "failed", "destination_not_admitted") }()
		room := movement.target
		hostedEntry = movement.hosted
		current := false
		if hostedEntry != nil {
			if hostedEntry.creator {
				defer s.hosted.closeRoom(hostedEntry.room)
			}
			probe, cancel := context.WithTimeout(ctx, time.Second)
			current = forcedBackendID == "" && s.hostedTransferCurrent(probe, room, hostedEntry, arena != nil)
			cancel()
		} else {
			current = (forcedBackendID == "" || forcedBackendID == room.Backend.ID) && s.transferRouteCurrent(room)
		}
		if !current {
			if hostedEntry != nil {
				s.logHosted("hosted transfer current check failed")
			}
			s.sendKick(clientConn, s.transferFailureMessage(arena != nil))
			return
		}
		if hostedEntry != nil {
			s.logHosted("hosted transfer accepted: creator=%t backend=%s", hostedEntry.creator, room.Backend.ID)
		}
		lobbyRoomChooser = movement.returnToLobby && s.cfg.LobbyRoomChooser

		upstream, expectedRoom, expectedRoomCreatedAt = room.Backend, room.Code, room.CreatedAt
		first, err = protocol.WithPreregisterQuery(first, expectedRoom)
		if err != nil {
			return
		}
	} else if ingress != nil {
		route, _, ok := s.publication.active(ingress.room, ingress.lobby)
		if !ok {
			s.sendKick(clientConn, "This room entry is unavailable")
			return
		}
		upstream, expectedRoom, expectedRoomCreatedAt = route.Backend, route.Code, route.CreatedAt
		if route.RewriteQuery {
			first, err = protocol.WithPreregisterQuery(first, expectedRoom)
			if err != nil {
				s.sendKick(clientConn, "This client cannot select the published room")
				return
			}
		}
	} else if forcedBackendID != "" {
		client, ok := s.directory.Client(forcedBackendID)
		if !ok || !s.directory.BackendHealthy(forcedBackendID) {
			s.sendKick(clientConn, "Backend unavailable")
			return
		}
		upstream = client
		info, err := protocol.DecodePreregister(first.Body)
		if err != nil {
			s.sendKick(clientConn, "Invalid handshake")
			return
		}
		if strings.HasPrefix(info.Query, jumpRoomSelectorPrefix) {
			room, ok := s.selectedJumpRoom(client, info.Query)
			if !ok {
				s.sendKick(clientConn, "This room entry is unavailable")
				return
			}
			expectedRoom, expectedRoomCreatedAt = room.Code, room.CreatedAt
			first, err = protocol.WithPreregisterQuery(first, expectedRoom)
			if err != nil {
				s.sendKick(clientConn, "This client cannot select the room")
				return
			}
		}
	} else {
		info, err := protocol.DecodePreregister(first.Body)
		if err != nil {
			s.sendKick(clientConn, "Invalid handshake")
			return
		}
		if strings.HasPrefix(info.Query, jumpRoomSelectorPrefix) {
			if arena == nil || !arena.transfer {
				s.sendKick(clientConn, "This room entry is unavailable")
				return
			}
			room, ok := s.arenaLobbyReturn()
			if !ok || jumpRoomSelector(room) != info.Query {
				s.sendKick(clientConn, "This room entry is unavailable")
				return
			}
			upstream, expectedRoom, expectedRoomCreatedAt = room.Backend, room.Code, room.CreatedAt
			first, err = protocol.WithPreregisterQuery(first, expectedRoom)
			if err != nil {
				s.sendKick(clientConn, "This client cannot select the room")
				return
			}
		} else if strings.HasPrefix(info.Query, hostedSelectorPrefix) {
			if arena != nil {
				s.sendKick(clientConn, "Enhanced room is unavailable")
				return
			}
			if s.hosted != nil {
				hostedEntry = s.hosted.useTicket(strings.TrimPrefix(info.Query, hostedSelectorPrefix))
			}
			if hostedEntry == nil {
				s.sendKick(clientConn, "This room entry is unavailable")
				return
			}
			if hostedEntry.creator {
				defer s.hosted.closeRoom(hostedEntry.room)
			}
			requiredState := "active"
			if hostedEntry.creator {
				requiredState = "ready"
			}
			probe, cancel := context.WithTimeout(ctx, time.Second)
			available := hostedEntry.room.checkReservation(probe, requiredState, false)
			cancel()
			if !available {
				s.sendKick(clientConn, "This room entry is unavailable")
				return
			}
			upstream, expectedRoom, expectedRoomCreatedAt = hostedEntry.room.client, hostedEntry.room.route.RoomCode, hostedEntry.room.route.CreatedAt
			first, err = protocol.WithPreregisterQuery(first, expectedRoom)
			if err != nil {
				return
			}
		} else {
			initialLobby = strings.TrimSpace(info.Query) == "" && (arena == nil || !arena.transfer)
			lobbyRoomChooser = (s.cfg.RequireChatSignIn || armorial) && s.cfg.LobbyRoomChooser && initialLobby
			upstream, err = s.directory.RouteInitial(info.Query)
			if err != nil {
				s.sendKick(clientConn, "No available backend")
				return
			}
		}
	}
	var arenaServerUUID string
	if arena != nil {
		arenaServerUUID = arenaNativeServerUUID(s.cfg)
		compatible := arenaBackendCompatible(s.cfg, upstream.ID)
		if hostedEntry != nil {
			compatible = s.enhancedHostedIdentity(hostedEntry.room)
		} else if routedHostedRoom != nil {
			compatible = s.enhancedHostedIdentity(routedHostedRoom)
		}
		if (arena.transfer || arenaServerUUID != "") && !compatible {
			s.sendKick(clientConn, "Enhanced room is unavailable")
			return
		}
	}
	sessionID, err := backend.NewSessionID()
	if err != nil {
		return
	}
	backendConn, err := upstream.DialGame(ctx)
	if err != nil {
		if movement != nil {
			s.sendKick(clientConn, s.transferFailureMessage(arena != nil))
		} else {
			s.sendKick(clientConn, "Backend unavailable")
		}
		return
	}
	defer backendConn.Close()
	if err := backend.WritePreamble(backendConn, sessionID); err != nil {
		return
	}
	if err := protocol.WritePacket(backendConn, first); err != nil {
		return
	}
	sess := &session{
		server: s, client: clientConn, backend: backendConn,
		backendClient: upstream, sessionID: sessionID, expectedRoom: expectedRoom, expectedRoomCreatedAt: expectedRoomCreatedAt, publicationIngress: ingress,
		writeMu: &sync.Mutex{}, lobbyRoomChooser: lobbyRoomChooser, initialLobby: initialLobby,
		readAdmission: upstream.SupportsAdmissionStatus(),
		hostedEntry:   hostedEntry, hostedTarget: routedHostedRoom, arenaAdmission: arena, arenaServerUUID: arenaServerUUID, movement: movement,
		invitationCapability: invitationCapability,
	}
	if s.gyllir != nil {
		destination := boundDestination
		backendID := ""
		if upstream != nil {
			backendID = upstream.ID
		}
		if destination == nil && hostedEntry != nil && hostedEntry.room != nil {
			if id, generation, ok := s.gyllir.roomIdentity(hostedEntry.room); ok {
				destination = &gyllirDestination{ID: id, Generation: generation}
			}
		}
		if destination == nil && routedHostedRoom != nil {
			if id, generation, ok := s.gyllir.roomIdentity(routedHostedRoom); ok {
				destination = &gyllirDestination{ID: id, Generation: generation}
			}
		}
		if destination == nil {
			if found, ok := s.gyllir.destinationForRoute(backendID, expectedRoom, expectedRoomCreatedAt); ok {
				destination = found
			}
		}
		if destination != nil {
			sess.startInvitationState(ctx, destination.ID, destination.Generation)
		}
	}
	sess.run(ctx)
}

func gyllirAdmissionDestination(arena *arenaAdmission) *gyllirDestination {
	if arena == nil || !arena.v3 || arena.transfer {
		return nil
	}
	return arena.destination
}

func usesGyllirAdmissionDestination(arena *arenaAdmission, query string) bool {
	if gyllirAdmissionDestination(arena) == nil {
		return false
	}
	// A v3 transfer carries a one-time server-side transfer selector and must
	// route through that ticket instead of the Gyllir lobby destination it came
	// from. A v3 reconnect has no selector and still follows the registered
	// Gyllir destination.
	return !arena.transfer || !strings.HasPrefix(query, transferPrefix)
}

func (s *Server) bindNormalSelection(ctx context.Context, conn net.Conn, selection string) (*gyllirDestination, error) {
	if s.gyllirClient == nil || s.gyllir == nil {
		return nil, errors.New("Gyllir selection binding is unavailable")
	}
	local, ok := conn.LocalAddr().(*net.TCPAddr)
	if !ok || local.Port < 1 || local.Port > 65535 {
		return nil, errors.New("selection listener is unavailable")
	}
	correlation, err := newOpaqueCorrelation()
	if err != nil {
		return nil, err
	}
	result, err := s.gyllirClient.BindSelection(ctx, auth.GyllirSelectionBindInput{
		RequestID: randText(), Selection: selection, Host: strings.TrimSpace(s.cfg.PublicGameHost),
		Port: local.Port, Mode: "normal", CorrelationID: correlation,
	})
	if err != nil {
		return nil, err
	}
	if result.Mode != "normal" || result.Port != local.Port ||
		(result.TransportRevision != 0 && result.TransportRevision != 2) ||
		!strings.EqualFold(strings.TrimSpace(result.Host), strings.TrimSpace(s.cfg.PublicGameHost)) {
		return nil, errors.New("selection does not match this entry")
	}
	destination, ok := s.gyllir.destination(result.Destination)
	if !ok || destination.Generation != result.Generation {
		return nil, errors.New("selection destination is unavailable")
	}
	return destination, nil
}

func (s *Server) routeGyllirDestination(ctx context.Context, dest *gyllirDestination) (*backend.Client, string, time.Time, *hostedRoom, error) {
	if dest == nil {
		return nil, "", time.Time{}, nil, errors.New("destination is unavailable")
	}
	if dest.Kind == "public_lobby" {
		client, ok := s.directory.Client(dest.BackendID)
		if !ok || !s.directory.BackendHealthy(dest.BackendID) {
			return nil, "", time.Time{}, nil, errors.New("destination backend is unavailable")
		}
		createdAt := dest.RoomCreatedAt
		if createdAt.IsZero() {
			if value, ok := s.directory.RoomCreatedAt(dest.RoomCode); ok {
				createdAt = value
			}
		}
		return client, dest.RoomCode, createdAt, nil, nil
	}
	if s.hosted != nil {
		s.hosted.mu.Lock()
		var match *hostedRoom
		for _, room := range s.hosted.rooms {
			if room == nil || room.closed() || room.client == nil || !room.active {
				continue
			}
			if room.client.ID != dest.BackendID {
				continue
			}
			if strings.EqualFold(room.route.RoomCode, dest.RoomCode) &&
				(dest.RoomCreatedAt.IsZero() || room.route.CreatedAt.Equal(dest.RoomCreatedAt)) {
				match = room
				break
			}
		}
		s.hosted.mu.Unlock()
		if match != nil {
			probe, cancel := context.WithTimeout(ctx, time.Second)
			reserved := match.checkReservation(probe, "active", false)
			cancel()
			if reserved {
				return match.client, match.route.RoomCode, match.route.CreatedAt, match, nil
			}
		}
	}
	return nil, "", time.Time{}, nil, errors.New("destination route is unavailable")
}

func newOpaqueCorrelation() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func (s *Server) sendKick(conn net.Conn, reason string) {
	_ = conn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
	_ = protocol.WritePacket(conn, protocol.EncodeKick(reason))
}

func (s *Server) validate() error {
	if s.cfg.RWArena.ArmorialRequireOnline && (!s.cfg.RWArena.Enabled || s.cfg.RWArena.ArmorialIssuer == "") {
		return errors.New("armorial_require_online requires Gyllir verification")
	}
	if s.cfg.CommandCutover && !s.cfg.RequireChatSignIn {
		return errors.New("command_cutover requires require_chat_sign_in")
	}

	if s.cfg.RequireChatSignIn {
		if s.db == nil || s.rdb == nil || s.auth == nil {
			return errors.New("require_chat_sign_in needs the database, Redis, and Armorial authentication")
		}
		entry, err := url.Parse(s.cfg.ChatRegistrationURL)
		if err != nil || (entry.Scheme != "https" && entry.Scheme != "http") || entry.Hostname() == "" || entry.User != nil {
			return errors.New("chat_registration_url must be a public HTTP or HTTPS registration page")
		}
	}
	if s.directory == nil || s.signer == nil {
		return errors.New("proxy is not initialized")
	}
	if s.cfg.MaxConnections < 0 {
		return fmt.Errorf("max_connections cannot be negative")
	}
	return nil
}
