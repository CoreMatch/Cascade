package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"cascade/internal/auth"
	"cascade/internal/config"
)

const (
	arenaControlFrameLimit = 4096
	arenaChallengeTTL      = 30 * time.Second
	arenaConsumeInterval   = 200 * time.Millisecond
)

var errArenaControlFrame = errors.New("invalid Arena control frame")

type arenaAdmission struct {
	attempt         auth.RWArenaAttempt
	grant           auth.RWArenaGrant
	profile         *auth.RWArmorialProfile
	transfer        bool
	previousAttempt string
	v3              bool
	destination     *gyllirDestination
}

type arenaHello struct {
	LobbyID           string
	Host              string
	Port              int
	PreviousAttemptID string
}

type arenaHelloV3 struct {
	Host              string
	Port              int
	PublicEntry       string
	Selection         string
	TransferReference string
	PreviousAttemptID string
}

func readArenaHello(conn net.Conn) (arenaHello, error) {
	return readRWHello(conn, 1)
}

func readRWControlObject(conn net.Conn) (map[string]json.RawMessage, error) {
	var header [4]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size == 0 || size > arenaControlFrameLimit {
		return nil, errArenaControlFrame
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return nil, err
	}
	if !utf8.Valid(payload) {
		return nil, errArenaControlFrame
	}
	return parseArenaObject(payload)
}

func readRWHello(conn net.Conn, expectedVersion int) (arenaHello, error) {
	fields, err := readRWControlObject(conn)
	if err != nil {
		return arenaHello{}, err
	}
	return parseRWHello(fields, expectedVersion)
}

func parseRWHello(fields map[string]json.RawMessage, expectedVersion int) (arenaHello, error) {
	var hello arenaHello
	allowed := map[string]bool{
		"v": true, "type": true, "lobby_id": true, "host": true,
		"port": true, "previous_attempt_id": true,
	}
	for name := range fields {
		if !allowed[name] {
			return hello, errArenaControlFrame
		}
	}
	for _, required := range []string{"v", "type", "lobby_id", "host", "port"} {
		if _, ok := fields[required]; !ok {
			return hello, errArenaControlFrame
		}
	}
	var version int
	var messageType string
	if json.Unmarshal(fields["v"], &version) != nil || version != expectedVersion ||
		json.Unmarshal(fields["type"], &messageType) != nil || messageType != "hello" ||
		json.Unmarshal(fields["lobby_id"], &hello.LobbyID) != nil ||
		json.Unmarshal(fields["host"], &hello.Host) != nil ||
		json.Unmarshal(fields["port"], &hello.Port) != nil {
		return arenaHello{}, errArenaControlFrame
	}
	if raw, ok := fields["previous_attempt_id"]; ok {
		if json.Unmarshal(raw, &hello.PreviousAttemptID) != nil || !validArenaOpaque(hello.PreviousAttemptID) {
			return arenaHello{}, errArenaControlFrame
		}
	}
	if !validArenaLobbyID(hello.LobbyID) || !validArenaHost(hello.Host) || hello.Port < 1 || hello.Port > 65535 {
		return arenaHello{}, errArenaControlFrame
	}
	return hello, nil
}

func parseRWHelloV3(fields map[string]json.RawMessage) (arenaHelloV3, error) {
	var hello arenaHelloV3
	allowed := map[string]bool{
		"v": true, "type": true, "host": true, "port": true, "public_entry_id": true,
		"selection": true, "transfer_reference": true, "previous_attempt_id": true,
	}
	for name := range fields {
		if !allowed[name] {
			return hello, errArenaControlFrame
		}
	}
	for _, required := range []string{"v", "type", "host", "port", "public_entry_id"} {
		if _, ok := fields[required]; !ok {
			return hello, errArenaControlFrame
		}
	}
	var version int
	var messageType string
	if json.Unmarshal(fields["v"], &version) != nil || version != 3 ||
		json.Unmarshal(fields["type"], &messageType) != nil || messageType != "hello" ||
		json.Unmarshal(fields["host"], &hello.Host) != nil ||
		json.Unmarshal(fields["port"], &hello.Port) != nil ||
		json.Unmarshal(fields["public_entry_id"], &hello.PublicEntry) != nil {
		return arenaHelloV3{}, errArenaControlFrame
	}
	if raw, ok := fields["selection"]; ok {
		if json.Unmarshal(raw, &hello.Selection) != nil {
			return arenaHelloV3{}, errArenaControlFrame
		}
	}
	if raw, ok := fields["transfer_reference"]; ok {
		if json.Unmarshal(raw, &hello.TransferReference) != nil {
			return arenaHelloV3{}, errArenaControlFrame
		}
	}
	if raw, ok := fields["previous_attempt_id"]; ok {
		if json.Unmarshal(raw, &hello.PreviousAttemptID) != nil {
			return arenaHelloV3{}, errArenaControlFrame
		}
	}
	hasSelection := hello.Selection != ""
	hasTransfer := hello.TransferReference != "" || hello.PreviousAttemptID != ""
	if hasSelection == hasTransfer || (hasSelection && !validArenaOpaque(hello.Selection)) ||
		(hasTransfer && (!validArenaOpaque(hello.TransferReference) || !validArenaOpaque(hello.PreviousAttemptID))) {
		return arenaHelloV3{}, errArenaControlFrame
	}
	if !validArenaHost(hello.Host) || hello.Port < 1 || hello.Port > 65535 ||
		!validArenaOpaqueText(hello.PublicEntry, 64) {
		return arenaHelloV3{}, errArenaControlFrame
	}
	return hello, nil
}

func validArenaOpaqueText(value string, limit int) bool {
	if len(value) == 0 || len(value) > limit {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x21 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

func parseArenaObject(payload []byte) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, errArenaControlFrame
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err = decoder.Token()
		name, ok := token.(string)
		if err != nil || !ok {
			return nil, errArenaControlFrame
		}
		if _, duplicate := fields[name]; duplicate {
			return nil, errArenaControlFrame
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, errArenaControlFrame
		}
		fields[name] = value
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, errArenaControlFrame
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errArenaControlFrame
	}
	return fields, nil
}

func validArenaOpaque(value string) bool {
	if len(value) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(decoded) == 32 && base64.RawURLEncoding.EncodeToString(decoded) == value
}

func validArenaLobbyID(value string) bool {
	if len(value) == 0 || len(value) > 64 ||
		!((value[0] >= 'a' && value[0] <= 'z') || (value[0] >= '0' && value[0] <= '9')) {
		return false
	}
	for _, char := range value[1:] {
		if !((char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '_' || char == '-') {
			return false
		}
	}
	return true
}

func validArenaHost(value string) bool {
	if len(value) == 0 || len(value) > 253 || strings.TrimSpace(value) != value ||
		strings.ContainsAny(value, "/:@[] \t\r\n") || net.ParseIP(value) != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(value), ".")
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if !((char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '-') {
				return false
			}
		}
	}
	return true
}

func validateArenaHello(hello arenaHello, conn net.Conn, cfg config.Config, forcedBackendID string) string {
	if !strings.EqualFold(strings.TrimSuffix(hello.Host, "."), strings.TrimSuffix(strings.TrimSpace(cfg.PublicGameHost), ".")) ||
		hello.LobbyID != cfg.RWArena.Lobby {
		return "rw_selection_invalid"
	}
	local, ok := conn.LocalAddr().(*net.TCPAddr)
	if !ok || local.Port < 1 || hello.Port != local.Port {
		return "rw_selection_invalid"
	}
	if forcedBackendID == "" {
		if hello.PreviousAttemptID != "" && (arenaMainTransferPort(cfg) != local.Port ||
			arenaNativeServerUUID(cfg) == "") {
			return "rw_selection_invalid"
		}
		return ""
	}
	if hello.PreviousAttemptID == "" {
		return "rw_selection_invalid"
	}
	for _, backend := range cfg.Backends {
		if backend.ID == forcedBackendID && backend.JumpPort == local.Port &&
			arenaBackendCompatible(cfg, backend.ID) {
			return ""
		}
	}
	return "rw_selection_invalid"
}

func handleEnhancedArenaConnection(
	ctx context.Context,
	conn net.Conn,
	cfg config.Config,
	forcedBackendID string,
	api rwArenaAdmissionClient,
	livePorts func() ([]int, bool),
	initialAllowed func() bool,
) (*arenaAdmission, bool) {
	return handleRWConnection(ctx, conn, cfg, forcedBackendID, api, nil, livePorts, initialAllowed)
}

type rwArmorialAdmission interface {
	Register(context.Context, auth.RWArenaSelection, auth.RWArenaAttempt) (time.Time, error)
	Consume(context.Context, auth.RWArenaAttempt) (*auth.RWArmorialProfile, bool, error)
}

func handleRWConnection(
	ctx context.Context,
	conn net.Conn,
	cfg config.Config,
	forcedBackendID string,
	api rwArenaAdmissionClient,
	armorial rwArmorialAdmission,
	livePorts func() ([]int, bool),
	initialAllowed func() bool,
) (*arenaAdmission, bool) {
	return handleRWConnectionWithV3(ctx, conn, cfg, forcedBackendID, api, armorial, livePorts, initialAllowed, nil)
}

type rwV3Handler func(context.Context, net.Conn, map[string]json.RawMessage, string) (*arenaAdmission, bool)

func handleRWConnectionWithV3(
	ctx context.Context,
	conn net.Conn,
	cfg config.Config,
	forcedBackendID string,
	api rwArenaAdmissionClient,
	armorial rwArmorialAdmission,
	livePorts func() ([]int, bool),
	initialAllowed func() bool,
	v3 rwV3Handler,
) (*arenaAdmission, bool) {
	version := 1
	if cfg.RWArena.ArmorialIssuer != "" {
		version = 2
	}
	if ctx.Err() != nil {
		return nil, false
	}
	fields, err := readRWControlObject(conn)
	if err != nil {
		writeRWControlError(conn, version, "rw_request_invalid")
		return nil, false
	}
	var requested int
	if raw, ok := fields["v"]; ok {
		_ = json.Unmarshal(raw, &requested)
	}
	if requested == 3 {
		if v3 == nil {
			writeRWControlError(conn, 3, "rw_request_invalid")
			return nil, false
		}
		return v3(ctx, conn, fields, forcedBackendID)
	}
	sendError := func(code string) { writeRWControlError(conn, version, code) }
	hello, err := parseRWHello(fields, version)
	if err != nil {
		sendError("rw_request_invalid")
		return nil, false
	}
	if code := validateArenaHello(hello, conn, cfg, forcedBackendID); code != "" {
		sendError(code)
		return nil, false
	}
	if hello.PreviousAttemptID == "" && !initialAllowed() {
		sendError("rw_selection_invalid")
		return nil, false
	}
	if (version == 1 && api == nil) || (version == 2 && armorial == nil) || livePorts == nil {
		sendError("rw_dependency_unavailable")
		return nil, false
	}
	if _, ok := livePorts(); !ok {
		sendError("rw_dependency_unavailable")
		return nil, false
	}
	attempt, err := newRWArenaAttempt()
	if err != nil {
		sendError("rw_dependency_unavailable")
		return nil, false
	}
	selection := auth.RWArenaSelection{
		Lobby: hello.LobbyID, Host: hello.Host, Port: hello.Port,
		PreviousAttemptID: hello.PreviousAttemptID,
	}
	expiresAt := time.Now().Add(arenaChallengeTTL)
	admissionCtx, cancel := context.WithDeadline(ctx, expiresAt)
	defer cancel()
	if err := conn.SetDeadline(expiresAt); err != nil {
		return nil, false
	}
	if version == 2 {
		var remoteExpiry time.Time
		remoteExpiry, err = armorial.Register(admissionCtx, selection, attempt)
		if err == nil && remoteExpiry.Before(expiresAt) {
			expiresAt = remoteExpiry
			if conn.SetDeadline(expiresAt) != nil {
				return nil, false
			}
		}
	} else {
		err = api.RegisterChallenge(admissionCtx, selection, attempt)
	}
	if err != nil {
		sendError(arenaServiceErrorCode(err))
		return nil, false
	}
	if err := writeArenaControlMessage(conn, struct {
		Version   int    `json:"v"`
		Type      string `json:"type"`
		AttemptID string `json:"attempt_id"`
		Challenge string `json:"challenge"`
		ExpiresAt string `json:"expires_at"`
	}{
		Version: version, Type: "challenge", AttemptID: attempt.ID,
		Challenge: attempt.Challenge, ExpiresAt: expiresAt.UTC().Format(time.RFC3339Nano),
	}); err != nil {
		return nil, false
	}
	for {
		var grant *auth.RWArenaGrant
		var profile *auth.RWArmorialProfile
		var pending bool
		if version == 2 {
			profile, pending, err = armorial.Consume(admissionCtx, attempt)
		} else {
			grant, pending, err = api.ConsumeChallenge(admissionCtx, attempt)
		}
		if err != nil {
			if admissionCtx.Err() != nil {
				if ctx.Err() == nil {
					sendError("rw_attempt_expired")
				}
				return nil, false
			}
			sendError(arenaServiceErrorCode(err))
			return nil, false
		}
		if !pending {
			if hello.PreviousAttemptID == "" && !initialAllowed() {
				sendError("rw_selection_invalid")
				return nil, false
			}
			ports, routesReady := livePorts()
			if (grant == nil && profile == nil) || !routesReady || !time.Now().Before(expiresAt) {
				sendError("rw_dependency_unavailable")
				return nil, false
			}
			if err := writeArenaControlMessage(conn, struct {
				Version       int    `json:"v"`
				Type          string `json:"type"`
				AttemptID     string `json:"attempt_id"`
				TransferPorts []int  `json:"transfer_ports"`
			}{Version: version, Type: "ready", AttemptID: attempt.ID, TransferPorts: ports}); err != nil {
				return nil, false
			}
			_ = conn.SetDeadline(time.Time{})
			admission := &arenaAdmission{attempt: attempt, profile: profile, transfer: hello.PreviousAttemptID != "", previousAttempt: hello.PreviousAttemptID}
			if grant != nil {
				admission.grant = *grant
			}
			return admission, true
		}
		timer := time.NewTimer(arenaConsumeInterval)
		select {
		case <-admissionCtx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			if ctx.Err() == nil {
				sendError("rw_attempt_expired")
			}
			return nil, false
		case <-timer.C:
		}
	}
}

func newRWArenaAttempt() (auth.RWArenaAttempt, error) {
	var attempt auth.RWArenaAttempt
	for _, target := range []*string{&attempt.ID, &attempt.Challenge, &attempt.Connection} {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return auth.RWArenaAttempt{}, err
		}
		*target = base64.RawURLEncoding.EncodeToString(raw)
	}
	return attempt, nil
}

func (s *Server) handleRWConnectionV3(
	ctx context.Context,
	conn net.Conn,
	fields map[string]json.RawMessage,
	forcedBackendID string,
) (*arenaAdmission, bool) {
	sendError := func(code string) { writeRWControlError(conn, 3, code) }
	if ctx.Err() != nil {
		return nil, false
	}
	hello, err := parseRWHelloV3(fields)
	if err != nil {
		sendError("rw_request_invalid")
		return nil, false
	}
	cfg := s.cfg
	if !strings.EqualFold(strings.TrimSuffix(hello.Host, "."), strings.TrimSuffix(strings.TrimSpace(cfg.PublicGameHost), ".")) ||
		hello.PublicEntry != cfg.RWArena.Lobby || s.gyllirClient == nil || s.gyllir == nil {
		sendError("rw_selection_invalid")
		return nil, false
	}
	local, ok := conn.LocalAddr().(*net.TCPAddr)
	if !ok || local.Port < 1 || hello.Port != local.Port || !s.v3ListenerAllowed(local.Port, forcedBackendID, hello.Selection != "") {
		sendError("rw_selection_invalid")
		return nil, false
	}
	livePorts, ready := s.liveArenaTransferPorts()
	if !ready || !slices.Contains(livePorts, local.Port) {
		sendError("rw_dependency_unavailable")
		return nil, false
	}
	attempt, err := newRWArenaAttempt()
	if err != nil {
		sendError("rw_dependency_unavailable")
		return nil, false
	}
	digest, err := arenaChallengeDigest(attempt.Challenge)
	if err != nil {
		sendError("rw_dependency_unavailable")
		return nil, false
	}
	expiresAt := time.Now().Add(arenaChallengeTTL)
	admissionCtx, cancel := context.WithDeadline(ctx, expiresAt)
	defer cancel()
	if err := conn.SetDeadline(expiresAt); err != nil {
		return nil, false
	}
	input := auth.GyllirDestinationAttemptInput{
		RequestID: randText(), VerificationVersion: 3, AttemptID: attempt.ID, ChallengeDigest: digest,
		PublicEntry: hello.PublicEntry, Host: strings.TrimSpace(cfg.PublicGameHost), Port: local.Port,
		Build: 176, Mode: "enhanced", Selection: hello.Selection,
		TransferReference: hello.TransferReference, PreviousAttemptID: hello.PreviousAttemptID,
	}
	registered, err := s.gyllirClient.RegisterDestinationAttempt(admissionCtx, input)
	if err != nil {
		sendError(arenaServiceErrorCode(err))
		return nil, false
	}
	if !registered.Expires.After(time.Now()) {
		sendError("rw_attempt_expired")
		return nil, false
	}
	if registered.Expires.Before(expiresAt) {
		expiresAt = registered.Expires
		if err := conn.SetDeadline(expiresAt); err != nil {
			return nil, false
		}
	}
	if registered.Destination == "" || registered.Generation == "" {
		// Gyllir 0.8.x does not yet return the exact destination identity for
		// entry routing; fail closed instead of guessing a backend.
		sendError("rw_dependency_unavailable")
		return nil, false
	}
	destination, ok := s.gyllir.destination(registered.Destination)
	if !ok || destination.Generation != registered.Generation ||
		!strings.EqualFold(destination.Host, strings.TrimSpace(cfg.PublicGameHost)) ||
		!slices.Contains(livePorts, local.Port) {
		sendError("rw_selection_invalid")
		return nil, false
	}
	if err := writeArenaControlMessage(conn, struct {
		Version   int    `json:"v"`
		Type      string `json:"type"`
		AttemptID string `json:"attempt_id"`
		Challenge string `json:"challenge"`
		ExpiresAt string `json:"expires_at"`
	}{
		Version: 3, Type: "challenge", AttemptID: attempt.ID,
		Challenge: attempt.Challenge, ExpiresAt: expiresAt.UTC().Format(time.RFC3339Nano),
	}); err != nil {
		return nil, false
	}
	proof := auth.GyllirDestinationProof{
		VerificationVersion: 3, AttemptID: attempt.ID, ChallengeDigest: digest,
		PublicEntry: hello.PublicEntry, Host: strings.TrimSpace(cfg.PublicGameHost), Port: local.Port,
	}
	for {
		result, pending, err := s.gyllirClient.ConsumeDestinationApproval(admissionCtx, proof)
		if err != nil {
			if admissionCtx.Err() != nil {
				if ctx.Err() == nil {
					sendError("rw_attempt_expired")
				}
				return nil, false
			}
			sendError(arenaServiceErrorCode(err))
			return nil, false
		}
		if !pending && result != nil {
			if result.AttemptID != attempt.ID ||
				(result.Destination != "" && (result.Destination != destination.ID || result.Generation != destination.Generation)) {
				sendError("rw_attempt_conflict")
				return nil, false
			}
			if !time.Now().Before(expiresAt) {
				sendError("rw_attempt_expired")
				return nil, false
			}
			live, routesReady := s.liveArenaTransferPorts()
			if !routesReady {
				sendError("rw_dependency_unavailable")
				return nil, false
			}
			allowed := make(map[int]bool, len(live))
			for _, port := range live {
				allowed[port] = true
			}
			ports := make([]int, 0, len(result.TransferPorts))
			for _, port := range result.TransferPorts {
				if allowed[port] && !slices.Contains(ports, port) {
					ports = append(ports, port)
				}
			}
			if err := writeArenaControlMessage(conn, struct {
				Version       int    `json:"v"`
				Type          string `json:"type"`
				AttemptID     string `json:"attempt_id"`
				TransferPorts []int  `json:"transfer_ports"`
			}{Version: 3, Type: "ready", AttemptID: attempt.ID, TransferPorts: ports}); err != nil {
				return nil, false
			}
			_ = conn.SetDeadline(time.Time{})
			profile := result.SelectedProfile
			return &arenaAdmission{
				attempt: attempt, profile: &profile, transfer: hello.PreviousAttemptID != "",
				previousAttempt: hello.PreviousAttemptID, v3: true, destination: destination,
			}, true
		}
		timer := time.NewTimer(arenaConsumeInterval)
		select {
		case <-admissionCtx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			if ctx.Err() == nil {
				sendError("rw_attempt_expired")
			}
			return nil, false
		case <-timer.C:
		}
	}
}

func (s *Server) v3ListenerAllowed(port int, forcedBackendID string, initial bool) bool {
	if forcedBackendID == "" {
		return port == arenaMainTransferPort(s.cfg)
	}
	if initial {
		return false
	}
	for _, backend := range s.cfg.Backends {
		if backend.ID == forcedBackendID && backend.JumpPort == port && arenaBackendCompatible(s.cfg, backend.ID) {
			return true
		}
	}
	return false
}

func arenaChallengeDigest(challenge string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(challenge)
	if err != nil || len(raw) != 32 {
		return "", errArenaControlFrame
	}
	sum := sha256.Sum256(raw)
	return base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

func arenaTransferPorts(cfg config.Config) ([]int, bool) {
	set := make(map[int]struct{})
	if arenaNativeServerUUID(cfg) == "" {
		return []int{}, true
	}
	if port := arenaMainTransferPort(cfg); port != 0 {
		set[port] = struct{}{}
	}
	for _, backend := range cfg.Backends {
		if !arenaBackendCompatible(cfg, backend.ID) {
			continue
		}
		if backend.JumpPort > 65535 {
			return nil, false
		}
		if backend.JumpPort > 0 {
			set[backend.JumpPort] = struct{}{}
		}
	}
	if len(set) > 64 {
		return nil, false
	}
	ports := make([]int, 0, len(set))
	for port := range set {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	return ports, true
}

func arenaNativeServerUUID(cfg config.Config) string {
	for _, backend := range cfg.Backends {
		if backend.ID == cfg.DefaultBackendID && strings.TrimSpace(backend.RWArenaNativeServerUUID) != "" {
			return backend.RWArenaNativeServerUUID
		}
	}
	return ""
}

func arenaBackendCompatible(cfg config.Config, backendID string) bool {
	expected := arenaNativeServerUUID(cfg)
	if expected == "" {
		return false
	}
	for _, backend := range cfg.Backends {
		if backend.ID == backendID {
			return backend.RWArenaNativeServerUUID == expected
		}
	}
	return false
}

func arenaMainTransferPort(cfg config.Config) int {
	_, portText, err := net.SplitHostPort(cfg.GameListenAddr)
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return 0
	}
	return port
}

func arenaServiceErrorCode(err error) string {
	var decision *auth.RWArenaDecisionError
	if errors.As(err, &decision) {
		switch decision.Code {
		case "rw_request_invalid", "rw_selection_invalid", "rw_attempt_unknown", "rw_attempt_expired",
			"rw_attempt_conflict", "rw_identity_conflict", "rw_auth_refused":
			return decision.Code
		}
	}
	return "rw_dependency_unavailable"
}

func writeArenaControlMessage(conn net.Conn, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	frame, err := arenaControlFrame(payload)
	if err != nil {
		return err
	}
	for len(frame) > 0 {
		written, err := conn.Write(frame)
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		frame = frame[written:]
	}
	return nil
}

func writeArenaControlError(conn net.Conn, code string) {
	writeRWControlError(conn, 1, code)
}

func writeRWControlError(conn net.Conn, version int, code string) {
	payload, err := json.Marshal(struct {
		Version int    `json:"v"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	}{Version: version, Type: "error", Code: code})
	if err != nil || len(payload) > arenaControlFrameLimit {
		return
	}
	frame, err := arenaControlFrame(payload)
	if err != nil {
		return
	}
	for len(frame) > 0 {
		written, err := conn.Write(frame)
		if err != nil || written == 0 {
			_ = conn.Close()
			return
		}
		frame = frame[written:]
	}
}

func arenaControlFrame(payload []byte) ([]byte, error) {
	if len(payload) == 0 || len(payload) > arenaControlFrameLimit {
		return nil, errArenaControlFrame
	}
	frame := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(payload)))
	copy(frame[4:], payload)
	return frame, nil
}
