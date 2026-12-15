//go:build !windows

package service

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/braedonsaunders/ether/internal/atomicfile"
)

const endpointsFile = "local-endpoints.json"

func PublishLocalEndpoints(dataDir string, endpoints LocalEndpoints) error {
	raw, err := marshalLocalEndpoints(endpoints)
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(dataDir, endpointsFile), raw, 0600)
}

func ReadLocalEndpoints(dataDir string) (LocalEndpoints, error) {
	raw, err := os.ReadFile(filepath.Join(dataDir, endpointsFile))
	if err != nil {
		return LocalEndpoints{}, err
	}
	return parseLocalEndpoints(raw)
}

// Older servers published their console URL on Windows only.
func ReadLocalURL(dataDir string) (string, error) { return "", errors.ErrUnsupported }
