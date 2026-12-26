package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const previousSettingsFile = "config.previous.json"

func (s *Store) backupSettings() error {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil // first save
	}
	if err != nil {
		return fmt.Errorf("read settings for backup: %w", err)
	}
	return backupSettings(filepath.Dir(s.path), raw)
}

func backupSettings(dataDir string, raw []byte) error {
	if err := writeFileAtomic(filepath.Join(dataDir, previousSettingsFile), raw, 0o600); err != nil {
		return fmt.Errorf("save previous settings: %w", err)
	}
	return nil
}

// ResetStartupSetting resets a supported node-local setting when no Store is
// running. The caller serializes it with startup and restore. Raw JSON keeps
// sealed credentials and unrelated settings intact.
func ResetStartupSetting(dataDir, setting string) error {
	switch setting {
	case "server.nodeRoles":
		if strings.TrimSpace(os.Getenv(NodeRolesEnv)) != "" {
			return errors.New("node roles are set by the environment")
		}
	case "server.internalAddress":
	default:
		return errors.New("setting cannot be changed from recovery")
	}
	section, key, _ := strings.Cut(setting, ".")
	path := filepath.Join(dataDir, "config.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc, fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	if err := json.Unmarshal(doc[section], &fields); err != nil {
		return err
	}
	if _, ok := fields[key]; !ok {
		return errors.New("setting is no longer saved")
	}
	delete(fields, key)
	doc[section], err = json.Marshal(fields)
	if err != nil {
		return err
	}
	next, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := backupSettings(dataDir, raw); err != nil {
		return err
	}
	return writeFileAtomic(path, next, 0o600)
}
