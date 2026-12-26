package stremio

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// DefaultCinemetaURL is the default Cinemeta base URL used for special-episode
// numbering lookups.
const DefaultCinemetaURL = "https://v3-cinemeta.strem.io"

// CinemetaURLEnv overrides the Cinemeta base URL for this process.
const CinemetaURLEnv = config.CinemetaURLEnv

// EffectiveCinemetaURL returns the validated ETHER_CINEMETA_URL override, or
// DefaultCinemetaURL when unset or invalid.
func EffectiveCinemetaURL() string {
	return config.EffectiveMetadataBaseURL(CinemetaURLEnv, DefaultCinemetaURL)
}

// SpecialEpisodes translates a catalogue special into the numbering used by
// IMDb stream routes. A missing or ambiguous title must return ok=false.
type SpecialEpisodes interface {
	LookupSpecial(context.Context, core.SearchRequest) (episode int, ok bool)
}

type specialEntry struct {
	until  time.Time
	videos []specialVideo
}

type specialLoad struct {
	done     chan struct{}
	videos   []specialVideo
	canceled bool
}

type specialVideo struct {
	Episode int    `json:"episode"`
	Season  *int   `json:"season"`
	Name    string `json:"name"`
	Title   string `json:"title"`
}

// SpecialMapper owns a small, demand-loaded metadata cache. The composition
// root supplies both the metadata origin and its HTTP transport; constructing
// it performs no network or background work.
type SpecialMapper struct {
	client  *http.Client
	base    string
	mu      sync.Mutex
	entries map[string]specialEntry
	loading map[string]*specialLoad
}

func NewSpecialMapper(client *http.Client, base string) *SpecialMapper {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = EffectiveCinemetaURL()
	}
	return &SpecialMapper{client: client, base: base, entries: map[string]specialEntry{}, loading: map[string]*specialLoad{}}
}

func (m *SpecialMapper) LookupSpecial(ctx context.Context, req core.SearchRequest) (int, bool) {
	id := IMDbID(req.IDs.IMDB)
	if m == nil || m.client == nil || id == "" || strings.TrimSpace(req.EpisodeTitle) == "" {
		return 0, false
	}
	for ctx.Err() == nil {
		m.mu.Lock()
		if entry, cached := m.entries[id]; cached && time.Now().Before(entry.until) {
			m.mu.Unlock()
			return matchSpecialTitle(req, entry.videos)
		}
		// Keep can use a warm mapping but must never start or join the
		// metadata flight. Other stream prefixes can still answer.
		if core.KeepWork(ctx) {
			m.mu.Unlock()
			core.NoteSearchIncomplete(ctx)
			return 0, false
		}
		if load := m.loading[id]; load != nil {
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return 0, false
			case <-load.done:
				// If the fetching caller left, a live waiter can take over.
				if load.canceled {
					continue
				}
				if ctx.Err() != nil {
					return 0, false
				}
				return matchSpecialTitle(req, load.videos)
			}
		}
		load := &specialLoad{done: make(chan struct{})}
		m.loading[id] = load
		m.mu.Unlock()
		return matchSpecialTitle(req, m.load(ctx, id, load))
	}
	return 0, false
}

func (m *SpecialMapper) load(ctx context.Context, id string, load *specialLoad) []specialVideo {
	videos, ok := m.fetch(ctx, id)
	m.mu.Lock()
	if ctx.Err() != nil {
		load.canceled = true
	} else if ok {
		if _, exists := m.entries[id]; !exists && len(m.entries) >= 256 {
			for key := range m.entries {
				delete(m.entries, key)
				break
			}
		}
		load.videos = videos
		m.entries[id] = specialEntry{until: time.Now().Add(24 * time.Hour), videos: videos}
	}
	delete(m.loading, id)
	close(load.done)
	m.mu.Unlock()
	return load.videos
}

func (m *SpecialMapper) fetch(ctx context.Context, id string) ([]specialVideo, bool) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.base+"/meta/series/"+id+".json", nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("User-Agent", userAgent())
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	var answer struct {
		Meta *struct {
			Videos []specialVideo `json:"videos"`
		} `json:"meta"`
	}
	if json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 4<<20)).Decode(&answer) != nil || answer.Meta == nil {
		return nil, false
	}
	videos := []specialVideo{}
	for _, v := range answer.Meta.Videos {
		if v.Season != nil && *v.Season == 0 && v.Episode > 0 {
			v.Name = strings.TrimSpace(v.Name)
			if v.Name == "" {
				v.Name = strings.TrimSpace(v.Title)
			}
			videos = append(videos, v)
		}
	}
	return videos, ctx.Err() == nil
}

// A unique exact title wins. Otherwise require at least half of both titles
// and two shared meaningful words. Numbers remain meaningful: drama 1 and
// drama 3 cannot be mapped by their shared series prefix alone.
func matchSpecialTitle(req core.SearchRequest, videos []specialVideo) (int, bool) {
	shows := append([]string{req.Title, req.OriginalTitle}, req.AlternativeTitles...)
	want := releaseparse.SpecialTitleWords(req.EpisodeTitle, shows...)
	meaningful := false
	for w := range want {
		if _, err := strconv.Atoi(w); err != nil {
			meaningful = true
		}
	}
	if !meaningful {
		return 0, false
	}
	best, number, tied := 0.0, 0, false
	for _, v := range videos {
		got := releaseparse.SpecialTitleWords(v.Name, shows...)
		shared := 0
		for word := range want {
			if got[word] {
				shared++
			}
		}
		exact := shared == len(want) && shared == len(got)
		if !exact && (shared < 2 || shared*2 < len(want) || shared*2 < len(got)) {
			continue
		}
		if releaseparse.SpecialTitleNumberConflict(want, got) {
			continue
		}
		score := float64(2*shared) / float64(len(want)+len(got))
		if score > best {
			best, number, tied = score, v.Episode, false
		} else if score == best && number != v.Episode {
			tied = true
		}
	}
	return number, number > 0 && !tied
}
