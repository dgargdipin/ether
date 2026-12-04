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

// Notes returns the GitHub release body for the installed or offered Vela
// version. It runs only on an owner's request, caches per version, and is
// bounded by the same notes limit as Ether's own release notes. A failed
// fetch still returns the locally known version and publish date so the
// console can say no notes are available instead of erroring.
func (m *Manager) Notes(ctx context.Context, version string) (Notes, error) {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	if version == "" {
		return Notes{}, ErrNotesNotFound
	}
	m.mu.Lock()
	if n, ok := m.notes[version]; ok {
		m.mu.Unlock()
		return n, nil
	}
	offered := m.release
	m.mu.Unlock()

	installed := m.installedVersion()
	notes := Notes{Version: version}
	switch {
	case version == installed:
		var stored Release
		if raw, err := os.ReadFile(filepath.Join(m.live(), ".ether-release.json")); err == nil &&
			json.Unmarshal(raw, &stored) == nil && stored.Version == version {
			notes.Published = stored.PublishedAt
		}
	case offered != nil && version == offered.Version:
		notes.Published = offered.PublishedAt
	default:
		return Notes{}, ErrNotesNotFound
	}

	url := githubNotesURL(version)
	if m.notesURL != nil {
		url = m.notesURL(version)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := readSource(ctx, m.client, url, false, maxNotesResponse)
	if err == nil {
		var release struct {
			Body        string    `json:"body"`
			HTMLURL     string    `json:"html_url"`
			PublishedAt time.Time `json:"published_at"`
		}
		if json.Unmarshal(raw, &release) == nil && utf8.ValidString(release.Body) {
			markdown := release.Body
			if len(markdown) > updater.MaxReleaseNotesBytes {
				markdown = markdown[:updater.MaxReleaseNotesBytes]
				for !utf8.ValidString(markdown) {
					markdown = markdown[:len(markdown)-1]
				}
			}
			notes.Markdown = markdown
			if strings.HasPrefix(release.HTMLURL, "https://") {
				notes.NotesURL = release.HTMLURL
			}
			if !release.PublishedAt.IsZero() {
				notes.Published = release.PublishedAt
			}
		}
	}
	if notes.NotesURL == "" {
		notes.NotesURL = fmt.Sprintf("https://github.com/braedonsaunders/vela/releases/tag/v%s", version)
	}
	m.mu.Lock()
	if m.notes == nil {
		m.notes = map[string]Notes{}
	}
	m.notes[version] = notes
	m.mu.Unlock()
	return notes, nil
}
