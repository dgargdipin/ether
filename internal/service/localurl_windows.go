//go:build windows

package service

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// HKLM\Software inherits read access for ordinary users, but only privileged
// processes can write it. Publish only a non-secret URL, never config or tokens.
// Separate installations/data directories must not redirect each other's tray.
func localURLKey(dataDir string) (string, error) {
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(abs))))
	return fmt.Sprintf(`SOFTWARE\Ether\LocalEndpoints\%x`, digest), nil
}

// PublishLocalEndpoints records both bound listeners in one registry value.
func PublishLocalEndpoints(dataDir string, endpoints LocalEndpoints) error {
	key, err := localURLKey(dataDir)
	if err != nil {
		return err
	}
	raw, err := marshalLocalEndpoints(endpoints)
	if err != nil {
		return err
	}
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, key, registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer k.Close()
	if err := k.SetStringValue("Endpoints", string(raw)); err != nil {
		return err
	}
	// Keep older trays working during an upgrade.
	return k.SetStringValue("URL", endpoints.ConsoleURL)
}

func ReadLocalEndpoints(dataDir string) (LocalEndpoints, error) {
	key, err := localURLKey(dataDir)
	if err != nil {
		return LocalEndpoints{}, err
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, key, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return LocalEndpoints{}, err
	}
	defer k.Close()
	raw, _, err := k.GetStringValue("Endpoints")
	if err != nil {
		return LocalEndpoints{}, err
	}
	return parseLocalEndpoints([]byte(raw))
}

// ReadLocalURL does not require access to the private service data directory.
func ReadLocalURL(dataDir string) (string, error) {
	key, err := localURLKey(dataDir)
	if err != nil {
		return "", err
	}
	return readLocalURL(registry.LOCAL_MACHINE, key)
}

func writeLocalURL(root registry.Key, path, base string) error {
	if !validLocalURL(base) {
		return fmt.Errorf("invalid local service URL")
	}
	k, _, err := registry.CreateKey(root, path, registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringValue("URL", base)
}

func readLocalURL(root registry.Key, path string) (string, error) {
	k, err := registry.OpenKey(root, path, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "", err
	}
	defer k.Close()
	base, _, err := k.GetStringValue("URL")
	if err != nil {
		return "", err
	}
	if !validLocalURL(base) {
		return "", fmt.Errorf("invalid published local service URL")
	}
	return base, nil
}
