package proxy

import (
	"context"
	"crypto/rand"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"cascade/internal/backend"
	"cascade/internal/plugin"
	"cascade/internal/transfer"
)

const transferPrefix = "~goto~_"

type transferKey struct {
	principal string
	requestID string
}

type transferRecord struct {
	returnToLobby   bool
	hosted          *hostedTicket
	onCompleted     func(transfer.Receipt)
	source          *session
	request         transfer.Request
	receipt         transfer.Receipt
	target          backend.JumpRoom
	playerID        string
	accountID       string
	previousAttempt string
	selector        string
	expires         time.Time
}

type transfers struct {
	mu       sync.Mutex
	sessions map[string]*session
	records  map[transferKey]*transferRecord
	tickets  map[string]*transferRecord
}

func (t *transfers) track(s *session) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s.ended.Load() {
		return
	}
	if t.sessions == nil {
		t.sessions = make(map[string]*session)
	}
	t.sessions[s.sessionID] = s
}

func (t *transfers) remove(s *session) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s.ended.Store(true)
	delete(t.sessions, s.sessionID)
}

func (t *transfers) session(id string) *session {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sessions[id]
}

func (t *transfers) receipt(key transferKey) (transfer.Receipt, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	record := t.records[key]
	if record == nil {
		return transfer.Receipt{}, false
	}
	return record.receipt, true
}

func (s *Server) FindTransferSession(grant transfer.Grant, playerID string) (transfer.Session, error) {
	s.transfers.mu.Lock()
	defer s.transfers.mu.Unlock()
	var match *session
	for _, current := range s.transfers.sessions {
		if current.playerID == playerID && grant.AllowsSource(current.backendClient.ID, playerID) && current.guidanceIdentity.Load() != nil {
			if match != nil {
				return transfer.Session{}, transfer.ErrConflict
			}
			match = current
		}
	}
	if match == nil {
		return transfer.Session{}, transfer.ErrMissing
	}
	return transfer.Session{ID: match.sessionID, BackendID: match.backendClient.ID}, nil
}

func (s *Server) TransferReceipt(grant transfer.Grant, id string) (transfer.Receipt, error) {
	if result, ok := s.transfers.receipt(transferKey{grant.Principal, id}); ok {
		return result, nil
	}
	return transfer.Receipt{}, transfer.ErrMissing
}

func (s *Server) RequestTransfer(ctx context.Context, grant transfer.Grant, req transfer.Request) (transfer.Receipt, error) {
	if !validTransferID(req.RequestID) || !validTransferID(req.SourceSessionID) ||
		!validTransferID(req.TargetBackendID) || (req.LobbyArrivalRef != "" && !validTransferID(req.LobbyArrivalRef)) || (req.Room != nil && !validTransferID(req.Room.Code)) {
		return transfer.Receipt{}, transfer.ErrInvalid
	}
	if req.Extensions != nil {
		if !req.Extensions.Tournament.Valid() {
			return transfer.Receipt{}, transfer.ErrInvalid
		}
		if !slices.Contains(grant.Namespaces, "tournament") {
			return transfer.Receipt{}, transfer.ErrDenied
		}
	}

	key := transferKey{grant.Principal, req.RequestID}
	if receipt, found, same := s.transfers.retry(key, req); found {
		if !same {
			return transfer.Receipt{}, transfer.ErrConflict
		}
		return receipt, nil
	}
	source := s.transfers.session(req.SourceSessionID)
	if source == nil {
		return transfer.Receipt{}, transfer.ErrMissing
	}
	allowed := grant.AllowsSource(source.backendClient.ID, source.playerID)
	if req.LobbyArrivalRef != "" {
		allowed = grant.LobbyArrivals && slices.Contains(grant.Sources, source.backendClient.ID) &&
			s.plugins.HasLobbyReadyRecipient(grant.Principal) &&
			source.validLobbyArrival(req.LobbyArrivalRef, source.currentTransferIdentity())
	}
	if !allowed || !slices.Contains(grant.Targets, req.TargetBackendID) {
		return transfer.Receipt{}, transfer.ErrDenied
	}
	target, ok := s.lookupTransferTarget(source, req)
	if !ok {
		return transfer.Receipt{}, transfer.ErrUnavailable
	}
	return s.dispatchTransfer(ctx, source, key, req, target)
}

func validTransferID(s string) bool {
	return s != "" && len(s) <= 128 && !strings.ContainsAny(s, " \t\r\n/\\")
}

func (s *Server) lookupTransferTarget(source *session, req transfer.Request) (transferDestination, bool) {
	for _, room := range source.roomRoutes() {
		if room.Backend.ID == req.TargetBackendID && room.ExactBinding &&
			(req.Room == nil || (strings.EqualFold(req.Room.Code, room.Code) &&
				(req.Room.CreatedAt.IsZero() || req.Room.CreatedAt.Equal(room.CreatedAt)))) {
			return transferDestination{JumpRoom: room}, true
		}
	}
	if source.hostedAvailable() && source.backendClient.ID != req.TargetBackendID {
		s.hosted.mu.Lock()
		defer s.hosted.mu.Unlock()
		for _, room := range s.hosted.rooms {
			if room.active && room.id == req.TargetBackendID &&
				(req.Room == nil || ((strings.EqualFold(req.Room.Code, room.code) || strings.EqualFold(req.Room.Code, room.route.RoomCode)) &&
					(req.Room.CreatedAt.IsZero() || req.Room.CreatedAt.Equal(room.route.CreatedAt)))) {
				return s.hostedDestination(&hostedTicket{room: room}), true
			}
		}
	}
	return transferDestination{}, false
}

func (t *transfers) retry(key transferKey, req transfer.Request) (transfer.Receipt, bool, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	prior := t.records[key]
	if prior == nil {
		return transfer.Receipt{}, false, false
	}
	old := prior.request
	return prior.receipt, true, old.SourceSessionID == req.SourceSessionID && old.LobbyArrivalRef == req.LobbyArrivalRef && old.TargetBackendID == req.TargetBackendID && sameTransferExtensions(old.Extensions, req.Extensions) &&
		((old.Room == nil && req.Room == nil) || (old.Room != nil && req.Room != nil && old.Room.Code == req.Room.Code &&
			old.Room.CreatedAt.Equal(req.Room.CreatedAt)))
}

func sameTransferExtensions(a, b *transfer.Extensions) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Tournament != nil && b.Tournament != nil && *a.Tournament == *b.Tournament
}

type transferDestination struct {
	backend.JumpRoom
	hosted        *hostedTicket
	returnToLobby bool
	entryClaimed  bool
}

func (s *Server) dispatchTransfer(ctx context.Context, source *session, key transferKey, req transfer.Request, destination transferDestination) (transfer.Receipt, error) {
	target := destination.JumpRoom
	if source.currentTransferIdentity() == nil || source.ended.Load() || source.admittedRoom.Load() == nil {
		return transfer.Receipt{}, transfer.ErrDenied
	}
	if req.LobbyArrivalRef != "" && s.plugins != nil {
		identity := source.currentTransferIdentity()
		if !source.validLobbyArrival(req.LobbyArrivalRef, identity) {
			return transfer.Receipt{}, transfer.ErrDenied
		}
		decision := plugin.RouteDecision{Source: "lobby_arrival", BackendID: target.Backend.ID}
		if !s.plugins.AdmitPlayerRoute(source.transferPlayerInfo(identity), source.backendClient.ID, decision).Allowed {
			return transfer.Receipt{}, transfer.ErrDenied
		}
	}
	if !target.Backend.SupportsAdmissionStatus() ||
		(req.Extensions != nil && !target.Backend.SupportsTournamentTransfer()) {
		return transfer.Receipt{}, transfer.ErrUnavailable
	}
	probe, cancel := context.WithTimeout(ctx, time.Second)
	eligible := false
	if destination.hosted != nil {
		eligible = s.hostedTransferCurrent(probe, target, destination.hosted, source.arenaAdmission != nil)
	} else {
		eligible = target.Backend.RoomJoinEligible(probe, target.Room, source.playerID, source.playerName) &&
			s.transferRouteCurrent(target)
	}
	cancel()
	if !eligible || ctx.Err() != nil {
		return transfer.Receipt{}, transfer.ErrUnavailable
	}
	identity := source.currentTransferIdentity()
	if identity == nil || (req.LobbyArrivalRef != "" && !source.validLobbyArrival(req.LobbyArrivalRef, identity)) {
		return transfer.Receipt{}, transfer.ErrDenied
	}
	var hosted *hostedTicket
	if destination.hosted != nil {
		hosted = &hostedTicket{room: destination.hosted.room, creator: destination.hosted.creator, playerID: source.playerID, accountID: identity.uuid}
	}
	record := &transferRecord{
		request: req, target: target, source: source, hosted: hosted, returnToLobby: destination.returnToLobby, playerID: source.playerID, accountID: identity.uuid,
		selector: transferPrefix + rand.Text(), expires: time.Now().Add(35 * time.Second),
		receipt: transfer.Receipt{
			RequestID: req.RequestID, SourceSessionID: req.SourceSessionID, TargetBackendID: target.Backend.ID,
			Room: transfer.Room{Code: target.Code, CreatedAt: target.CreatedAt}, State: "accepted",
		},
	}
	if source.arenaAdmission != nil {
		record.previousAttempt = source.arenaAdmission.attempt.ID
	}
	if key.principal != "" || (record.hosted != nil && record.hosted.creator) {
		record.onCompleted = func(receipt transfer.Receipt) {
			if record.hosted != nil && record.hosted.creator && receipt.State != "admitted" {
				go s.hosted.closeRoom(record.hosted.room)
			}
			if key.principal != "" && s.plugins != nil {
				s.plugins.EmitTransferCompleted(key.principal, receipt)
			}
		}
	}
	book := &s.transfers
	book.mu.Lock()
	if book.records[key] != nil || source.ended.Load() || source.guidanceIdentity.Load() != identity ||
		(!destination.entryClaimed && !source.claimEntry()) || (destination.entryClaimed && !source.entryCommitted.Load()) {
		book.mu.Unlock()
		if receipt, found, same := book.retry(key, req); found && same {
			return receipt, nil
		}
		return transfer.Receipt{}, transfer.ErrConflict
	}
	if book.records == nil {
		book.records = make(map[transferKey]*transferRecord)
		book.tickets = make(map[string]*transferRecord)
	}
	book.records[key] = record
	book.tickets[record.selector] = record
	book.mu.Unlock()
	time.AfterFunc(time.Until(record.expires), func() {
		book.finish(record, "expired", "admission_deadline")
	})
	time.AfterFunc(5*time.Minute, func() {
		book.mu.Lock()
		delete(book.records, key)
		book.mu.Unlock()
	})

	address := net.JoinHostPort(strings.TrimSpace(s.cfg.PublicGameHost), strconv.Itoa(target.Port))
	if err := source.writeTransferReconnect(record, identity, address); err != nil {
		book.finish(record, "failed", "redirect_write_failed")
	} else {
		book.advance(record, "accepted", "redirected")
		if s.plugins != nil {
			s.plugins.EmitPlayerRouted(source.transferPlayerInfo(identity), target.Backend.ID, address)
		}
	}
	result, _ := book.receipt(key)
	return result, nil
}

func (s *session) writeTransferReconnect(record *transferRecord, identity *guidanceIdentity, address string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	current := s.guidanceIdentity.Load()
	if current == nil || current.version != identity.version || !s.server.transfers.active(record) {
		return transfer.ErrDenied
	}
	return s.writeReconnectLocked(address + "/" + record.selector)
}

func (s *session) currentTransferIdentity() *guidanceIdentity {
	identity := s.guidanceIdentity.Load()
	if identity == nil || s.arenaVerified.Load() {
		return identity
	}
	if s.server.rdb != nil {
		if uuid, ok := s.server.rdb.IsAuthenticated(s.playerID); ok && uuid == identity.uuid {
			return identity
		}
	}
	return nil
}

func (t *transfers) take(selector string, port int, arena *arenaAdmission) *transferRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	record := t.tickets[selector]
	if record == nil || record.target.Port != port || !time.Now().Before(record.expires) {
		return nil
	}
	if record.previousAttempt == "" {
		if arena != nil {
			return nil
		}
	} else if arena == nil || !arena.transfer || arena.previousAttempt != record.previousAttempt {
		return nil
	}
	delete(t.tickets, selector)
	return record
}

func (t *transfers) advance(record *transferRecord, from, to string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if record.receipt.State == from || (from == "redirected" && record.receipt.State == "accepted") {
		record.receipt.State = to
	}
}

func (t *transfers) active(record *transferRecord) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return pendingTransfer(record.receipt.State) && time.Now().Before(record.expires)
}

func pendingTransfer(state string) bool {
	return state == "accepted" || state == "redirected" || state == "bound"
}

func (t *transfers) finish(record *transferRecord, state, reason string) bool {
	t.mu.Lock()
	if !pendingTransfer(record.receipt.State) {
		t.mu.Unlock()
		return false
	}
	notify, receipt := t.finishLocked(record, state, reason)
	t.mu.Unlock()
	if notify != nil {
		notify(receipt)
	}
	return true
}

func (t *transfers) finishLocked(record *transferRecord, state, reason string) (func(transfer.Receipt), transfer.Receipt) {
	record.receipt.State, record.receipt.Reason = state, reason
	if record.source != nil {
		if state != "admitted" {
			record.source.entryCommitted.Store(false)
		}
		record.source = nil
	}
	delete(t.tickets, record.selector)
	notify, receipt := record.onCompleted, record.receipt
	record.onCompleted = nil
	return notify, receipt
}

func (t *transfers) cancelSource(source *session, reason string) {
	t.mu.Lock()
	var notifications []func()
	for _, record := range t.records {
		if record.source == source && pendingTransfer(record.receipt.State) {
			notify, receipt := t.finishLocked(record, "failed", reason)
			if notify != nil {
				notifications = append(notifications, func() { notify(receipt) })
			}
		}
	}
	t.mu.Unlock()
	for _, notify := range notifications {
		notify()
	}
}

func (s *Server) transferRouteCurrent(expected backend.JumpRoom) bool {
	if !expected.Backend.SupportsAdmissionStatus() {
		return false
	}
	for _, current := range s.directory.JumpRooms("") {
		if routeKey(expected) == routeKey(current) {
			return true
		}
	}
	if lobby, ok := s.normalLobbyReturn(); ok && routeKey(expected) == routeKey(lobby) {
		return true
	}
	lobby, ok := s.arenaLobbyReturn()
	return ok && routeKey(expected) == routeKey(lobby)
}

// transferFailureMessage sends players back through their original mode.
func (s *Server) transferFailureMessage(enhanced bool) string {
	const reason = "The selected room is unavailable."
	if enhanced {
		return reason + " Select the lobby again from the online list."
	}
	host := strings.TrimSpace(s.cfg.PublicGameHost)
	_, port, err := net.SplitHostPort(s.cfg.GameListenAddr)
	if err == nil && host != "" {
		return reason + " Reconnect to the lobby at " + net.JoinHostPort(host, port) + "."
	}
	return reason
}

func (s *Server) normalLobbyReturn() (backend.JumpRoom, bool) {
	_, portText, err := net.SplitHostPort(s.cfg.GameListenAddr)
	port, portErr := strconv.Atoi(portText)
	if err != nil || portErr != nil {
		return backend.JumpRoom{}, false
	}
	return s.directory.LobbyReturn(port)
}

// returnFromHostedRoom uses an exact transfer whenever the source and lobby
// support independent admission confirmation.
func (s *session) returnFromHostedRoom(ctx context.Context) {
	if s.arenaAdmission == nil && (!s.readAdmission || s.admittedRoom.Load() == nil) {
		_ = s.writeHostedReconnect(s.server.hosted.lobbyAddress)
		return
	}
	var target backend.JumpRoom
	var ok bool
	if s.arenaAdmission != nil {
		target, ok = s.server.arenaLobbyReturn()
	} else {
		target, ok = s.server.normalLobbyReturn()
	}
	if ok && target.Backend.SupportsAdmissionStatus() {
		req := transfer.Request{RequestID: rand.Text(), SourceSessionID: s.sessionID, TargetBackendID: target.Backend.ID,
			Room: &transfer.Room{Code: target.Code, CreatedAt: target.CreatedAt}}
		receipt, err := s.server.dispatchTransfer(ctx, s, transferKey{"", req.RequestID}, req, transferDestination{JumpRoom: target, returnToLobby: true})
		if err == nil && receipt.State != "failed" && receipt.State != "expired" {
			return
		}
	}
	if !s.entryCommitted.Load() {
		if s.arenaAdmission != nil {
			s.kick("Room closed. Select the lobby again from the online list.")
		} else {
			s.kick("Room closed. Reconnect to the lobby at " + s.server.hosted.lobbyAddress)
		}
	}
}

func (s *session) transferPlayerInfo(identity *guidanceIdentity) plugin.PlayerInfo {
	return plugin.PlayerInfo{PlayerID: s.playerID, Name: s.playerName, Authenticated: true, HAUserUUID: identity.uuid}
}
