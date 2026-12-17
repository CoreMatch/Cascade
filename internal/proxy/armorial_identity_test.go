package proxy

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"cascade/internal/auth"
	"cascade/internal/config"
	"cascade/internal/protocol"
)

func TestArmorialProjectionPreservesRegistrationAndRejectsOfflineAlias(t *testing.T) {
	key := bytes.Repeat([]byte{73}, 32)
	cfg := config.Config{RWArena: config.RWArenaConfig{ArmorialIssuer: "rw.example", Deployment: "lobby"}}
	server := &Server{cfg: cfg, armorialKey: key}
	profile := &auth.RWArmorialProfile{ID: "98b8810f7adb4cc5b2f8f9637a75d23a", Name: "玩家🐬"}
	s := &session{server: server, arenaAdmission: &arenaAdmission{profile: profile}}
	packet := func(name, id string) protocol.Packet {
		w := protocol.NewWriter()
		protocol.RequireNoError(w.String("com.corrodinggames.rts"))
		w.Int32(5)
		w.Int32(176)
		w.Int32(176)
		protocol.RequireNoError(w.String(name))
		w.Bool(true)
		protocol.RequireNoError(w.String("unchanged optional"))
		protocol.RequireNoError(w.String("unchanged compatibility"))
		protocol.RequireNoError(w.String(id))
		w.Raw([]byte{0, 255, 9, 34})
		return w.Packet(protocol.TypeRegisterPlayer)
	}
	native := strings.Repeat("AB", 32)
	projected, err := s.projectArmorialRegistration(packet("Editable name", native))
	if err != nil {
		t.Fatal(err)
	}
	name, id, err := protocol.DecodeRegister(projected.Body)
	if err != nil || s.nativePlayerID != native || name != profile.Name || len(id) != 64 ||
		!armorialReservedID(id) || !slices.Equal(projected.Body, packet(profile.Name, id).Body) {
		t.Fatal("projected registration must preserve every other native field")
	}
	next, err := s.projectArmorialRegistration(packet("Other device", strings.Repeat("12", 32)))
	if err != nil || !slices.Equal(next.Body, projected.Body) {
		t.Fatal("the same profile must have the same projection on another device")
	}
	if id == armorialPlayerID(key, "other.issuer", "lobby", profile.ID) ||
		id == armorialPlayerID(key, "rw.example", "other", profile.ID) ||
		id == armorialPlayerID(key, "rw.example", "lobby", "e1914157b9cc48bb920477a2a879a407") {
		t.Fatal("issuer, deployment and profile must each scope the identity")
	}
	offline := &session{server: server}
	for _, supplied := range []string{id, strings.ToLower(id)} {
		if err := offline.bindRegisteredPlayer(context.Background(), packet("Offline", supplied).Body); err == nil {
			t.Fatal("stock registration could claim the verified namespace")
		}
	}
}
