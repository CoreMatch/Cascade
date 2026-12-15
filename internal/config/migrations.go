package config

import (
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/goccy/go-yaml"
)

// migrateConfig applies each version step to the full YAML map so settings
// unknown to Cascade survive the rewrite.
func migrateConfig(version int, data []byte) ([]byte, error) {
	var values map[string]any
	if err := yaml.Unmarshal(data, &values); err != nil {
		return nil, err
	}
	if values == nil {
		values = make(map[string]any)
	}
	for version < configVersion {
		switch version {
		case 0, 1:
			if version == 0 {
				setMissing(values, "register_timeout_sec", 5)
				values["backends"] = []any{}
				values["health_interval_sec"] = 5
				values["room_snapshot_interval_sec"] = 5
				values["pending_session_timeout_sec"] = 5
				values["proxy_issuer"] = "cascade"
			} else {
				setMissing(values, "backends", []any{})
				setMissing(values, "health_interval_sec", 5)
				setMissing(values, "room_snapshot_interval_sec", 5)
				setMissing(values, "pending_session_timeout_sec", 5)
				setMissing(values, "proxy_issuer", "cascade")
			}
			version = 2
		case 2:
			// Taking ownership of the backend's dialogs still requires opt-in.
			setMissing(values, "lobby_room_chooser", false)
			version = 3
		default:
			return nil, fmt.Errorf("no migration from version %d to %d", version, configVersion)
		}
		values["version"] = version
	}
	return yaml.Marshal(values)
}

func setMissing(values map[string]any, key string, value any) {
	if _, exists := values[key]; !exists {
		values[key] = value
	}
}

// replaceMigratedConfig keeps a private backup of the exact original bytes,
// then renames a fully written file over the existing config.
func replaceMigratedConfig(path string, version int, original, migrated []byte) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return err
	}
	dir := filepath.Dir(resolved)
	backupPattern := fmt.Sprintf("%s.bak.v%d-*", filepath.Base(resolved), version)
	backup, err := writeMigrationFile(dir, backupPattern, original, 0600)
	if err != nil {
		return fmt.Errorf("back up config: %w", err)
	}
	log.Printf("[config] backed up %s to %s", path, backup)

	staged, err := writeMigrationFile(dir, ".cascade-config-*", migrated, info.Mode().Perm())
	if err != nil {
		return fmt.Errorf("stage migrated config: %w", err)
	}
	defer os.Remove(staged)
	if err := os.Rename(staged, resolved); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	return nil
}

func writeMigrationFile(dir, pattern string, data []byte, mode os.FileMode) (name string, err error) {
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			file.Close()
			os.Remove(file.Name())
		}
	}()
	if _, err := file.Write(data); err != nil {
		return "", err
	}
	if err := file.Chmod(mode); err != nil {
		return "", err
	}
	if err := file.Sync(); err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	return file.Name(), nil
}
