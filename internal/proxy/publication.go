package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"cascade/internal/backend"
	"cascade/internal/config"
)

const (
	publicationLifetime = 30 * time.Second
	publicationInterval = 5 * time.Second
)

var errPublicationRejected = errors.New("publication service rejected the binding")

type publicationRoom struct {
	config.PublicationRoom
	id          string
	codeTarget  string
	lobbyTarget string
}

type publicationLease struct {
	DirectJoinCode string    `json:"directJoinCode"`
	Listed         bool      `json:"listed"`
	ExpiresAt      time.Time `json:"expiresAt"`
	RoomCreatedAt  time.Time `json:"roomCreatedAt"`
}

type publicationRequest struct {
	BackendID     string    `json:"backendId"`
	RoomCode      string    `json:"roomCode"`
	CodeTarget    string    `json:"codeTarget"`
	LobbyTarget   string    `json:"lobbyTarget,omitempty"`
	Title         string    `json:"title"`
	Players       int       `json:"players"`
	Capacity      int       `json:"capacity"`
	InGame        bool      `json:"inGame"`
	Joinable      bool      `json:"joinable"`
	LeaseSeconds  int       `json:"leaseSeconds"`
	RoomCreatedAt time.Time `json:"roomCreatedAt"`
}

type publication struct {
	baseURL   string
	token     string
	http      *http.Client
	directory *backend.Directory
	logger    *log.Logger
	rooms     map[string]publicationRoom

	mu        sync.RWMutex
	leases    map[string]publicationLease
	listening map[publicationIngress]bool
}

type publicationIngress struct {
	room  publicationRoom
	lobby bool
}

func (i publicationIngress) kind() string {
	if i.lobby {
		return "lobby"
	}
	return "code"
}

func newPublication(cfg config.Config, directory *backend.Directory, logger *log.Logger) (*publication, error) {
	settings := cfg.Publication
	if settings.BaseURL == "" && len(settings.Rooms) == 0 {
		return nil, nil
	}
	address, err := url.Parse(settings.BaseURL)
	if err != nil || address.Host == "" || address.User != nil || address.RawQuery != "" || address.Fragment != "" {
		return nil, errors.New("publication base_url must be an absolute service URL")
	}
	loopback := net.ParseIP(address.Hostname())
	if address.Scheme != "https" && !(address.Scheme == "http" && loopback != nil && loopback.IsLoopback()) {
		return nil, errors.New("publication base_url requires HTTPS or loopback HTTP")
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(cfg.PublicGameHost)), ".")
	if strings.ContainsAny(host, "[]/\\ \t\r\n") || (strings.Contains(host, ":") && net.ParseIP(host) == nil) {
		return nil, errors.New("public_game_host must be a hostname or an IP address without a port")
	}
	if settings.Token == "" || host == "" || len(settings.Rooms) == 0 {
		return nil, errors.New("publication requires a service token, public_game_host, and published rooms")
	}
	p := &publication{
		baseURL: strings.TrimRight(settings.BaseURL, "/"), token: settings.Token,
		directory: directory, logger: logger, rooms: make(map[string]publicationRoom),
		leases: make(map[string]publicationLease), listening: make(map[publicationIngress]bool),
		http: &http.Client{
			Timeout:       3 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	reserved := make(map[int]bool)
	for _, address := range []string{cfg.GameListenAddr, cfg.HTTPListenAddr} {
		if _, port, err := net.SplitHostPort(address); err == nil {
			if port, err := strconv.Atoi(port); err == nil {
				reserved[port] = true
			}
		}
	}
	for _, b := range cfg.Backends {
		reserved[b.JumpPort] = true
	}
	for _, room := range settings.Rooms {
		key := strings.ToUpper(strings.TrimSpace(room.Code))
		if key == "" || key != strings.ToUpper(room.Code) || p.rooms[key].id != "" {
			return nil, errors.New("published room codes must be nonempty and unique")
		}
		if _, ok := directory.Client(room.BackendID); !ok {
			return nil, fmt.Errorf("published room %q has an unknown backend", room.Code)
		}
		entry := publicationRoom{PublicationRoom: room}
		ports := []int{room.CodePort}
		if room.LobbyPort != 0 {
			ports = append(ports, room.LobbyPort)
		}
		for _, port := range ports {
			if port < 1 || port > 65535 || reserved[port] {
				return nil, fmt.Errorf("published room %q has an invalid or shared public port", room.Code)
			}
			reserved[port] = true
		}
		entry.codeTarget = net.JoinHostPort(host, strconv.Itoa(room.CodePort))
		if room.LobbyPort != 0 {
			entry.lobbyTarget = net.JoinHostPort(host, strconv.Itoa(room.LobbyPort))
		}
		entry.id = fmt.Sprintf("%x", sha256.Sum256([]byte(entry.codeTarget)))
		p.rooms[key] = entry
	}
	return p, nil
}

func (p *publication) run(ctx context.Context) {
	defer func() {
		withdrawCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		p.forEachRoom(func(room publicationRoom) {
			p.clearLease(room)
			p.withdraw(withdrawCtx, room)
		})
	}()
	ticker := time.NewTicker(publicationInterval)
	defer ticker.Stop()
	for {
		p.forEachRoom(func(room publicationRoom) { p.reconcile(ctx, room) })
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *publication) forEachRoom(visit func(publicationRoom)) {
	var workers sync.WaitGroup
	for _, room := range p.rooms {
		workers.Go(func() { visit(room) })
	}
	workers.Wait()
}

func (p *publication) reconcile(ctx context.Context, room publicationRoom) {
	route, ok := p.directory.PublishedRoom(room.BackendID, room.Code)
	if !ok || !p.isListening(room, false) || route.MaxPlayers < 1 || route.Players < 0 {
		p.clearLease(room)
		p.withdraw(ctx, room)
		return
	}
	p.mu.RLock()
	previous, registered := p.leases[room.id]
	p.mu.RUnlock()
	if registered && !previous.RoomCreatedAt.Equal(route.CreatedAt) {
		// Retain the retired instance until the adapter acknowledges revocation.
		// active rejects this lease because its instance differs from the route.
		if p.withdraw(ctx, room) {
			p.clearLease(room)
		}
		return
	}
	request := publicationRequest{
		BackendID: room.BackendID, RoomCode: route.Code, CodeTarget: room.codeTarget,
		Title: route.Title, Players: route.Players, Capacity: route.MaxPlayers, InGame: route.InGame, RoomCreatedAt: route.CreatedAt,
		Joinable: !route.InGame && route.Players < route.MaxPlayers, LeaseSeconds: int(publicationLifetime.Seconds()),
	}
	if route.ExternalRoomAccess == "code-and-lobby" && p.isListening(room, true) {
		request.LobbyTarget = room.lobbyTarget
	}
	var reply struct {
		Success bool             `json:"success"`
		Data    publicationLease `json:"data"`
	}
	started := time.Now()
	err := p.exchange(ctx, http.MethodPut, room.id, request, &reply)
	if err != nil {
		if errors.Is(err, errPublicationRejected) {
			p.clearLease(room)
		}
		p.logger.Printf("publication for room %s: update failed: %v", room.Code, err)
		return
	}
	lease := reply.Data
	if !reply.Success || strings.TrimSpace(lease.DirectJoinCode) == "" || !lease.ExpiresAt.After(time.Now()) ||
		!lease.RoomCreatedAt.Equal(route.CreatedAt) || (request.LobbyTarget == "" && lease.Listed) {
		p.clearLease(room)
		p.logger.Printf("publication for room %s: invalid lease", room.Code)
		return
	}
	if latest := started.Add(publicationLifetime); lease.ExpiresAt.After(latest) {
		lease.ExpiresAt = latest
	}
	p.mu.Lock()
	p.leases[room.id] = lease
	p.mu.Unlock()
}

func (p *publication) clearLease(room publicationRoom) {
	p.mu.Lock()
	delete(p.leases, room.id)
	p.mu.Unlock()
}

func (p *publication) withdraw(ctx context.Context, room publicationRoom) bool {
	if err := p.exchange(ctx, http.MethodDelete, room.id, nil, nil); err != nil {
		p.logger.Printf("publication for room %s: withdrawal failed: %v", room.Code, err)
		return false
	}
	return true
}

func (p *publication) exchange(ctx context.Context, method, id string, request, reply any) error {
	var body []byte
	if request != nil {
		var err error
		body, err = json.Marshal(request)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, p.baseURL+"/v1/rooms/"+id, bytes.NewReader(body))
	if err != nil {
		return errors.New("could not construct publication request")
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.http.Do(req)
	if err != nil {
		// Do not log adapter URLs or credentials.
		return errors.New("publication service request failed")
	}
	defer resp.Body.Close()
	if method == http.MethodDelete && (resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound) {
		return nil
	}
	if resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return errPublicationRejected
	}
	if method != http.MethodPut || resp.StatusCode != http.StatusOK {
		return fmt.Errorf("publication service returned HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(reply)
}

func (s *Server) listenForPublications(ctx context.Context) {
	for _, room := range s.publication.rooms {
		code, err := net.Listen("tcp", fmt.Sprintf(":%d", room.CodePort))
		if err != nil {
			s.logger.Printf("publication for room %s: Direct Join listener failed: %v", room.Code, err)
			continue
		}
		s.servePublication(ctx, publicationIngress{room: room}, code)
		if room.LobbyPort != 0 {
			lobby, err := net.Listen("tcp", fmt.Sprintf(":%d", room.LobbyPort))
			if err != nil {
				s.logger.Printf("publication for room %s: lobby listener failed: %v", room.Code, err)
				continue
			}
			s.servePublication(ctx, publicationIngress{room: room, lobby: true}, lobby)
		}
	}
}

func (s *Server) servePublication(ctx context.Context, ingress publicationIngress, listener net.Listener) {
	p := s.publication
	p.mu.Lock()
	p.listening[ingress] = true
	p.mu.Unlock()
	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()
	go func() {
		err := s.acceptGame(ctx, listener, func(conn net.Conn) {
			s.handleRoutedConnection(ctx, conn, "", &ingress)
		})
		p.mu.Lock()
		delete(p.listening, ingress)
		if !ingress.lobby {
			delete(p.leases, ingress.room.id)
		}
		p.mu.Unlock()
		if err != nil {
			s.logger.Printf("publication for room %s: %s listener stopped: %v", ingress.room.Code, ingress.kind(), err)
		}
	}()
}

func (p *publication) isListening(room publicationRoom, lobby bool) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.listening[publicationIngress{room: room, lobby: lobby}]
}

func (p *publication) active(room publicationRoom, lobby bool) (backend.PublicationRoute, publicationLease, bool) {
	route, ok := p.directory.PublishedRoom(room.BackendID, room.Code)
	if !ok || route.MaxPlayers < 1 || route.Players < 0 {
		return backend.PublicationRoute{}, publicationLease{}, false
	}
	p.mu.RLock()
	lease, exists := p.leases[room.id]
	codeListening := p.listening[publicationIngress{room: room}]
	lobbyListening := p.listening[publicationIngress{room: room, lobby: true}]
	p.mu.RUnlock()
	if !codeListening || !exists || !lease.ExpiresAt.After(time.Now()) ||
		!lease.RoomCreatedAt.Equal(route.CreatedAt) {
		return backend.PublicationRoute{}, publicationLease{}, false
	}
	lease.Listed = lease.Listed && lobbyListening && route.ExternalRoomAccess == "code-and-lobby"
	if lobby && !lease.Listed {
		return backend.PublicationRoute{}, publicationLease{}, false
	}
	return route, lease, true
}
