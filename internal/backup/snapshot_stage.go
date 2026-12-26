package backup

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	snapshotStagePrefix = ".snapshot-"
	snapshotDestination = "shared-destination"
	snapshotCompanion   = "publishing-companion"
)

var errBackupStopping = errors.New("Ether is stopping")

// makeSnapshotStage keeps a local record of shared stages so startup can
// clean up only our own files, even if the shared destination has changed.
func (s *Service) makeSnapshotStage(dir string, shared bool) (string, func(), error) {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return "", nil, err
	}
	prefix := snapshotStagePrefix
	if shared {
		// Stage names must also be unique across nodes sharing the target.
		prefix += rand.Text() + "-"
	}
	local, err := os.MkdirTemp(s.dir, prefix)
	if err != nil {
		return "", nil, err
	}
	cleanupLocal := func() { _ = os.RemoveAll(local) }
	if !shared {
		return local, cleanupLocal, nil
	}
	info, err := os.Stat(s.dir)
	if err != nil {
		cleanupLocal()
		return "", nil, err
	}
	target, err := os.Stat(dir)
	if err != nil {
		cleanupLocal()
		return "", nil, err
	}
	if os.SameFile(info, target) {
		return local, cleanupLocal, nil
	}
	// Reserve a name locally before creating the matching shared directory.
	// A separate prefix prevents collisions with legacy shared stages.
	stage := filepath.Join(dir, ".shared-"+filepath.Base(local))
	if err := os.WriteFile(filepath.Join(local, snapshotDestination), []byte(dir), 0600); err != nil {
		cleanupLocal()
		return "", nil, err
	}
	if err := os.Mkdir(stage, 0700); err != nil {
		cleanupLocal()
		return "", nil, err
	}
	return stage, func() {
		if os.RemoveAll(stage) == nil {
			cleanupLocal()
		}
	}, nil
}

// CleanInterruptedSnapshots removes abandoned creation stages. The caller
// holds the instance lock and has yet to admit any backup requests.
func (s *Service) CleanInterruptedSnapshots() error {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), snapshotStagePrefix) {
			continue
		}
		local := filepath.Join(s.dir, entry.Name())
		if err := cleanSnapshotStage(local); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", entry.Name(), err))
		}
	}
	return errors.Join(failures...)
}

func cleanSnapshotStage(local string) error {
	dest, err := os.ReadFile(filepath.Join(local, snapshotDestination))
	if err == nil && filepath.IsAbs(string(dest)) {
		shared := filepath.Join(string(dest), ".shared-"+filepath.Base(local))
		if err := removeSnapshotStage(shared); err != nil {
			return err
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return removeSnapshotStage(local)
}

func removeSnapshotStage(stage string) error {
	info, err := os.Lstat(stage)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected a backup staging directory at %s", stage)
	}
	raw, err := os.ReadFile(filepath.Join(stage, snapshotCompanion))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	name := string(raw)
	if filepath.Base(name) == name && strings.HasPrefix(name, "ether-") && strings.HasSuffix(name, ".tar.gz") {
		bundle := filepath.Join(filepath.Dir(stage), name)
		if _, err := os.Lstat(bundle); errors.Is(err, os.ErrNotExist) {
			if err := os.RemoveAll(bundle + ".packs"); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	return os.RemoveAll(stage)
}
