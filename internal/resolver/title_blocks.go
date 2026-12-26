package resolver

import (
	"context"
	"maps"
	"net/http"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("resolver", 16, `CREATE TABLE resolver_title_blocks (
		rating_key INTEGER NOT NULL, release_id TEXT NOT NULL, name TEXT NOT NULL,
		PRIMARY KEY (rating_key, release_id)
	);`)
}

func (s *Service) titleReleaseBlocked(key core.RatingKey, id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.titleBlocks[key][id]
	return ok
}

func (s *Service) loadTitleBlocks(ctx context.Context) {
	rows, err := s.db.QueryContext(ctx, `SELECT rating_key,release_id,name FROM resolver_title_blocks`)
	if err != nil {
		return
	}
	defer rows.Close()
	blocks := make(map[core.RatingKey]map[string]string)
	for rows.Next() {
		var key core.RatingKey
		var id, name string
		if rows.Scan(&key, &id, &name) != nil {
			return
		}
		if blocks[key] == nil {
			blocks[key] = make(map[string]string)
		}
		blocks[key][id] = name
	}
	if rows.Err() == nil {
		s.mu.Lock()
		s.titleBlocks = blocks
		s.mu.Unlock()
	}
}

func (s *Service) setTitleBlock(ctx context.Context, title *core.Title, id, name string, blocked bool, switchNodes []string) error {
	key := title.Key
	if s.db != nil {
		var err error
		if blocked {
			err = s.persistTitleBlock(ctx, key, id, name, switchNodes)
		} else {
			_, err = s.db.ExecContext(ctx, `DELETE FROM resolver_title_blocks WHERE rating_key=? AND release_id=?`, int64(key), id)
		}
		if err != nil {
			return err
		}
	}
	s.mu.Lock()
	if blocked {
		if s.titleBlocks == nil {
			s.titleBlocks = make(map[core.RatingKey]map[string]string)
		}
		if s.titleBlocks[key] == nil {
			s.titleBlocks[key] = make(map[string]string)
		}
		s.titleBlocks[key][id] = name
	} else {
		delete(s.titleBlocks[key], id)
		if len(s.titleBlocks[key]) == 0 {
			delete(s.titleBlocks, key)
		}
	}
	s.mu.Unlock()
	s.notify("title-blocks")
	return s.Forget(ctx, title)
}

func (s *Service) addTitleBlocks(key core.RatingKey, releases []ConsoleRelease) []ConsoleRelease {
	s.mu.RLock()
	blocks := maps.Clone(s.titleBlocks[key])
	s.mu.RUnlock()
	for idx := range releases {
		if _, ok := blocks[releases[idx].Release.ID]; ok {
			releases[idx].TitleBlocked = true
			delete(blocks, releases[idx].Release.ID)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(blocks)) {
		releases = append(releases, ConsoleRelease{
			Release: core.Release{ID: id, Name: blocks[id]}, Rejected: true, TitleBlocked: true,
		})
	}
	return releases
}

func (h *consoleAPI) titleBlock(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ReleaseID string `json:"releaseId"`
		Name      string `json:"name"`
		Blocked   bool   `json:"blocked"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if in.ReleaseID == "" || len(in.ReleaseID) > 200 || len(in.Name) > 500 {
		consoleError(w, http.StatusBadRequest, "invalid", "Invalid release")
		return
	}
	key, ok := parseKey(w, r.PathValue("key"), true)
	if !ok {
		return
	}
	title, ok := h.title(w, r.Context(), key)
	if !ok {
		return
	}
	var switchNodes []string
	if in.Blocked && h.deps.TitleBlockSwitchNodes != nil {
		var err error
		switchNodes, err = h.deps.TitleBlockSwitchNodes(r.Context())
		if err != nil {
			h.fail(w, err)
			return
		}
	}
	if err := h.s.setTitleBlock(r.Context(), title, in.ReleaseID, in.Name, in.Blocked, switchNodes); err != nil {
		h.fail(w, err)
		return
	}
	h.invalidate(key)
	if len(switchNodes) > 0 && h.deps.WakeTitleBlockSwitches != nil {
		h.deps.WakeTitleBlockSwitches()
	}
	w.WriteHeader(http.StatusNoContent)
}
