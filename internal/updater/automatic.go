package updater

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
)

// Older update managers remove unrecognized files from the downloads
// directory, so keep this record in a subdirectory they leave alone.
func automaticStatePath(dir string) string {
	return filepath.Join(dir, "state", "automatic.json")
}

// AutomaticUpdateHold is a local pause independent of the saved update setting.
type AutomaticUpdateHold struct {
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// automaticState belongs to this installation and is never part of a backup.
type automaticState struct {
	HighestVersion string               `json:"highestVersion,omitempty"`
	LastVersion    string               `json:"lastVersion,omitempty"`
	Hold           *AutomaticUpdateHold `json:"hold,omitempty"`
}

func readAutomaticState(dir string) (automaticState, bool, error) {
	var state automaticState
	found, err := readJSON(automaticStatePath(dir), &state)
	return state, found, err
}

func (s automaticState) save(dir string) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	path := automaticStatePath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(path, raw, 0o600)
}

// RecordRunningVersion remembers version precedence across restarts and
// restores. Resuming on an older version applies to subsequent starts of
// that same version. Another change to a version below the high-water mark
// pauses automatic updates again.
func RecordRunningVersion(dir, current string, now time.Time) error {
	if _, err := ParseVersion(current); err != nil {
		return nil
	}
	state, _, err := readAutomaticState(dir)
	if err != nil {
		return err
	}
	if state.HighestVersion == "" {
		// Use history left by the old updater where available. A pending
		// target only counts once that binary has actually started.
		var installed InstalledUpdate
		var failed FailedUpdate
		var pending Pending
		_, _ = readJSON(InstalledPath(dir), &installed)
		_, _ = readJSON(FailedPath(dir), &failed)
		_, _ = readJSON(PendingPath(dir), &pending)
		versions := []string{installed.From, installed.To, failed.From, failed.Version, pending.From}
		if pending.Attempts > 0 {
			versions = append(versions, pending.To)
		}
		for _, version := range versions {
			if Newer(version, state.HighestVersion) {
				state.HighestVersion = version
			}
		}
	}
	if sameVersion(current, state.LastVersion) {
		return nil
	}
	if Newer(current, state.HighestVersion) {
		state.HighestVersion = current
	}
	if state.Hold == nil && Newer(state.HighestVersion, current) {
		state.Hold = &AutomaticUpdateHold{Reason: "downgrade", At: now.UTC()}
	}
	state.LastVersion = current
	return state.save(dir)
}

// HoldAfterRestore runs before the restore can be confirmed and served.
func HoldAfterRestore(dataDir string, at time.Time) error {
	dir := filepath.Join(dataDir, "updates")
	state, _, err := readAutomaticState(dir)
	if err != nil {
		return err
	}
	state.Hold = &AutomaticUpdateHold{Reason: "restore", At: at.UTC()}
	return state.save(dir)
}

// ReadAutomaticUpdateHold also supports status on nodes where update
// management is disabled by the operator.
func ReadAutomaticUpdateHold(dir string) (*AutomaticUpdateHold, error) {
	state, _, err := readAutomaticState(dir)
	return state.Hold, err
}

func (m *Manager) ResumeAutomaticUpdates() error {
	prev := m.statusSig()
	defer func() { m.notifyStatusChanged(prev) }()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.automaticStateErr != nil {
		return fmt.Errorf("read automatic update settings: %w", m.automaticStateErr)
	}
	if m.automatic.Hold == nil {
		return nil
	}
	state := m.automatic
	state.Hold = nil
	if err := state.save(m.opts.Dir); err != nil {
		return err
	}
	m.automatic = state
	m.wake()
	return nil
}
