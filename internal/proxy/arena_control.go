package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"unicode/utf8"

	"cascade/internal/config"
)

const arenaControlFrameLimit = 4096

var errArenaControlFrame = errors.New("invalid Arena control frame")

type arenaHello struct {
	LobbyID           string
	Host              string
	Port              int
	PreviousAttemptID string
}

func readArenaHello(conn net.Conn) (arenaHello, error) {
	var hello arenaHello
	var header [4]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return hello, err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size == 0 || size > arenaControlFrameLimit {
		return hello, errArenaControlFrame
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(conn, payload); err != nil {
		return hello, err
	}
	if !utf8.Valid(payload) {
		return hello, errArenaControlFrame
	}
	fields, err := parseArenaObject(payload)
	if err != nil {
		return hello, err
	}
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
	if json.Unmarshal(fields["v"], &version) != nil || version != 1 ||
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
	if forcedBackendID != "" {
		return "rw_selection_invalid"
	}
	if !strings.EqualFold(strings.TrimSuffix(hello.Host, "."), strings.TrimSuffix(strings.TrimSpace(cfg.PublicGameHost), ".")) ||
		hello.LobbyID != cfg.RWArena.Lobby {
		return "rw_selection_invalid"
	}
	local, ok := conn.LocalAddr().(*net.TCPAddr)
	if !ok || local.Port < 1 || hello.Port != local.Port {
		return "rw_selection_invalid"
	}
	return ""
}

func handleEnhancedArenaConnection(ctx context.Context, conn net.Conn, cfg config.Config, forcedBackendID string) {
	if ctx.Err() != nil {
		return
	}
	hello, err := readArenaHello(conn)
	if err != nil {
		writeArenaControlError(conn, "rw_request_invalid")
		return
	}
	if code := validateArenaHello(hello, conn, cfg, forcedBackendID); code != "" {
		writeArenaControlError(conn, code)
		return
	}
	// Admission remains closed until challenge registration and one-time
	// consumption are wired to Arena Server.
	writeArenaControlError(conn, "rw_dependency_unavailable")
}

func writeArenaControlError(conn net.Conn, code string) {
	payload, err := json.Marshal(struct {
		Version int    `json:"v"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	}{Version: 1, Type: "error", Code: code})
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
