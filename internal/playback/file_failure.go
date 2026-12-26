package playback

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/core"
)

func isPlaybackFileFailure(err error) bool {
	var failure *core.PlaybackFileError
	return errors.As(err, &failure)
}

func (m *Manager) fileFailureKey(s *session, res *core.Resolution, revision string) string {
	if revision == "" {
		return ""
	}
	key, _ := json.Marshal([]any{m.opts.EtherVersion, s.ident.key, s.profileKey, res.Release.ID, revision, nzbHash(res.NZB)})
	return fmt.Sprintf("%x", sha256.Sum256(key))
}

func (m *Manager) fileFailurePath(key string) string {
	return filepath.Join(m.opts.DataDir, "playback", "file-failures", key)
}

func (m *Manager) rememberFileFailure(g *generation, err error) {
	var failure *core.PlaybackFileError
	if !errors.As(err, &failure) {
		return
	}
	reason := OwnerError(failure)
	g.filePlaybackFailure.Store(&reason)
	if g.fileFailureKey == "" {
		return
	}
	m.mu.Lock()
	if m.fileFailures == nil {
		m.fileFailures = make(map[string]string)
	}
	m.fileFailures[g.fileFailureKey] = reason
	m.mu.Unlock()
	if m.opts.DataDir == "" {
		return
	}
	path := m.fileFailurePath(g.fileFailureKey)
	writeErr := os.MkdirAll(filepath.Dir(path), 0700)
	if writeErr == nil {
		writeErr = atomicfile.Write(path, []byte(reason), 0600)
	}
	if writeErr != nil {
		m.log.Warn("could not save playback file failure", "err", writeErr)
	}
}

func (m *Manager) previousFileFailure(key string) error {
	if key == "" {
		return nil
	}
	m.mu.Lock()
	reason := m.fileFailures[key]
	m.mu.Unlock()
	if reason == "" && m.opts.DataDir != "" {
		if data, err := os.ReadFile(m.fileFailurePath(key)); err == nil {
			reason = string(data)
		}
	}
	if reason == "" {
		return nil
	}
	return &core.PlaybackFileError{Cause: errors.New(reason)}
}
