package plugin

import (
	"encoding/json"
	"io"
	"log"
	"net/http/httptest"
	"testing"
	"time"

	"cascade/internal/transfer"
)

func TestTransferCompletionIsDirectedToVerifiedPrincipal(t *testing.T) {
	pluginEndpoint := func(id string) (*fakePlugin, string) {
		f := newFakePlugin(testSecretHex)
		f.mID = id
		f.subscribe[EventTransferCompleted] = EventCapability{Versions: []int{1}}
		server := httptest.NewServer(f)
		t.Cleanup(server.Close)
		return f, server.URL
	}
	owner, ownerURL := pluginEndpoint("router")
	observer, observerURL := pluginEndpoint("observer")
	imposter, imposterURL := pluginEndpoint("imposter")
	cfg := NewConfig()
	cfg.Entries = []Entry{
		{Name: "router", BaseURL: ownerURL, Secrets: []string{testSecretHex}, TransferPrincipal: "router"},
		{Name: "observer", BaseURL: observerURL, Secrets: []string{testSecretHex}},
		{Name: "misbound", BaseURL: imposterURL, Secrets: []string{testSecretHex}, TransferPrincipal: "other"},
	}
	h, err := New(cfg, ProxyInfo{ProxyID: "p"}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.EmitTransferCompleted("router", transfer.Receipt{RequestID: "move", State: "redirected"})
	h.EmitTransferCompleted("other", transfer.Receipt{RequestID: "other", State: "failed"})
	h.EmitTransferCompleted("router", transfer.Receipt{RequestID: "move", State: "admitted"})
	waitUntil(t, 2*time.Second, func() bool { return owner.count(EventTransferCompleted) == 1 })
	var event struct {
		Receipt transfer.Receipt `json:"receipt"`
	}
	if err := json.Unmarshal([]byte(owner.lastBody(EventTransferCompleted)), &event); err != nil ||
		event.Receipt.State != "admitted" || event.Receipt.RequestID != "move" {
		t.Fatalf("invalid completion event: %+v %v", event, err)
	}
	if observer.count(EventTransferCompleted) != 0 || imposter.count(EventTransferCompleted) != 0 {
		t.Fatal("completion was sent outside the requesting principal")
	}
}
