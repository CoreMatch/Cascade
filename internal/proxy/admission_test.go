package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"cascade/internal/backend"
	"cascade/internal/config"
)

func TestAdmissionIndependentlyPinsExactDestination(t *testing.T) {
	created := time.Now().UTC()
	arrivals := make(chan backend.SessionAdmission, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sessions/sid/admission" {
			t.Errorf("unexpected admission request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		select {
		case result := <-arrivals:
			_ = json.NewEncoder(w).Encode(result)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(upstream.Close)
	client, err := backend.NewClient(config.BackendConfig{
		ID: "dest", ControlURL: upstream.URL, GameAddress: "127.0.0.1:5124", TrustMode: "ip",
	}, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	s := &session{server: &Server{}, backendClient: client, sessionID: "sid", expectedRoom: "R17", expectedRoomCreatedAt: created}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if done, failed := s.readBattleroomAdmission(ctx); done || failed {
		t.Fatal("accepted admission before the backend confirmed it")
	}
	arrivals <- backend.SessionAdmission{BackendID: "dest", RoomCode: "R17", RoomCreatedAt: created.Add(time.Second)}
	if done, failed := s.readBattleroomAdmission(ctx); done || !failed || s.admittedRoom.Load() != nil {
		t.Fatal("accepted a replacement generation")
	}
	arrivals <- backend.SessionAdmission{BackendID: "dest", RoomCode: "R17", RoomCreatedAt: created}
	if done, failed := s.readBattleroomAdmission(ctx); !done || failed || s.admittedRoom.Load() == nil {
		t.Fatal("did not accept exact admission without guidance")
	}
}
