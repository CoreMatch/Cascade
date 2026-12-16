package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
)

func TestMigrateV1ToCurrentPreservesExistingSettings(t *testing.T) {
	input := []byte("version: 1\ngame_listen_addr: ':6000'\ndb_path: data/players.db\nmax_connections: 200\n")
	output, err := migrateConfig(1, input)
	if err != nil {
		t.Fatal(err)
	}
	var migrated fileConfig
	if err := yaml.Unmarshal(output, &migrated); err != nil {
		t.Fatalf("unmarshal migrated config: %v", err)
	}
	if migrated.Version != configVersion {
		t.Fatalf("version = %d, want %d", migrated.Version, configVersion)
	}
	if migrated.GameListenAddr != ":6000" || migrated.DBPath != "data/players.db" {
		t.Fatalf("migration lost existing settings: %+v", migrated)
	}
	if migrated.MaxConnections != 200 {
		t.Fatalf("max_connections = %d, want preserved 200", migrated.MaxConnections)
	}
	if migrated.HealthIntervalSec != 5 || migrated.PendingSessionTimeoutSec != 5 {
		t.Fatalf("v2 proxy defaults missing: %+v", migrated)
	}
}

func TestConfigDefaultsDoNotInventBackend(t *testing.T) {
	cfg := fileConfigToConfig(defaultFileConfig())
	if cfg.DefaultBackendID != "" || len(cfg.Backends) != 0 {
		t.Fatalf("default config should require explicit backend configuration: %+v", cfg)
	}
	if cfg.MaxConnections != 0 {
		t.Fatalf("max connections = %d, want no default limit", cfg.MaxConnections)
	}
	if strings.TrimSpace(cfg.ProxyIssuer) == "" {
		t.Fatal("proxy issuer default must be set")
	}
}

func TestLoadConfigMigratesV2AndKeepsBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	original := []byte("version: 2\nrequire_chat_sign_in: true\nlobby_room_chooser: false\nfuture_setting: retained\n")
	if err := os.WriteFile(path, original, 0640); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != configVersion || cfg.LobbyRoomChooser || !cfg.RequireChatSignIn {
		t.Fatal("migration did not advance the version and preserve the explicitly disabled chooser")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(data, &values); err != nil {
		t.Fatal(err)
	}
	if values["future_setting"] != "retained" {
		t.Fatal("migration removed an unrecognized key")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0640 {
		t.Fatalf("config permissions changed: %v, %v", info, err)
	}

	if _, err := loadConfigFile(path); err != nil {
		t.Fatal(err)
	}
	backups, err := filepath.Glob(path + ".bak.v2-*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected exactly one v2 backup, got %v (%v)", backups, err)
	}
	backup, err := os.ReadFile(backups[0])
	if err != nil || string(backup) != string(original) {
		t.Fatalf("backup did not preserve the original config: %v", err)
	}
	if info, err := os.Stat(backups[0]); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("backup is not private: %v, %v", info, err)
	}
}

func TestMigrateV2EnablesChooserWhenMissing(t *testing.T) {
	data, err := migrateConfig(2, []byte("version: 2\nrequire_chat_sign_in: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(data, &values); err != nil {
		t.Fatal(err)
	}
	if values["lobby_room_chooser"] != true {
		t.Fatal("missing chooser setting must migrate to an explicit true")
	}
}

func TestLoadConfigDefaultsLobbyChooser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	generated, err := loadConfigFile(path)
	if err != nil || !generated.LobbyRoomChooser {
		t.Fatalf("new config must enable the chooser by default: %v", err)
	}

	if err := os.WriteFile(path, []byte("version: 3\n"), 0600); err != nil {
		t.Fatal(err)
	}
	existing, err := loadConfigFile(path)
	if err != nil || !existing.LobbyRoomChooser {
		t.Fatalf("v3 config without a chooser setting must load the default: %v", err)
	}
}

func TestArenaServiceCredentialsComeOnlyFromEnvironmentAndAreNotSerialized(t *testing.T) {
	t.Setenv("RWGIN_RW_ARENA_CLIENT_SECRET", "outbound-secret")
	t.Setenv("RWGIN_RW_ARENA_VERIFIER_SECRET", "verification-secret")
	cfg := Config{}
	applyEnvOverrides(&cfg)
	if cfg.RWArena.ServiceKey != "outbound-secret" || cfg.RWArena.VerifierKey != "verification-secret" {
		t.Fatal("Arena service credentials were not loaded from their dedicated environment variables")
	}
	serialized, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serialized), "outbound-secret") || strings.Contains(string(serialized), "verification-secret") {
		t.Fatal("Arena service secret appeared in serialized configuration")
	}
}

func TestArenaServiceDirectionsLoadIndependentIdentities(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	data := []byte(`version: 3
rw_arena:
  resource: "https://cascade.example/rw"
  arena_client_id: "arena-to-cascade"
  authorization_resource: "https://arena.example/rw"
  authorization_client_id: "cascade-to-arena"
  verifier_client_id: "cascade-verifier"
`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rw := cfg.RWArena
	if rw.Resource != "https://cascade.example/rw" || rw.Principal != "arena-to-cascade" ||
		rw.AuthorizationResource != "https://arena.example/rw" || rw.AuthorizationClientID != "cascade-to-arena" ||
		rw.VerifierID != "cascade-verifier" || rw.Enabled || rw.PublishLobby {
		t.Fatal("Arena OAuth directions must stay separate without enabling publication or admission")
	}
}
