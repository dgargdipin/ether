package veladist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/textclip"
	"github.com/braedonsaunders/ether/internal/updater"
)

// ErrNotesNotFound reports release notes for a version Ether does not know:
// neither the installed Vela build nor the release a check offered.
var ErrNotesNotFound = errors.New("release notes not found for this version")

// Notes is the changelog for one known Vela version.
type Notes struct {
	Version   string    `json:"version"`
	Markdown  string    `json:"markdown,omitempty"`
	NotesURL  string    `json:"notesUrl,omitempty"`
	Published time.Time `json:"published,omitempty"`
}

const maxNotesResponse = 1 << 20

func githubNotesURL(version string) string {
	return "https://api.github.com/repos/braedonsaunders/vela/releases/tags/v" + version
}

// notesMetadataLocked resolves the version and publish date from current
// release state. The release's original version is used for display.
func (m *Manager) notesMetadataLocked(key string) Notes {
	installed := m.installedVersion()
	switch {
	case installed != "" && key == updater.ReleaseVersionKey(installed):
		notes := Notes{Version: installed}
		var stored Release
		if raw, err := os.ReadFile(filepath.Join(m.live(), ".ether-release.json")); err == nil &&
			json.Unmarshal(raw, &stored) == nil && key == updater.ReleaseVersionKey(stored.Version) {
			notes.Published = stored.PublishedAt
		}
		return notes
	case m.release != nil && key == updater.ReleaseVersionKey(m.release.Version):
		return Notes{Version: m.release.Version, Published: m.release.PublishedAt}
	default:
		return Notes{}
	}
}

func (m *Manager) pruneNotesLocked(installed string) {
	installedKey := updater.ReleaseVersionKey(installed)
	var offeredKey string
	if m.release != nil {
		offeredKey = updater.ReleaseVersionKey(m.release.Version)
	}
	for key := range m.notes {
		if key != installedKey && key != offeredKey {
			delete(m.notes, key)
		}
	}
}

func (n Notes) withRemote(remote Notes) Notes {
	n.Markdown = remote.Markdown
	n.NotesURL = remote.NotesURL
	if n.NotesURL == "" {
		n.NotesURL = fmt.Sprintf("https://github.com/braedonsaunders/vela/releases/tag/v%s", notesTagVersion(n.Version))
	}
	if !remote.Published.IsZero() {
		n.Published = remote.Published
	}
	return n
}

func notesTagVersion(version string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(version), "v"))
}

// Notes returns the GitHub release body for the installed or offered Vela
// version. Only successful fetches are cached. On failure the console still
// receives locally known release metadata and can retry on its next request.
func (m *Manager) Notes(ctx context.Context, version string) (Notes, error) {
	key := updater.ReleaseVersionKey(version)
	if key == "" {
		return Notes{}, ErrNotesNotFound
	}
	m.mu.Lock()
	local := m.notesMetadataLocked(key)
	cached, ok := m.notes[key]
	m.mu.Unlock()
	if local.Version == "" {
		return Notes{}, ErrNotesNotFound
	}
	if ok {
		return local.withRemote(cached), nil
	}

	tagVersion := notesTagVersion(local.Version)
	url := githubNotesURL(tagVersion)
	if m.notesURL != nil {
		url = m.notesURL(tagVersion)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := readSource(ctx, m.client, url, false, maxNotesResponse)
	var release *struct {
		Body        string    `json:"body"`
		HTMLURL     string    `json:"html_url"`
		PublishedAt time.Time `json:"published_at"`
	}
	var remote Notes
	fetched := err == nil && utf8.Valid(raw) && json.Unmarshal(raw, &release) == nil && release != nil
	if fetched {
		remote.Markdown = textclip.Bytes(release.Body, updater.MaxReleaseNotesBytes)
		if strings.HasPrefix(release.HTMLURL, "https://") {
			remote.NotesURL = release.HTMLURL
		}
		remote.Published = release.PublishedAt
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// The offer or installed build may have changed while fetching the notes.
	local = m.notesMetadataLocked(key)
	if local.Version == "" {
		return Notes{}, ErrNotesNotFound
	}
	if fetched {
		if m.notes == nil {
			m.notes = make(map[string]Notes)
		}
		m.notes[key] = remote
	}
	return local.withRemote(remote), nil
}
