package proxy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const vetoTestSecretHex = "fedcba9876543210fedcba9876543210"

// vetoFakePlugin 是契约形状的假插件：manifest 协商 + 签名应答 + 可配置裁决
type vetoFakePlugin struct {
	secret []byte

	mu           sync.Mutex
	routeVerdict string // player.route 的应答正文
	counts       map[string]int
}

func newVetoFakePlugin(verdict string) *vetoFakePlugin {
	raw, _ := hex.DecodeString(vetoTestSecretHex)
	return &vetoFakePlugin{
		secret:       raw,
		routeVerdict: verdict,
		counts:       map[string]int{},
	}
}

func (f *vetoFakePlugin) signWrite(w http.ResponseWriter, status int, body []byte) {
	ts := time.Now().Unix()
	mac := hmac.New(sha256.New, f.secret)
	fmt.Fprintf(mac, "%d.", ts)
	mac.Write(body)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Cascade-Timestamp", strconv.FormatInt(ts, 10))
	w.Header().Set("X-Cascade-Signature", "v1="+hex.EncodeToString(mac.Sum(nil)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (f *vetoFakePlugin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/manifest":
		manifest := map[string]any{
			"schema":   "cascade-plugin/manifest",
			"protocol": "cascade-plugin/v1",
			"id":       "veto-fake",
			"version":  "0.0.1",
			"events": map[string]any{
				"player.registered": map[string]any{"versions": []int{1}},
				"player.route":      map[string]any{"versions": []int{1}, "veto": true},
				"player.routed":     map[string]any{"versions": []int{1}},
			},
		}
		body, _ := json.Marshal(manifest)
		f.signWrite(w, http.StatusOK, body)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/events/"):
		name := strings.TrimPrefix(r.URL.Path, "/v1/events/")
		_, _ = io.ReadAll(r.Body)
		f.mu.Lock()
		f.counts[name]++
		verdict := f.routeVerdict
		f.mu.Unlock()
		resp := []byte(`{}`)
		if name == "player.route" && verdict != "" {
			resp = []byte(verdict)
		}
		f.signWrite(w, http.StatusOK, resp)
	default:
		http.NotFound(w, r)
	}
}

func (f *vetoFakePlugin) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counts[name]
}
