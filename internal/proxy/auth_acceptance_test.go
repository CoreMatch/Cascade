package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"cascade/internal/auth"
	"cascade/internal/config"
	"cascade/internal/protocol"
)

// TestLiveAuthenticationSequence exercises the proxy-owned account dialogs on
// one connection. Every reply must either remain at ingress or be discarded;
// no authentication packet may become backend traffic.
func TestLiveAuthenticationSequence(t *testing.T) {
	const (
		identifier = "alice@example.test"
		password   = "correct horse battery staple"
		account    = "00112233445566778899aabbccddeeff"
	)

	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"fixture-token","token_type":"Bearer","expires_in":3600}`))
		case "/internal/verify-credentials":
			if r.Header.Get("Authorization") != "Bearer fixture-token" {
				t.Error("credential verification omitted service authentication")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var request struct {
				Identifier string `json:"identifier"`
				Password   string `json:"password"`
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil || request.Identifier != identifier || request.Password != password {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"uuid":%q,"email":"alice@example.test","username":"alice"}`, account)
		default:
			http.NotFound(w, r)
		}
	}))
	defer core.Close()

	cache := &fakeAuthCache{}
	server := &Server{
		cfg:  config.Config{RequireChatSignIn: true},
		db:   &fakeStore{},
		rdb:  cache,
		auth: auth.New(core.URL, "cascade", "fixture-secret", "Cascade"),
	}
	client, proxy := net.Pipe()
	defer client.Close()
	defer proxy.Close()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	session := &session{
		server: server, client: proxy, writeMu: new(sync.Mutex), sessionID: "live-session",
		playerID: "game-player", playerName: "Alice", locale: "en",
		forwarded: &forwardedConnection{locale: "en"},
	}
	ctx := context.Background()
	type incoming struct {
		packet protocol.Packet
		err    error
	}
	packets := make(chan incoming, 4)
	go func() {
		for {
			packet, err := protocol.ReadPacket(client)
			packets <- incoming{packet: packet, err: err}
			if err != nil {
				return
			}
		}
	}()

	send := func(operation func()) []protocol.Packet {
		t.Helper()
		done := make(chan struct{})
		go func() {
			operation()
			close(done)
		}()
		var replies []protocol.Packet
		deadline := time.After(2 * time.Second)
		select {
		case reply := <-packets:
			if reply.err != nil {
				t.Fatalf("read account reply: %v", reply.err)
			}
			replies = append(replies, reply.packet)
		case <-deadline:
			t.Fatal("account operation did not send a reply")
		}
		for {
			select {
			case <-done:
				for {
					select {
					case reply := <-packets:
						if reply.err != nil {
							t.Fatalf("read trailing account reply: %v", reply.err)
						}
						replies = append(replies, reply.packet)
					default:
						return replies
					}
				}
			case reply := <-packets:
				if reply.err != nil {
					t.Fatalf("read trailing account reply: %v", reply.err)
				}
				replies = append(replies, reply.packet)
			case <-deadline:
				t.Fatal("account operation did not finish after replying")
			}
		}
	}
	command := func(message string) protocol.Packet {
		t.Helper()
		writer := protocol.NewWriter()
		if err := writer.String(message); err != nil {
			t.Fatal(err)
		}
		body := writer.Bytes()
		replies := send(func() {
			if handled := session.handleAuthChat(ctx, body); !handled {
				t.Errorf("account command %q escaped to the backend", message)
			}
		})
		return replies[0]
	}
	promptID := func(packet protocol.Packet) int32 {
		t.Helper()
		id, err := protocol.InputPromptReplyID(packet.Body)
		if err != nil || id == 0 {
			t.Fatalf("expected a private account prompt, got type=%d body=%q: %v", packet.Type, packet.Body, err)
		}
		return id
	}
	reply := func(id int32, value string, expectOutput bool) protocol.Packet {
		t.Helper()
		packet, err := protocol.EncodeInputPromptWithID(id, value)
		if err != nil {
			t.Fatal(err)
		}
		packet.Type = protocol.TypeRelayServerTypeReply
		if !expectOutput {
			forwarded, handled := session.routeDialogReply(ctx, packet)
			if forwarded.Type != packet.Type || forwarded.Body[0] != packet.Body[0] || !handled {
				t.Fatal("discarded authentication reply became backend traffic")
			}
			return protocol.Packet{}
		}
		var handled bool
		replies := send(func() {
			var forwarded protocol.Packet
			forwarded, handled = session.routeDialogReply(ctx, packet)
			if forwarded.Type != packet.Type || forwarded.Body[0] != packet.Body[0] {
				t.Errorf("accepted authentication reply was rewritten for forwarding")
			}
		})
		if !handled {
			t.Fatal("accepted authentication reply escaped to the backend")
		}
		return replies[0]
	}

	// Protected chat is stopped before any room or plugin handler sees it.
	command("/help")
	if session.authenticated {
		t.Fatal("gated command signed in the player")
	}

	first := promptID(command("/login"))
	secondPacket := reply(first, identifier, true)
	second := promptID(secondPacket)
	if second == first {
		t.Fatal("password stage reused the identifier prompt ID")
	}
	if session.interactiveAuthValue != identifier || session.interactiveAuthStage != authPromptLoginPassword {
		t.Fatal("identifier stage did not retain the pending login")
	}

	// Duplicate and unrelated replies are consumed without changing the stage
	// or reaching the backend.
	reply(first, "delayed identifier", false)
	reply(second-1, "cross-stage password", false)
	if session.interactiveAuthStage != authPromptLoginPassword || session.interactiveAuthValue != identifier ||
		session.authenticated {
		t.Fatal("stale reply changed the current authentication stage")
	}

	reply(second, password, true)
	if !session.authenticated || session.haUserUUID != account || session.interactiveAuthStage != authPromptIdle ||
		session.interactiveAuthValue != "" {
		t.Fatal("verified login did not become the sole current account state")
	}
	if cached, ok := cache.IsAuthenticated(session.playerID); !ok || cached != account {
		t.Fatal("verified account was not stored for the game player")
	}

	command("/cascade:logout")
	if session.authenticated || session.haUserUUID != "" || session.guidanceIdentity.Load() != nil {
		t.Fatal("logout left authenticated state active")
	}
	if _, ok := cache.IsAuthenticated(session.playerID); ok {
		t.Fatal("logout left reusable cached credentials")
	}

	// Replaying either completed dialog after logout cannot revive the session.
	reply(first, identifier, false)
	reply(second, password, false)
	if session.authenticated || session.haUserUUID != "" || session.interactiveAuthStage != authPromptIdle {
		t.Fatal("replayed authentication reply restored the session")
	}
	reopened := promptID(command("/login"))
	if reopened == first || reopened == second {
		t.Fatal("a new authentication attempt reused a spent prompt ID")
	}
}
