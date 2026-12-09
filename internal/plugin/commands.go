package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	commandSource      = "cascade"
	commandVersion     = 1
	unknownCommand     = "Unknown command. Type /help to see available commands."
	commandUnavailable = "The selected command is unavailable."
)

var commandIdentifier = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)

type CommandCapability struct {
	Version  int                   `json:"version"`
	Commands []CommandRegistration `json:"commands"`
}

type CommandRegistration struct {
	Name    string   `json:"name"`
	Aliases []string `json:"aliases,omitempty"`
}

type PlayerCommand struct {
	Source    string
	Name      string
	Arguments string
}

// ParsePlayerCommand extracts ASCII command identifiers and preserves the arguments.
func ParsePlayerCommand(message string) (PlayerCommand, bool) {
	if !strings.HasPrefix(message, "/") {
		return PlayerCommand{}, false
	}
	token := message[1:]
	var command PlayerCommand
	if separator := strings.IndexAny(token, " \t"); separator >= 0 {
		token, command.Arguments = token[:separator], token[separator+1:]
	}
	if source, name, qualified := strings.Cut(token, ":"); qualified {
		for _, segment := range strings.Split(source, ".") {
			if !commandIdentifier.MatchString(segment) {
				return PlayerCommand{}, false
			}
		}
		command.Source = strings.ToLower(source)
		token = name
	}
	if !commandIdentifier.MatchString(token) {
		return PlayerCommand{}, false
	}
	command.Name = strings.ToLower(token)
	return command, true
}

func (m *Manifest) negotiateCommands(grant string) error {
	capability := m.CommandCapability
	if grant == "" || capability == nil || capability.Version != commandVersion {
		return nil
	}
	if m.ID != grant {
		return fmt.Errorf("manifest ID does not match commandPluginId")
	}
	if capability.Commands == nil {
		return fmt.Errorf("command capability requires a commands array")
	}
	names := make(map[string]string)
	for _, registration := range capability.Commands {
		name := strings.ToLower(registration.Name)
		for _, alias := range append([]string{registration.Name}, registration.Aliases...) {
			if !commandIdentifier.MatchString(alias) {
				return fmt.Errorf("invalid command name or alias")
			}
			alias = strings.ToLower(alias)
			if _, exists := names[alias]; exists {
				return fmt.Errorf("duplicate command name or alias %q", alias)
			}
			names[alias] = name
		}
	}
	m.commandNames = names
	return nil
}

type commandOwner struct {
	plugin *Plugin
	name   string
}

// DispatchPlayerCommand handles this host's plugin stage after local built-ins.
func (h *Hub) DispatchPlayerCommand(ctx context.Context, command PlayerCommand, playerID, roomCode string) (bool, string) {
	qualified := strings.HasPrefix(command.Source, commandSource+".")
	if !qualified && (command.Source != "" || command.Name == "help") {
		return false, ""
	}
	owners := h.commandOwners(command)
	switch len(owners) {
	case 0:
		if qualified {
			return true, unknownCommand
		}
		return false, ""
	case 1:
		owner := owners[0]
		if playerID == "" || h.stopped() || !owner.plugin.isReady() {
			return true, commandUnavailable
		}
		return true, owner.plugin.executeCommand(ctx, owner.name, command.Arguments, playerID, roomCode)
	default:
		choices := make([]string, 0, len(owners))
		for _, owner := range owners {
			choices = append(choices, "/"+commandSource+"."+owner.plugin.entry.CommandPluginID+":"+command.Name)
		}
		slices.Sort(choices)
		return true, "Multiple plugins provide this command. Use " + strings.Join(choices, " or ") + ". Type /help for available commands."
	}
}

func (h *Hub) commandOwners(command PlayerCommand) []commandOwner {
	if h == nil {
		return nil
	}
	h.commandMu.RLock()
	defer h.commandMu.RUnlock()
	var owners []commandOwner
	for _, p := range h.plugins {
		if p.disabled || p.entry.CommandPluginID == "" {
			continue
		}
		if command.Source != "" && command.Source != commandSource+"."+p.entry.CommandPluginID {
			continue
		}
		manifest := p.getManifest()
		if manifest != nil {
			if name, found := manifest.commandNames[command.Name]; found && (command.Source != "" || name != "help") {
				owners = append(owners, commandOwner{plugin: p, name: name})
			}
		}
	}
	return owners
}

type commandRequest struct {
	Version   int    `json:"version"`
	RequestID string `json:"requestId"`
	Command   string `json:"command"`
	Arguments string `json:"arguments"`
	PlayerID  string `json:"playerId"`
	RoomCode  string `json:"roomCode,omitempty"`
}

func (p *Plugin) executeCommand(ctx context.Context, name, arguments, playerID, roomCode string) string {
	ctx, cancel := context.WithTimeout(ctx, p.cappedTimeout(p.hub.admissionTimeout()))
	defer cancel()
	body, err := json.Marshal(commandRequest{
		Version: commandVersion, RequestID: newEventID(time.Now()), Command: name,
		Arguments: arguments, PlayerID: playerID, RoomCode: roomCode,
	})
	if err != nil {
		return commandUnavailable
	}
	endpoint := strings.TrimRight(p.entry.BaseURL, "/") + "/v1/commands/execute"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return commandUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.GetBody = nil
	signRequest(req, p.secrets[0], body)
	resp, err := p.hub.client.Do(req)
	if err != nil {
		if isConnError(err) {
			p.markUnready()
			p.wake()
		}
		return commandUnavailable
	}
	defer resp.Body.Close()
	result, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || resp.StatusCode != http.StatusOK || len(result) > maxResponseBytes {
		return commandUnavailable
	}
	if err := verifyResponse(p.secrets, resp, result); err != nil {
		return commandUnavailable
	}
	return commandReply(result)
}

func commandReply(encoded []byte) string {
	var result struct {
		Status string `json:"status"`
		Reply  string `json:"reply"`
		Usage  string `json:"usage"`
	}
	if err := json.Unmarshal(encoded, &result); err != nil {
		return commandUnavailable
	}
	reply := sanitizeReason(result.Reply)
	switch result.Status {
	case "ok":
		if reply == "" {
			return "Command completed."
		}
	case "invalid-arguments":
		if reply == "" {
			reply = "Invalid arguments."
		}
		if usage := sanitizeReason(result.Usage); usage != "" {
			reply += " Usage: " + usage + "."
		}
		return reply + " Type /help to see available commands."
	case "denied":
		if reply == "" {
			return "Permission denied."
		}
	case "error":
		if reply == "" {
			return "Command failed."
		}
	default:
		return commandUnavailable
	}
	return reply
}
