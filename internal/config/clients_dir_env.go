package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// ClientsDirEnv overrides the directory Ether uses for third-party web client
// builds (Vela under <dir>/vela and Jellyfin Web under <dir>/jellyfin-web).
// When the directory is writable, Ether serves from it and downloads client
// updates into it instead of <DataDir>/clients. When it is read-only (for
// example a pre-seeded read-only volume), Ether serves from it and disables
// runtime downloads, updates, and rollbacks.
const ClientsDirEnv = "ETHER_CLIENTS_DIR"

// ClientsDirInfo describes the resolved clients directory and whether it is
// provided as a read-only directory by the environment.
type ClientsDirInfo struct {
	Dir             string
	FromEnvironment bool
	ReadOnly        bool
}

// EnvClientsDir returns the cleaned ETHER_CLIENTS_DIR path, or "" when unset.
func EnvClientsDir() string {
	raw := strings.TrimSpace(os.Getenv(ClientsDirEnv))
	if raw == "" {
		return ""
	}
	return filepath.Clean(raw)
}

// ResolveClientsDir returns the clients directory Ether should use. When
// ETHER_CLIENTS_DIR is set, it takes precedence over <dataDir>/clients and its
// writability is probed so read-only pre-seeded mounts disable downloads.
func ResolveClientsDir(dataDir string) ClientsDirInfo {
	if env := EnvClientsDir(); env != "" {
		return ClientsDirInfo{
			Dir:             env,
			FromEnvironment: true,
			ReadOnly:        !dirWritable(env),
		}
	}
	if strings.TrimSpace(dataDir) == "" {
		return ClientsDirInfo{}
	}
	return ClientsDirInfo{
		Dir: filepath.Join(dataDir, "clients"),
	}
}

func dirWritable(dir string) bool {
	fi, err := os.Stat(dir)
	if err == nil {
		if !fi.IsDir() {
			return false
		}
		// Treat a directory with no write permission bits as read-only even
		// when running as root (for example in container tests or CI).
		if fi.Mode().Perm()&0o222 == 0 {
			return false
		}
	} else if errors.Is(err, os.ErrNotExist) {
		for cur, parent := dir, filepath.Dir(dir); parent != "" && parent != cur; cur, parent = parent, filepath.Dir(parent) {
			pfi, perr := os.Stat(parent)
			if perr == nil {
				if !pfi.IsDir() || pfi.Mode().Perm()&0o222 == 0 {
					return false
				}
				break
			}
			if !errors.Is(perr, os.ErrNotExist) {
				return false
			}
		}
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return false
		}
	} else {
		return false
	}
	f, err := os.CreateTemp(dir, ".ether-write-probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}
