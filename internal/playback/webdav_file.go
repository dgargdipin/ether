package playback

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
)

// WebDAVFileMetadata reads the same opened generation used for WebDAV GET.
// It never resolves a source or renews a playback session.
func (m *Manager) WebDAVFileMetadata(id string) (int64, string, bool) {
	s := m.lookup(id)
	if s == nil || s.ident.surface != "webdav" {
		return 0, "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.originalRevision != "" {
		return 0, "", false
	}
	return s.cur.webDAVFileMetadata()
}

func (g *generation) webDAVFileMetadata() (int64, string, bool) {
	if g == nil || g.src == nil {
		return 0, "", false
	}
	size := g.src.Size()
	if size <= 0 {
		return 0, "", false
	}
	release := g.res.Release
	revision := core.SourceRevision(&core.PlaySession{Key: g.sess.ident.key, Source: g.src})
	// A provider URL or logical ID alone need not identify immutable
	// bytes. Require a local file revision or a concrete source descriptor.
	_, local := g.src.(core.LocalFileSource)
	if revision == "" || (!local && release.SourceHash == "" && release.InfoHash == "") {
		return size, "", true
	}
	identity, _ := json.Marshal(struct {
		Release, Revision, SourceHash, InfoHash string
		Size                                    int64
	}{release.ID, revision, release.SourceHash, release.InfoHash, size})
	return size, `"` + fmt.Sprintf("%x", sha256.Sum256(identity)) + `"`, true
}
