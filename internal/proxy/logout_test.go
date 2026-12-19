package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"cascade/internal/backend"
	"cascade/internal/config"
	"cascade/internal/protocol"
	"cascade/internal/transfer"
)

func TestNativeLogoutWithdrawsPendingStateAndForwardsAnonymity(t *testing.T) {
	states := make(chan backend.ForwardedState, 2)
	httpBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var state backend.ForwardedState
		if err := json.NewDecoder(r.Body).Decode(&state); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		states <- state
		w.WriteHeader(http.StatusNoContent)
	}))
	defer httpBackend.Close()
	backendClient, err := backend.NewClient(config.BackendConfig{ID: "lobby", ControlURL: httpBackend.URL,
		GameAddress: "127.0.0.1:5124", TrustMode: "ip"}, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	cache := &fakeAuthCache{uuid: "account", ok: true}
	server := &Server{rdb: cache}
	server.cfg.RequireChatSignIn = true
	peer, conn := net.Pipe()
	defer peer.Close()
	defer conn.Close()
	_ = peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	s := &session{server: server, client: conn, writeMu: new(sync.Mutex), sessionID: "sid", backendClient: backendClient,
		authenticated: true, haUserUUID: "account", playerID: "player", forwarded: &forwardedConnection{locale: "en"},
		roomPromptOpen: true, avalonPrompt: 9, interactiveAuthStage: authPromptClaimPassword, interactiveAuthValue: "private"}
	s.updateGuidanceIdentity()
	prompt := s.dialogs.open(false, 9)
	record := &transferRecord{source: s, selector: "ticket", receipt: transfer.Receipt{State: "redirected"}}
	server.transfers.records = map[transferKey]*transferRecord{{"fixture", "pending"}: record}
	server.transfers.tickets = map[string]*transferRecord{record.selector: record}
	s.entryCommitted.Store(true)
	ctx := context.Background()
	if err := s.forwarded.send(ctx, s, false); err != nil {
		t.Fatal(err)
	}
	chat := protocol.NewWriter()
	_ = chat.String("/cascade:logout")
	finished := make(chan bool, 1)
	go func() { finished <- s.handleAuthChat(ctx, chat.Bytes()) }()
	p, err := protocol.ReadPacket(peer)
	if err != nil || !strings.Contains(string(p.Body), "signed out") || !<-finished {
		t.Fatalf("logout reply = %+v, err = %v", p, err)
	}
	if _, ok := cache.IsAuthenticated("player"); ok || s.authenticated || s.guidanceIdentity.Load() != nil ||
		s.roomPromptOpen || s.avalonPrompt != 0 || s.interactiveAuthStage != authPromptIdle || s.interactiveAuthValue != "" {
		t.Fatal("logout left an active native sign-in or prompt")
	}
	delayed, _ := protocol.EncodeInputPromptWithID(prompt, "delayed")
	delayed.Type = protocol.TypeRelayServerTypeReply
	if _, handled := s.routeDialogReply(ctx, delayed); !handled {
		t.Fatal("delayed reply escaped to the backend")
	}
	if server.transfers.tickets[record.selector] != nil || record.receipt.State != "failed" ||
		record.receipt.Reason != "logged_out" || s.entryCommitted.Load() {
		t.Fatalf("pending transfer not canceled: %+v", record.receipt)
	}
	if err := s.forwarded.send(ctx, s, false); err != nil {
		t.Fatal(err)
	}
	before, after := <-states, <-states
	if before.Method != "local" || after.Method != "anonymous" || after.Revision <= before.Revision {
		t.Fatalf("unexpected forwarding sequence: %+v -> %+v", before, after)
	}

	if err := cache.SetAuthenticated("player", "replacement", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := cache.RevokeAuthentication(ctx, "player", "account"); err != nil {
		t.Fatal(err)
	}
	if owner, ok := cache.IsAuthenticated("player"); !ok || owner != "replacement" {
		t.Fatal("logout cleared a different account")
	}
}

func TestEnhancedLogoutClosesVerifiedSocket(t *testing.T) {
	peer, conn := net.Pipe()
	defer peer.Close()
	defer conn.Close()
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	s := &session{server: &Server{}, client: conn, writeMu: new(sync.Mutex), arenaAdmission: &arenaAdmission{}, authenticated: true}
	s.arenaVerified.Store(true)
	s.updateGuidanceIdentity()
	go s.commandLogout(context.Background(), "")
	p, err := protocol.ReadPacket(peer)
	if err != nil || p.Type != protocol.TypeKick {
		t.Fatalf("Enhanced logout reply = %+v, err = %v", p, err)
	}
	var next [1]byte
	if _, err := peer.Read(next[:]); err != io.EOF || s.arenaVerified.Load() || s.guidanceIdentity.Load() != nil {
		t.Fatalf("Enhanced socket stayed active: %v", err)
	}
}
