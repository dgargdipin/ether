package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
)

const maxCapabilityCacheBytes = 4 << 20

type capabilityRecord[T any] struct {
	Version int    `json:"version"`
	Key     string `json:"key"`
	Result  T      `json:"result"`
}

// CapabilityCachePath is the node-local directory for independent hardware
// probe and performance measurement files. The caller owns its filename.
func CapabilityCachePath(dataDir, name string) string {
	return filepath.Join(dataDir, "cache", "capabilities", name)
}

// ReadCapabilityCache loads a result only when its file format is recognized.
// Callers compare the returned key against their current inputs separately.
func ReadCapabilityCache[T any](path string, version int) (string, T, error) {
	var rec capabilityRecord[T]
	st, err := os.Stat(path)
	if err != nil {
		return "", rec.Result, err
	}
	if !st.Mode().IsRegular() || st.Size() > maxCapabilityCacheBytes {
		return "", rec.Result, errors.New("invalid capability cache file")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	data, err := atomicfile.Read(ctx, path)
	if err != nil {
		return "", rec.Result, err
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return "", rec.Result, err
	}
	if rec.Version != version || rec.Key == "" {
		return "", rec.Result, errors.New("unsupported capability cache format")
	}
	return rec.Key, rec.Result, nil
}

// WriteCapabilityCache replaces a capability file without exposing a partial
// result to a reader, including on Windows.
func WriteCapabilityCache[T any](path string, version int, key string, result T) error {
	if key == "" {
		return errors.New("cannot save a capability result without an identity")
	}
	data, err := json.Marshal(capabilityRecord[T]{Version: version, Key: key, Result: result})
	if err != nil {
		return err
	}
	if len(data) > maxCapabilityCacheBytes {
		return errors.New("capability result exceeds size limit")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(path, data, 0o600)
}
