package proxy

import (
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"cascade/internal/auth"
)

type hostedInvitations interface {
	Write(context.Context, string, int64, string) (auth.RWInvitation, error)
	Resolve(context.Context, string) (string, error)
}

type hostedInvitation struct {
	api         hostedInvitations
	destination string
	mu          sync.Mutex
	revision    int64
	code        string
	published   atomic.Bool
	expires     atomic.Int64
}

func newHostedInvitation(api hostedInvitations) *hostedInvitation {
	return &hostedInvitation{api: api, destination: rand.Text()}
}

func (i *hostedInvitation) write(ctx context.Context, room *hostedRoom, state string) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if state != "closed" && room.closed() {
		return "", errors.New("hosted room closed")
	}
	if state == "" {
		state = "private"
		if i.published.Load() {
			state = "public"
		}
	}
	if state == "closed" && i.revision == 0 {
		return "", nil
	}
	i.revision++
	assignment, err := i.api.Write(ctx, i.destination, i.revision, state)
	if errors.Is(err, auth.ErrRWArenaUnavailable) && ctx.Err() == nil {
		assignment, err = i.api.Write(ctx, i.destination, i.revision, state)
	}
	if err != nil {
		return "", err
	}
	if state != "closed" {
		if i.code != "" && i.code != assignment.Code {
			return "", errors.New("hosted invitation changed code")
		}
		i.code = assignment.Code
		i.expires.Store(assignment.Expires.UnixNano())
		i.published.Store(state == "public")
	}
	return assignment.Code, nil
}

func (i *hostedInvitation) renew(room *hostedRoom) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-room.done:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			if room.checkReservation(ctx, "active", false) {
				_, _ = i.write(ctx, room, "")
			}
			cancel()
		}
	}
}

func (i *hostedInvitation) listed() bool {
	return i.published.Load() && time.Now().UnixNano() < i.expires.Load()
}
