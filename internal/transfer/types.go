package transfer

import (
	"errors"
	"slices"
	"time"
)

var (
	ErrInvalid     = errors.New("invalid transfer request")
	ErrDenied      = errors.New("transfer is outside the service grant")
	ErrMissing     = errors.New("transfer or session does not exist")
	ErrConflict    = errors.New("transfer request conflicts with an existing request")
	ErrUnavailable = errors.New("transfer target is unavailable")
)

type Room struct {
	Code      string    `json:"code"`
	CreatedAt time.Time `json:"createdAt,omitempty"`
}

type Request struct {
	RequestID       string `json:"requestId"`
	SourceSessionID string `json:"sourceSessionId"`
	TargetBackendID string `json:"targetBackendId"`
	Room            *Room  `json:"room,omitempty"`
}

type Receipt struct {
	RequestID       string `json:"requestId"`
	SourceSessionID string `json:"sourceSessionId"`
	TargetBackendID string `json:"targetBackendId"`
	Room            Room   `json:"room"`
	State           string `json:"state"`
	Reason          string `json:"reason,omitempty"`
}

type Session struct {
	ID        string `json:"sessionId"`
	BackendID string `json:"backendId"`
}

type Grant struct {
	Principal string
	Sources   []string
	Targets   []string
	Players   []string
}

func (g Grant) AllowsSource(backendID, playerID string) bool {
	return slices.Contains(g.Sources, backendID) && slices.Contains(g.Players, playerID)
}
