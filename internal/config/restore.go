package config

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// PrepareRestoreSettings adjusts the listener and database for a standalone
// restore. Leave missing settings and legacy fields for OpenAfterRestore,
// which runs against the final data directory.
func PrepareRestoreSettings(stagedDir, dataDir string, current Server) error {
	_, locks, err := loadOperatorPolicy(dataDir)
	if err != nil {
		return err
	}
	path := filepath.Join(stagedDir, "config.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	key, err := credentialKey(stagedDir, raw)
	if err != nil {
		return err
	}
	plain, _, err := openDocument(raw, key)
	if err != nil {
		return err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(plain, &doc); err != nil {
		return err
	}
	server := make(map[string]json.RawMessage)
	if err := json.Unmarshal(doc["server"], &server); err != nil {
		return err
	}
	if server == nil {
		server = make(map[string]json.RawMessage)
	}
	// Keep the saved port when an environment setting owns the listener.
	if (&Store{settingLocks: locks}).EnvironmentLock("server.port") == "" {
		server["port"], _ = json.Marshal(current.Port)
	}
	server["bindAddress"], _ = json.Marshal(current.BindAddress)
	doc["server"], err = json.Marshal(server)
	if err != nil {
		return err
	}
	delete(doc, "database")
	plain, err = json.Marshal(doc)
	if err != nil {
		return err
	}
	if _, _, err := decodeOverDefaults(Defaults(dataDir), plain); err != nil {
		return err
	}
	sealed, err := sealDocument(plain, key)
	if err != nil {
		return err
	}
	return writeFileAtomicWithDirSync(path, sealed, 0o600, syncDirAfterRename)
}
