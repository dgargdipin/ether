package watchlist

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

type plexWatchlistItem struct {
	// Declare both keys so a lowercase guid never decodes into the external IDs.
	PlexGUID  string `json:"guid"`
	RatingKey string `json:"ratingKey"`
	Key       string `json:"key"`
	Type      string `json:"type"`
	Guid      []struct {
		ID string `json:"id"`
	} `json:"Guid"`
}

type plexWatchlistPage struct {
	Size      *int                `json:"size"`
	TotalSize *int                `json:"totalSize"`
	Metadata  []plexWatchlistItem `json:"Metadata"`
}

func (s *Service) plexWatchlistPage(ctx context.Context, token, path string) (*plexWatchlistPage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.o.PlexBaseURL, "/")+path, nil)
	if err != nil {
		return nil, errors.New("Plex watchlist URL invalid")
	}
	req.Header.Set("X-Plex-Token", token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Product", "Ether")
	if s.o.ClientIdentifier != "" {
		req.Header.Set("X-Plex-Client-Identifier", s.o.ClientIdentifier)
	}
	resp, err := s.o.Client.Do(req)
	if err != nil {
		return nil, errors.New("Plex watchlist request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && strings.HasPrefix(path, "/library/metadata/") {
		return nil, core.ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Plex watchlist: HTTP %d (viewer account authorization may be required)", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if err != nil || len(data) > 4<<20 {
		return nil, errors.New("Plex watchlist response unreadable or too large")
	}
	var envelope struct {
		MediaContainer *plexWatchlistPage `json:"MediaContainer"`
	}
	if json.Unmarshal(data, &envelope) != nil || envelope.MediaContainer == nil {
		return nil, errors.New("Plex watchlist response invalid")
	}
	return envelope.MediaContainer, nil
}

// plex uses only an account token supplied by the authenticated token source.
// A server share token is not an account token and a friend has no implicit grant.
func (s *Service) plex(ctx context.Context, token string) (core.WatchlistSnapshot, error) {
	const pageSize, maxItems = 100, 2000
	var snapshot core.WatchlistSnapshot
	expected := -1
	seen := map[string]bool{}
	for snapshot.Observed < maxItems {
		start := snapshot.Observed
		limit := min(pageSize, maxItems-start)
		page, err := s.plexWatchlistPage(ctx, token, "/library/sections/watchlist/all?includeGuids=1&X-Plex-Container-Start="+strconv.Itoa(start)+"&X-Plex-Container-Size="+strconv.Itoa(limit))
		if err != nil {
			return snapshot, err
		}
		n := len(page.Metadata)
		snapshot.Observed += n
		if n > limit || (page.Size != nil && *page.Size != n) ||
			(page.Metadata == nil && page.Size == nil && page.TotalSize == nil) {
			return snapshot, errors.New("Plex watchlist page size is invalid")
		}
		if page.TotalSize != nil {
			if *page.TotalSize < 0 || (expected >= 0 && expected != *page.TotalSize) {
				return snapshot, errors.New("Plex watchlist total changed")
			}
			expected = *page.TotalSize
		}
		if expected >= 0 && (snapshot.Observed > expected || (n == 0 && start < expected)) {
			return snapshot, errors.New("Plex watchlist did not match its reported total")
		}
		for _, item := range page.Metadata {
			identity := item.snapshotIdentity()
			if identity == "" || seen[identity] {
				return snapshot, errors.New("Plex watchlist item identity is missing or repeated")
			}
			seen[identity] = true
			title, err := s.resolvePlexWatchlistItem(ctx, token, item)
			if err != nil {
				return snapshot, fmt.Errorf("Plex watchlist metadata: %w", err)
			}
			if title != nil {
				snapshot.Titles = append(snapshot.Titles, *title)
			}
		}
		if snapshot.Observed == expected || (expected < 0 && n < limit) {
			snapshot.Complete = true
			return snapshot, nil
		}
	}
	snapshot.Capped = true
	return snapshot, nil
}

func (item plexWatchlistItem) metadataKey() string {
	if key, ok := strings.CutPrefix(item.PlexGUID, "plex://"+item.Type+"/"); ok {
		return key
	}
	if item.RatingKey != "" {
		return item.RatingKey
	}
	path, _ := strings.CutPrefix(item.Key, "/library/metadata/")
	return strings.TrimSuffix(path, "/children")
}

func (item plexWatchlistItem) snapshotIdentity() string {
	if key := item.metadataKey(); key != "" {
		return item.Type + "/plex/" + key
	}
	if item.PlexGUID != "" {
		return item.PlexGUID
	}
	var identity string
	for _, guid := range item.Guid {
		if guid.ID != "" && (identity == "" || guid.ID < identity) {
			identity = guid.ID
		}
	}
	if identity != "" {
		return item.Type + "/" + identity
	}
	return ""
}

// Discover can omit external IDs from the list even with includeGuids set.
// Request only the missing metadata, with the same viewer's credentials.
func (s *Service) resolvePlexWatchlistItem(ctx context.Context, token string, item plexWatchlistItem) (*core.Title, error) {
	kind := core.MediaType(item.Type)
	if kind != core.TypeMovie && kind != core.TypeShow {
		return nil, nil
	}
	title, err := s.resolvePlexWatchlistGUIDs(ctx, kind, item)
	if title != nil || err != nil {
		return title, err
	}
	key := item.metadataKey()
	if len(key) != 24 {
		return nil, nil
	}
	if _, err := hex.DecodeString(key); err != nil {
		return nil, nil
	}
	page, err := s.plexWatchlistPage(ctx, token, "/library/metadata/"+key+"?includeGuids=1")
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(page.Metadata) != 1 || page.Metadata[0].Type != item.Type {
		return nil, nil
	}
	return s.resolvePlexWatchlistGUIDs(ctx, kind, page.Metadata[0])
}

func (s *Service) resolvePlexWatchlistGUIDs(ctx context.Context, kind core.MediaType, item plexWatchlistItem) (*core.Title, error) {
	for _, guid := range item.Guid {
		source, id, ok := strings.Cut(guid.ID, "://")
		if !ok || id == "" {
			continue
		}
		var title *core.Title
		var err error
		switch source {
		case "tmdb":
			tmdbID, parseErr := strconv.ParseInt(id, 10, 64)
			if parseErr != nil || tmdbID <= 0 {
				continue
			}
			key := core.MovieKey(tmdbID)
			if kind == core.TypeShow {
				key = core.ShowKey(tmdbID)
			}
			title, err = s.o.Catalog.Get(ctx, key)
		case "imdb", "tvdb":
			if source == "tvdb" {
				if tvdbID, parseErr := strconv.ParseInt(id, 10, 64); parseErr != nil || tvdbID <= 0 {
					continue
				}
			}
			if catalog, ok := s.o.Catalog.(typedExternalCatalog); ok {
				title, err = catalog.ByExternalIDForType(ctx, source, id, kind)
			}
			if title == nil && (err == nil || errors.Is(err, core.ErrNotFound)) {
				title, err = s.o.Catalog.ByExternalID(ctx, source, id)
			}
		}
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
		if err == nil && title != nil && title.Type == kind {
			return title, nil
		}
	}
	return nil, nil
}
