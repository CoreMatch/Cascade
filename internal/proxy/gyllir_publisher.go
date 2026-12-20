package proxy

import (
	"context"
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"

	"cascade/internal/auth"
	"cascade/internal/backend"
	"cascade/internal/config"
)

const (
	gyllirHeartbeat       = 5 * time.Second
	gyllirFreshnessMillis = 15000
	gyllirLabelLimit      = 15
)

type gyllirAssignment struct {
	Destination string
	Generation  string
	Code        string
	State       string
	Expires     time.Time
}

type gyllirDestination struct {
	ID               string
	Generation       string
	Kind             string
	State            string
	Access           string
	Label            string
	Host             string
	Port             int
	Capacity         int
	Occupancy        int
	BackendID        string
	RoomCode         string
	RoomCreatedAt    time.Time
	EvidenceAgeMS    int
	CreationTime     *time.Time
	RouteRevision    int64
	Revision         int64
	Assignment       gyllirAssignment
	AssignmentActive bool
}

type gyllirPersisted struct {
	Epoch        int64                          `json:"writer_epoch"`
	Destinations map[string]gyllirPersistedDest `json:"destinations"`
}

type gyllirPersistedDest struct {
	Revision   int64  `json:"revision"`
	Generation string `json:"generation"`
	State      string `json:"state"`
	Closed     bool   `json:"closed"`
}

type gyllirPendingUpsert struct {
	RequestID string
	Created   time.Time
	Input     auth.GyllirPublisherUpsertInput
}

type gyllirPendingWithdraw struct {
	RequestID string
	Input     auth.GyllirPublisherWithdrawInput
}

type gyllirPublisher struct {
	client    *auth.RWGyllirClient
	cfg       config.Config
	key       []byte
	directory *backend.Directory
	logger    *log.Logger
	host      string
	port      int
	mode      string
	lobby     string

	registerMu       sync.Mutex
	mu               sync.Mutex
	epoch            int64
	code             string
	registered       bool
	live             map[string]*gyllirDestination
	tombstones       map[string]*gyllirDestination
	pendingUpserts   map[string]*gyllirPendingUpsert
	pendingWithdraws map[string]*gyllirPendingWithdraw
	statePath        string
	subscribers      map[chan gyllirAssignment]struct{}
	hostedRooms      func() []*hostedRoom
}

func newGyllirPublisher(cfg config.Config, client *auth.RWGyllirClient, directory *backend.Directory,
	key []byte, logger *log.Logger, tlsEnabled bool) (*gyllirPublisher, error) {
	settings := cfg.RWArena
	if cfg.PublicGameHost == "" || settings.Lobby == "" || len(settings.Deployment) == 0 || len(settings.Deployment) > 64 {
		return nil, errors.New("Gyllir publisher requires public_game_host, deployment_id and lobby_id")
	}
	_, portText, err := net.SplitHostPort(cfg.GameListenAddr)
	if err != nil {
		return nil, errors.New("Gyllir publisher requires a game listen port")
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("Gyllir publisher requires a valid game listen port")
	}
	mode := settings.PublisherMode
	if mode == "" {
		if tlsEnabled {
			mode = "enhanced"
		} else {
			mode = "normal"
		}
	}
	if mode != "normal" && mode != "enhanced" {
		return nil, errors.New("Gyllir publisher_mode must be normal or enhanced")
	}
	client.SetPublicLobby(settings.Lobby)
	statePath := ""
	if cfg.DBPath != "" {
		statePath = filepath.Join(filepath.Dir(cfg.DBPath), "gyllir-publisher.json")
	}
	p := &gyllirPublisher{
		client: client, cfg: cfg, key: key, directory: directory, logger: logger,
		host: strings.TrimSpace(cfg.PublicGameHost), port: port, mode: mode, lobby: settings.Lobby,
		live: make(map[string]*gyllirDestination), tombstones: make(map[string]*gyllirDestination),
		pendingUpserts:   make(map[string]*gyllirPendingUpsert),
		pendingWithdraws: make(map[string]*gyllirPendingWithdraw),
		statePath:        statePath, subscribers: make(map[chan gyllirAssignment]struct{}),
	}
	p.load()
	return p, nil
}

func (p *gyllirPublisher) publisherID() string {
	if p.cfg.RWArena.PublisherID != "" {
		return p.cfg.RWArena.PublisherID
	}
	return p.cfg.RWArena.Deployment
}

func (p *gyllirPublisher) deriveID(kind string, parts ...string) string {
	mac := hmac.New(sha256.New, p.key)
	mac.Write([]byte("gyllir-destination-v1\x00" + kind + "\x00" + strings.Join(parts, "\x00")))
	sum := mac.Sum(nil)
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:16])
}

func (p *gyllirPublisher) lobbyDestinationID() string {
	return p.deriveID("public_lobby", p.cfg.RWArena.Deployment, p.lobby)
}

func (p *gyllirPublisher) roomDestinationID(kind, generation string) string {
	return p.deriveID(kind, p.cfg.RWArena.Deployment, p.lobby, generation)
}

func (p *gyllirPublisher) load() {
	if p.statePath == "" {
		return
	}
	raw, err := os.ReadFile(p.statePath)
	if err != nil {
		return
	}
	var saved gyllirPersisted
	if json.Unmarshal(raw, &saved) != nil {
		return
	}
	for destination, record := range saved.Destinations {
		if destination == p.lobbyDestinationID() || record.Generation == "" {
			continue
		}
		p.tombstones[destination] = &gyllirDestination{
			ID: destination, Generation: record.Generation, Revision: record.Revision,
			State: record.State, Host: p.host, Port: p.port,
		}
	}
}

func (p *gyllirPublisher) persistLocked() {
	if p.statePath == "" {
		return
	}
	saved := gyllirPersisted{Epoch: p.epoch, Destinations: make(map[string]gyllirPersistedDest)}
	for id, d := range p.live {
		saved.Destinations[id] = gyllirPersistedDest{Revision: d.Revision, Generation: d.Generation, State: d.State}
	}
	for id, d := range p.tombstones {
		saved.Destinations[id] = gyllirPersistedDest{Revision: d.Revision, Generation: d.Generation, State: "closed", Closed: true}
	}
	raw, err := json.Marshal(saved)
	if err != nil {
		return
	}
	dir := filepath.Dir(p.statePath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return
	}
	tmp := p.statePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		return
	}
	_ = os.Rename(tmp, p.statePath)
}

func (p *gyllirPublisher) Run(ctx context.Context) {
	ticker := time.NewTicker(gyllirHeartbeat)
	defer ticker.Stop()
	p.reconcile(ctx)
	for {
		select {
		case <-ctx.Done():
			p.withdrawAll()
			return
		case <-ticker.C:
			p.reconcile(ctx)
		}
	}
}

func (p *gyllirPublisher) withdrawAll() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p.mu.Lock()
	all := make([]*gyllirDestination, 0, len(p.live)+len(p.tombstones))
	for _, d := range p.live {
		// The public lobby keeps its stable destination identity and lobby code
		// reservation across restarts. Withdrawing it closes the generation
		// permanently, so let freshness expire instead.
		if d.Kind == "public_lobby" {
			continue
		}
		all = append(all, d)
	}
	for _, d := range p.tombstones {
		if d.Kind == "public_lobby" {
			continue
		}
		all = append(all, d)
	}
	epoch := p.epoch
	p.mu.Unlock()
	for _, d := range all {
		if d.Revision > 0 && d.Generation != "" {
			_, err := p.client.WithdrawDestination(ctx, auth.GyllirPublisherWithdrawInput{
				RequestID: randText(), Deployment: p.cfg.RWArena.Deployment, PublicLobby: p.lobby,
				Publisher: p.publisherID(), WriterEpoch: epoch, Destination: d.ID,
				Generation: d.Generation, ExpectedRevision: d.Revision,
			})
			p.logOp(ctx, "withdraw", d.ID, d.Generation, resultOutcome(err), 0)
		}
	}
}

// roomIdentity derives the publisher destination identity for a hosted room
// even before its activation upsert completes.
func (p *gyllirPublisher) roomIdentity(room *hostedRoom) (string, string, bool) {
	if room == nil || room.client == nil || room.route.CreatedAt.IsZero() || room.route.RoomCode == "" {
		return "", "", false
	}
	kind := "player_room"
	if room.managedVisibility {
		kind = "delegated_room"
	}
	generation := room.route.CreatedAt.UTC().Format(time.RFC3339Nano)
	return p.roomDestinationID(kind, generation+":"+room.route.RoomCode), generation, true
}

// roomClosed withdraws a closed hosted room destination immediately instead
// of waiting for the next heartbeat reconciliation.
func (p *gyllirPublisher) roomClosed(room *hostedRoom) {
	if room == nil || room.client == nil {
		return
	}
	p.mu.Lock()
	var closings []*gyllirDestination
	for id, d := range p.live {
		if d.Kind == "public_lobby" || d.BackendID != room.client.ID ||
			!strings.EqualFold(d.RoomCode, room.route.RoomCode) ||
			(!d.RoomCreatedAt.IsZero() && !d.RoomCreatedAt.Equal(room.route.CreatedAt)) {
			continue
		}
		delete(p.live, id)
		p.tombstones[id] = d
		closings = append(closings, d)
	}
	epoch := p.epoch
	p.persistLocked()
	p.mu.Unlock()
	for _, d := range closings {
		target := d
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			p.withdrawOne(ctx, epoch, target)
		}()
	}
}

func (p *gyllirPublisher) currentEpoch() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.epoch
}

func randText() string {
	return crand.Text()
}

func (p *gyllirPublisher) logOp(_ context.Context, operation, destination, generation, outcome string, elapsed time.Duration) {
	p.logger.Printf("[gyllir] publisher=%s operation=%s destination=%s generation=%s mode=%s outcome=%s elapsed_ms=%d",
		p.publisherID(), operation, destination, generation, p.mode, outcome, elapsed.Milliseconds())
}

func resultOutcome(err error) string {
	if err == nil {
		return "ok"
	}
	var decision *auth.RWArenaDecisionError
	if errors.As(err, &decision) {
		if decision.Code != "" {
			return decision.Code
		}
		return "status_" + strconv.Itoa(decision.Status)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout"
	}
	return "unavailable"
}

func (p *gyllirPublisher) reconcile(ctx context.Context) {
	if !p.ensureRegistered(ctx) {
		return
	}
	desired := p.desiredDestinations(ctx)
	p.mu.Lock()
	epoch := p.epoch
	p.mu.Unlock()

	closing, blocked := p.collectClosing(desired)
	for _, d := range closing {
		if p.withdrawOne(ctx, epoch, d) {
			delete(blocked, d.ID)
		}
	}
	ids := make([]string, 0, len(desired))
	for id := range desired {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if blocked[id] {
			continue
		}
		p.upsertOne(ctx, epoch, desired[id])
	}
}

func (p *gyllirPublisher) collectClosing(desired map[string]*gyllirDestination) ([]*gyllirDestination, map[string]bool) {
	blocked := make(map[string]bool)
	closing := make(map[string]*gyllirDestination)
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, d := range p.live {
		want := desired[id]
		if d.Kind == "public_lobby" {
			if want == nil {
				// The public lobby keeps its stable destination identity while
				// evidence is temporarily unavailable; Gyllir freshness expires it.
				continue
			}
			if d.State != "closed" && want.Generation != d.Generation {
				// A stable lobby destination rebinds its generation in place
				// through upsertOne; old selections are invalidated by Gyllir.
				continue
			}
		}
		if want == nil || d.State == "closed" || want.Generation != d.Generation {
			delete(p.live, id)
			if want != nil && want.Generation != d.Generation {
				blocked[id] = true
			}
			p.tombstones[id] = d
			closing[id] = d
		}
	}
	for id, d := range p.tombstones {
		want := desired[id]
		if want != nil && want.Generation == d.Generation {
			delete(p.tombstones, id)
			continue
		}
		if d.Kind == "public_lobby" && want != nil && want.Generation != d.Generation {
			delete(p.tombstones, id)
			continue
		}
		closing[id] = d
	}
	p.persistLocked()
	list := make([]*gyllirDestination, 0, len(closing))
	for _, d := range closing {
		list = append(list, d)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	return list, blocked
}

func (p *gyllirPublisher) upsertOne(ctx context.Context, epoch int64, next *gyllirDestination) error {
	if next == nil {
		return errors.New("destination is unavailable")
	}
	p.mu.Lock()
	pending := p.pendingUpserts[next.ID]
	if pending != nil && (time.Since(pending.Created) > 10*time.Second ||
		pending.Input.Generation != next.Generation || pending.Input.Kind != next.Kind) {
		// The cached evidence has aged past a useful retry window or the
		// destination generation changed. Rebuild the upsert with fresh evidence.
		delete(p.pendingUpserts, next.ID)
		pending = nil
	}
	if pending == nil {
		revision := int64(1)
		if previous := p.live[next.ID]; previous != nil &&
			(previous.Generation == next.Generation || next.Kind == "public_lobby") {
			revision = previous.Revision + 1
		} else if tombstone := p.tombstones[next.ID]; tombstone != nil &&
			(tombstone.Generation == next.Generation || next.Kind == "public_lobby") {
			revision = tombstone.Revision + 1
		}
		input := auth.GyllirPublisherUpsertInput{
			RequestID: randText(), Deployment: p.cfg.RWArena.Deployment, PublicLobby: p.lobby,
			Publisher: p.publisherID(), WriterEpoch: epoch, Revision: revision,
			Destination: next.ID, Generation: next.Generation, Kind: next.Kind, State: next.State,
			Capacity: next.Capacity, Occupancy: next.Occupancy, Access: next.Access, Label: next.Label,
			Host: next.Host, Port: next.Port, RouteRevision: max(1, next.RouteRevision), EvidenceAgeMS: next.EvidenceAgeMS,
			Build: 176, Mode: p.mode, CreationTime: next.CreationTime,
		}
		pending = &gyllirPendingUpsert{RequestID: input.RequestID, Created: time.Now(), Input: input}
		p.pendingUpserts[next.ID] = pending
	}
	input := pending.Input
	p.mu.Unlock()

	started := time.Now()
	result, err := p.client.UpsertDestination(ctx, input)
	elapsed := time.Since(started)
	if err != nil {
		p.logOp(ctx, "upsert", next.ID, next.Generation, resultOutcome(err), elapsed)
		if isGyllirConflict(err) {
			p.mu.Lock()
			delete(p.pendingUpserts, next.ID)
			p.registered = false
			p.mu.Unlock()
		}
		return err
	}
	p.logOp(ctx, "upsert", next.ID, next.Generation, "ok", elapsed)
	next.Revision = result.Revision
	if next.Kind == "public_lobby" {
		next.Assignment = gyllirAssignment{
			Destination: next.ID, Generation: next.Generation, Code: p.registeredCode(),
			State: "public", Expires: result.Deadline,
		}
	} else if result.Assignment != nil {
		next.Assignment = gyllirAssignment{
			Destination: next.ID, Generation: next.Generation, Code: result.Assignment.Code,
			State: result.Assignment.State, Expires: result.Assignment.Expires,
		}
	}
	next.AssignmentActive = next.Assignment.Code != "" && next.Assignment.Expires.After(time.Now())
	p.mu.Lock()
	delete(p.pendingUpserts, next.ID)
	p.live[next.ID] = next
	delete(p.tombstones, next.ID)
	p.persistLocked()
	p.mu.Unlock()
	p.notify(next.Assignment, next.AssignmentActive)
	return nil
}

func (p *gyllirPublisher) withdrawOne(ctx context.Context, epoch int64, d *gyllirDestination) bool {
	if d == nil {
		return true
	}
	if d.Revision == 0 || d.Generation == "" {
		p.mu.Lock()
		delete(p.tombstones, d.ID)
		p.persistLocked()
		p.mu.Unlock()
		return true
	}
	p.mu.Lock()
	pending := p.pendingWithdraws[d.ID]
	if pending == nil {
		input := auth.GyllirPublisherWithdrawInput{
			RequestID: randText(), Deployment: p.cfg.RWArena.Deployment, PublicLobby: p.lobby,
			Publisher: p.publisherID(), WriterEpoch: epoch, Destination: d.ID,
			Generation: d.Generation, ExpectedRevision: d.Revision,
		}
		pending = &gyllirPendingWithdraw{RequestID: input.RequestID, Input: input}
		p.pendingWithdraws[d.ID] = pending
	}
	input := pending.Input
	p.mu.Unlock()
	started := time.Now()
	_, err := p.client.WithdrawDestination(ctx, input)
	elapsed := time.Since(started)
	p.logOp(ctx, "withdraw", d.ID, d.Generation, resultOutcome(err), elapsed)
	if err != nil {
		if isGyllirConflict(err) {
			p.mu.Lock()
			delete(p.pendingWithdraws, d.ID)
			p.registered = false
			p.mu.Unlock()
		}
		return false
	}
	p.mu.Lock()
	delete(p.pendingWithdraws, d.ID)
	if tombstone := p.tombstones[d.ID]; tombstone != nil &&
		tombstone.Generation == d.Generation && tombstone.Revision == d.Revision {
		delete(p.tombstones, d.ID)
	}
	p.persistLocked()
	p.mu.Unlock()
	if d.AssignmentActive || d.Assignment.Code != "" {
		p.notify(gyllirAssignment{Destination: d.ID, Generation: d.Generation}, false)
	}
	return true
}

func (p *gyllirPublisher) resetRegistration() {
	p.mu.Lock()
	p.registered = false
	p.mu.Unlock()
}

func (p *gyllirPublisher) ensureRegistered(ctx context.Context) bool {
	p.registerMu.Lock()
	defer p.registerMu.Unlock()
	p.mu.Lock()
	if p.registered && p.epoch > 0 {
		p.mu.Unlock()
		return true
	}
	p.mu.Unlock()
	revisions := []int{2}
	if p.mode == "enhanced" {
		revisions = []int{2, 3}
	}
	input := auth.GyllirPublisherRegisterInput{
		RequestID: randText(), Deployment: p.cfg.RWArena.Deployment, Publisher: p.publisherID(),
		Kind: "cascade", PublicLobby: p.lobby, Host: p.host, Port: p.port,
		ProtocolRevisions: revisions, Build: 176, Mode: p.mode,
	}
	started := time.Now()
	result, err := p.client.RegisterPublisher(ctx, input)
	elapsed := time.Since(started)
	if err != nil {
		p.logOp(ctx, "register", p.lobbyDestinationID(), "", resultOutcome(err), elapsed)
		return false
	}
	p.mu.Lock()
	p.epoch = result.WriterEpoch
	p.code = result.Code
	p.registered = true
	p.persistLocked()
	p.mu.Unlock()
	p.logOp(ctx, "register", p.lobbyDestinationID(), "", "ok", elapsed)
	return true
}

func (p *gyllirPublisher) registeredCode() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.code
}

func (p *gyllirPublisher) desiredDestinations(ctx context.Context) map[string]*gyllirDestination {
	desired := make(map[string]*gyllirDestination)
	if observation, err := p.directory.ArenaLobbyObservation(p.cfg.DefaultBackendID, p.cfg.RWArena.Room, time.Now().UTC()); err == nil {
		age := time.Since(observation.ObservedAt).Milliseconds()
		if age < 0 {
			age = 0
		}
		if age <= gyllirFreshnessMillis {
			createdAt, hasCreatedAt := p.directory.RoomCreatedAt(p.cfg.RWArena.Room)
			// The public lobby keeps one destination identity and its durable
			// lobby code reservation. A replacement downstream lobby changes
			// the instance creation time, so Gyllir rebinds the generation in
			// place and invalidates selections from the previous route.
			generation := "lobby-" + p.deriveID("lobby-generation", p.cfg.RWArena.Deployment, p.lobby)[:16]
			routeRevision := int64(1)
			if hasCreatedAt && !createdAt.IsZero() {
				generation = "lobby-" + createdAt.UTC().Format(time.RFC3339Nano)
				routeRevision = createdAt.UTC().UnixNano()
				if routeRevision < 1 {
					routeRevision = 1
				}
			}
			state := observation.State
			switch state {
			case "open", "full", "in_game":
			case "closed", "disabled":
				state = "disabled"
			default:
				state = "disabled"
			}
			label := sanitizeGyllirLabel(p.lobby, "Cascade Lobby")
			id := p.lobbyDestinationID()
			desired[id] = &gyllirDestination{
				ID: id, Generation: generation, Kind: "public_lobby", State: state, Access: "public",
				Label: label, Host: p.host, Port: p.port, Capacity: observation.Capacity,
				Occupancy: observation.Players, BackendID: p.cfg.DefaultBackendID, RoomCode: p.cfg.RWArena.Room,
				RoomCreatedAt: createdAt, EvidenceAgeMS: int(age), RouteRevision: routeRevision,
			}
		}
	}
	if p.cfg.HostedRoomsEnabled && p.hostedRooms != nil {
		for _, room := range p.hostedRooms() {
			if room == nil || room.route.CreatedAt.IsZero() || !room.active || room.closed() {
				continue
			}
			if dest, ok := p.hostedDestination(ctx, room); ok {
				desired[dest.ID] = dest
			}
		}
	}
	return desired
}

func (p *gyllirPublisher) hostedDestination(ctx context.Context, room *hostedRoom) (*gyllirDestination, bool) {
	if room == nil || room.client == nil || room.route.CreatedAt.IsZero() || room.closed() {
		return nil, false
	}
	probe, cancel := context.WithTimeout(ctx, time.Second)
	snapshot, err := room.client.Rooms(probe)
	cancel()
	if err != nil || !snapshot.ExactRoomInstanceBinding || len(snapshot.Rooms) != 1 {
		return nil, false
	}
	info := snapshot.Rooms[0]
	if info.Code != room.route.RoomCode || !info.CreatedAt.Equal(room.route.CreatedAt) {
		return nil, false
	}
	age := time.Since(snapshot.GeneratedAt)
	if age < 0 {
		age = 0
	}
	if age.Milliseconds() > gyllirFreshnessMillis {
		return nil, false
	}
	generation := room.route.CreatedAt.UTC().Format(time.RFC3339Nano)
	kind := "player_room"
	if room.managedVisibility {
		kind = "delegated_room"
	}
	access := "code-only"
	switch info.ExternalRoomAccess {
	case "code-and-lobby":
		access = "code-and-lobby"
	case "code-only":
		access = "code-only"
	default:
		if room.public || (room.invitation != nil && room.invitation.listed()) {
			access = "public"
		}
	}
	state := "open"
	if info.InGame {
		state = "in_game"
	} else if info.MaxPlayers > 0 && info.Players >= info.MaxPlayers {
		state = "full"
	}
	label := sanitizeGyllirLabel(info.Title, "Player Room")
	id := p.roomDestinationID(kind, generation+":"+room.route.RoomCode)
	created := room.route.CreatedAt.UTC()
	return &gyllirDestination{
		ID: id, Generation: generation, Kind: kind, State: state, Access: access,
		Label: label, Host: p.host, Port: p.port, Capacity: max(1, info.MaxPlayers),
		Occupancy: info.Players, BackendID: room.client.ID, RoomCode: room.route.RoomCode,
		RoomCreatedAt: room.route.CreatedAt, EvidenceAgeMS: int(age.Milliseconds()), CreationTime: &created,
		RouteRevision: 1,
	}, true
}

// publishRoom upserts one hosted room destination and returns its assigned
// room code only after Gyllir acknowledges the listing.
func (p *gyllirPublisher) publishRoom(ctx context.Context, room *hostedRoom) (string, error) {
	if !p.ensureRegistered(ctx) {
		return "", errors.New("Gyllir publisher is unavailable")
	}
	dest, ok := p.hostedDestination(ctx, room)
	if !ok {
		return "", errors.New("hosted room evidence is unavailable")
	}
	epoch := p.currentEpoch()
	if err := p.upsertOne(ctx, epoch, dest); err != nil {
		return "", err
	}
	assignment, active := p.assignment(dest.ID)
	if !active || assignment.Code == "" {
		return "", errors.New("hosted room assignment is unavailable")
	}
	return assignment.Code, nil
}

func sanitizeGyllirLabel(raw, fallback string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		value = fallback
	}
	var out []rune
	for _, r := range value {
		if unicode.IsControl(r) || strings.ContainsRune(",<>:/\\&", r) {
			r = ' '
		}
		out = append(out, r)
	}
	text := strings.TrimSpace(string(out))
	for len(utf16.Encode([]rune(text))) > gyllirLabelLimit {
		runes := []rune(text)
		text = strings.TrimSpace(string(runes[:len(runes)-1]))
	}
	if text == "" {
		text = "Cascade"
	}
	return text
}

func isGyllirConflict(err error) bool {
	var decision *auth.RWArenaDecisionError
	return errors.As(err, &decision) && decision.Code == "rw_attempt_conflict"
}

func (p *gyllirPublisher) notify(assignment gyllirAssignment, active bool) {
	if !active {
		assignment = gyllirAssignment{Destination: assignment.Destination, Generation: assignment.Generation}
	}
	p.mu.Lock()
	subscribers := make([]chan gyllirAssignment, 0, len(p.subscribers))
	for ch := range p.subscribers {
		subscribers = append(subscribers, ch)
	}
	p.mu.Unlock()
	for _, ch := range subscribers {
		select {
		case ch <- assignment:
		default:
		}
	}
}

func (p *gyllirPublisher) subscribe() chan gyllirAssignment {
	ch := make(chan gyllirAssignment, 8)
	p.mu.Lock()
	p.subscribers[ch] = struct{}{}
	p.mu.Unlock()
	return ch
}

func (p *gyllirPublisher) unsubscribe(ch chan gyllirAssignment) {
	p.mu.Lock()
	delete(p.subscribers, ch)
	p.mu.Unlock()
}

func (p *gyllirPublisher) assignment(destination string) (gyllirAssignment, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.live[destination]
	if d == nil || !d.AssignmentActive || !d.Assignment.Expires.After(time.Now()) {
		return gyllirAssignment{}, false
	}
	return d.Assignment, true
}

func (p *gyllirPublisher) destination(id string) (*gyllirDestination, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d := p.live[id]; d != nil {
		copy := *d
		return &copy, true
	}
	return nil, false
}

// destinationForRoute resolves the publisher destination for a session routed
// by its public room identity. It is used for Invitation display on legacy
// and native code paths where no Gyllir selection was bound directly.
func (p *gyllirPublisher) destinationForRoute(backendID, roomCode string, createdAt time.Time) (*gyllirDestination, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, d := range p.live {
		if d.Kind == "public_lobby" {
			continue
		}
		if (backendID == "" || d.BackendID == backendID) &&
			strings.EqualFold(d.RoomCode, roomCode) &&
			(createdAt.IsZero() || d.RoomCreatedAt.IsZero() || d.RoomCreatedAt.Equal(createdAt)) {
			copy := *d
			return &copy, true
		}
	}
	var lobby *gyllirDestination
	for _, d := range p.live {
		if d.Kind != "public_lobby" {
			continue
		}
		if roomCode == "" || strings.EqualFold(d.RoomCode, roomCode) {
			if lobby != nil {
				return nil, false
			}
			copy := *d
			lobby = &copy
		}
	}
	if lobby != nil {
		return lobby, true
	}
	return nil, false
}

func (p *gyllirPublisher) lobbyCode() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.code
}
