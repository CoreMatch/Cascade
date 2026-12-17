package proxy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"cascade/internal/protocol"
)

// Armorial RW reserves this native-format prefix on an opted-in deployment.
// Check it before stock authentication and before forwarding any registration.
const armorialIdentityPrefix = "A2F7D94C"

func armorialReservedID(value string) bool {
	return len(value) >= len(armorialIdentityPrefix) && strings.EqualFold(value[:len(armorialIdentityPrefix)], armorialIdentityPrefix)
}

func armorialPlayerID(key []byte, issuer, deployment, profile string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("armorial-rw-player-v1\x00" + issuer + "\x00" + deployment + "\x00" + profile))
	return armorialIdentityPrefix + strings.ToUpper(hex.EncodeToString(mac.Sum(nil)))[len(armorialIdentityPrefix):]
}

func (s *session) isArmorial() bool {
	return s.arenaAdmission != nil && s.arenaAdmission.profile != nil
}

func (s *session) projectArmorialRegistration(packet protocol.Packet) (protocol.Packet, error) {
	if !s.isArmorial() {
		return packet, nil
	}
	_, native, err := protocol.DecodeRegister(packet.Body)
	if err != nil || len(native) != 64 || len(s.server.armorialKey) != 32 {
		return protocol.Packet{}, errors.New("Armorial RW registration is invalid")
	}
	if _, err := hex.DecodeString(native); err != nil {
		return protocol.Packet{}, errors.New("Armorial RW registration has an invalid native ID")
	}
	s.nativePlayerID = native
	profile := s.arenaAdmission.profile
	cfg := s.server.cfg.RWArena
	effective := armorialPlayerID(s.server.armorialKey, cfg.ArmorialIssuer, cfg.Deployment, profile.ID)
	return protocol.WithRegisterIdentity(packet, profile.Name, effective)
}

func (s *session) forwardArmorialRegistration(packet protocol.Packet) error {
	if !s.isArmorial() {
		return nil
	}
	return protocol.WritePacket(s.backend, packet)
}
