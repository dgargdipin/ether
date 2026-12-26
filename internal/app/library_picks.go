package app

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func (a *App) addLibraryPicks(ctx context.Context, lib core.Library, keys []core.RatingKey) error {
	if !lib.AcceptsPickedTitles() || len(keys) == 0 || len(keys) > 100 {
		return core.ErrUnsupported
	}
	resolved := make([]core.RatingKey, 0, len(keys))
	for _, key := range keys {
		if !key.IsTitleKey() ||
			lib.MediaType == core.TypeMovie && key.Kind() != core.KindMovie ||
			lib.MediaType == core.TypeShow && key.Kind() != core.KindShow {
			return core.ErrUnsupported
		}
		// Search may have returned only a provider summary. Resolve it before
		// recording membership so the library's local browse can read the title.
		title, err := a.catalog.Get(ctx, key)
		if errors.Is(err, core.ErrNotFound) {
			// An unreleased title can be picked now and appear when eligible.
			title, err = a.catalog.StoredTitle(ctx, key)
		}
		if err != nil {
			return err
		}
		if title == nil || title.Adult || title.Type != lib.MediaType || (title.IDs.TMDB <= 0 && title.Key.TMDB() <= 0) {
			return core.ErrNotFound
		}
		resolved = append(resolved, title.Key)
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if lib.Source == core.LibraryCollection {
		if a.collections == nil {
			return core.ErrNotAvailable
		}
		id, err := collections.AddExplicitTitles(ctx, tx, strconv.FormatInt(lib.CollectionID, 10), resolved)
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		a.collections.TitleMatchesChanged([]int64{id})
		a.background.Start(func(work context.Context) {
			work, cancel := context.WithTimeout(work, 2*time.Minute)
			defer cancel()
			if _, err := a.collections.Rebuild(work, strconv.FormatInt(id, 10)); err != nil {
				a.log.DebugContext(work, "library pick: collection rebuild", "collection", id, "error", err)
				return
			}
			a.catalog.CatalogueSourcesChanged()
		})
		return nil
	}
	for _, key := range resolved {
		if _, err := tx.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key)
			VALUES(?,?) ON CONFLICT DO NOTHING`, core.ManualMembershipSource(lib.ID), int64(key)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	a.catalog.CatalogueSourcesChanged()
	return nil
}

func (a *App) removeLibraryPick(ctx context.Context, lib core.Library, key core.RatingKey) error {
	if !lib.AcceptsPickedTitles() || !key.IsTitleKey() {
		return core.ErrUnsupported
	}
	if lib.Source == core.LibraryCollection {
		if a.collections == nil {
			return core.ErrNotAvailable
		}
		if _, err := a.collections.EditMembers(ctx, strconv.FormatInt(lib.CollectionID, 10), nil, []core.RatingKey{key}, nil); err != nil {
			return err
		}
		a.catalog.CatalogueSourcesChanged()
		return nil
	}
	if _, err := a.db.ExecContext(ctx, `DELETE FROM libraries_catalogue_members WHERE source_id=? AND key=?`,
		core.ManualMembershipSource(lib.ID), int64(key)); err != nil {
		return err
	}
	a.catalog.CatalogueSourcesChanged()
	return nil
}

func (a *App) libraryTitleMembership(ctx context.Context, lib core.Library, keys []core.RatingKey) (map[string]bool, error) {
	out := make(map[string]bool, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	if lib.Source == core.LibraryCollection {
		if lib.CollectionID <= 0 {
			return out, nil
		}
		members, err := collections.SharedMembership(ctx, a.db, lib.CollectionID, keys)
		if err != nil {
			return nil, err
		}
		for _, key := range members {
			out[key.String()] = true
		}
		// Include explicit hand-picked keys that may not have finished rebuilding yet,
		// while respecting manual exclusions.
		if a.collections != nil {
			if spec, err := a.collections.GetSpec(ctx, strconv.FormatInt(lib.CollectionID, 10)); err == nil && spec != nil {
				excluded := make(map[string]bool, len(spec.ExcludeKeys))
				for _, raw := range spec.ExcludeKeys {
					if k, err := core.ParseRatingKey(raw); err == nil {
						excluded[k.String()] = true
						delete(out, k.String())
					}
				}
				wanted := make(map[string]bool, len(keys))
				for _, k := range keys {
					wanted[k.String()] = true
				}
				for _, src := range spec.Sources {
					if src.Kind != "titles" {
						continue
					}
					for _, raw := range src.Keys {
						if k, err := core.ParseRatingKey(raw); err == nil {
							ks := k.String()
							if wanted[ks] && !excluded[ks] {
								out[ks] = true
							}
						}
					}
				}
			}
		}
		return out, nil
	}
	if len(lib.Sources) == 0 {
		return out, nil
	}
	sources := make([]string, 0, len(lib.Sources))
	for _, id := range lib.Sources {
		if id == "tmdb-movies" || id == "tmdb-tv" {
			for _, k := range keys {
				out[k.String()] = true
			}
			return out, nil
		}
		if id == string(core.MetadataManual) {
			id = core.ManualMembershipSource(lib.ID)
		}
		sources = append(sources, core.CatalogueSourceStorageKey(id))
	}
	args := make([]any, 0, len(sources)+len(keys))
	for _, s := range sources {
		args = append(args, s)
	}
	for _, k := range keys {
		args = append(args, int64(k))
	}
	rows, err := a.db.QueryContext(ctx,
		`SELECT DISTINCT key FROM libraries_catalogue_members WHERE source_id IN (`+store.Placeholders(len(sources))+`) AND key IN (`+store.Placeholders(len(keys))+`)`,
		args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out[core.RatingKey(k).String()] = true
	}
	return out, rows.Err()
}

func (c *librariesConsole) pickableLibraryCount(ctx context.Context, lib core.Library) *int {
	if c.app.catalog != nil {
		scope := libraryScopeFilter(lib, core.Filter{})
		if n, pending, err := c.app.catalog.ConsoleCount(ctx, scope); err == nil && !pending {
			v := n
			return &v
		}
	}
	switch lib.Source {
	case core.LibraryCollection:
		if lib.CollectionID <= 0 {
			return nil
		}
		if n, err := collections.SharedMemberCount(ctx, c.app.db, lib.CollectionID); err == nil {
			return &n
		}
	case core.LibraryCatalog:
		if len(lib.Sources) == 1 && lib.Sources[0] == string(core.MetadataManual) {
			var n int
			if err := c.app.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM libraries_catalogue_members WHERE source_id=?`, core.ManualMembershipSource(lib.ID)).Scan(&n); err == nil {
				return &n
			}
		}
	}
	return nil
}

func (c *librariesConsole) handleAddLibraryTitle(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	key, err := core.ParseRatingKey(r.PathValue("key"))
	if err != nil {
		libError(w, http.StatusBadRequest, "Invalid title")
		return
	}
	if err := c.app.addLibraryPicks(r.Context(), lib, []core.RatingKey{key}); err != nil {
		status := libErrStatus(err)
		if errors.Is(err, core.ErrUnsupported) {
			status = http.StatusBadRequest
		}
		libError(w, status, "Could not add the title to this library")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *librariesConsole) handleRemoveLibraryTitle(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	key, err := core.ParseRatingKey(r.PathValue("key"))
	if err != nil {
		libError(w, http.StatusBadRequest, "Invalid title")
		return
	}
	if err := c.app.removeLibraryPick(r.Context(), lib, key); err != nil {
		status := libErrStatus(err)
		if errors.Is(err, core.ErrUnsupported) {
			status = http.StatusBadRequest
		}
		libError(w, status, "Could not remove the title from this library")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *librariesConsole) handleLibraryTitlesMembership(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	var body struct {
		Keys []string `json:"keys"`
	}
	if !decodeLibBody(w, r, &body) {
		return
	}
	if len(body.Keys) > 100 {
		libError(w, http.StatusBadRequest, "Check at most 100 titles at once")
		return
	}
	keys := make([]core.RatingKey, 0, len(body.Keys))
	for _, raw := range body.Keys {
		key, err := core.ParseRatingKey(raw)
		if err != nil || !key.IsTitleKey() {
			continue
		}
		keys = append(keys, key)
	}
	out, err := c.app.libraryTitleMembership(r.Context(), lib, keys)
	if err != nil {
		libError(w, libErrStatus(err), "Could not check library membership")
		return
	}
	libJSON(w, http.StatusOK, out)
}

func (s *surfaceExperience) PickableLibraries(ctx context.Context, viewer *core.Viewer) ([]frontend.View, error) {
	if !mayPickLibraryTitles(viewer) || s.pluginLibs == nil {
		return nil, nil
	}
	libs, err := s.pluginLibs.Libraries(ctx)
	if err != nil {
		return nil, err
	}
	var views []frontend.View
	for _, lib := range libs {
		if _, _, published := presentLibraryForProtocol(lib.Present, s.protocol, lib.MediaType); published &&
			lib.AcceptsPickedTitles() && !lib.Hidden && viewer.AllowsLibrary(lib.ID) {
			views = append(views, frontend.View{LibraryID: lib.ID, Name: lib.Name, Type: lib.MediaType})
		}
	}
	return views, nil
}

func mayPickLibraryTitles(viewer *core.Viewer) bool {
	return viewer != nil && viewer.IsOwner && !viewer.Delegated
}

func (s *surfaceExperience) AddLibraryTitles(ctx context.Context, viewer *core.Viewer, dev core.Device, id core.LibraryID, keys []core.RatingKey) error {
	if len(keys) == 0 || len(keys) > 100 {
		return core.ErrUnsupported
	}
	if !mayPickLibraryTitles(viewer) || s.pickLibraryTitles == nil || s.pluginLibs == nil || !viewer.AllowsLibrary(id) {
		return core.ErrUnauthorized
	}
	lib, err := s.pluginLibs.Library(ctx, id)
	if err != nil || lib.Hidden || !lib.AcceptsPickedTitles() {
		return core.ErrNotFound
	}
	if _, _, published := presentLibraryForProtocol(lib.Present, s.protocol, lib.MediaType); !published {
		return core.ErrNotFound
	}
	for _, key := range keys {
		if _, err := s.Item(ctx, frontend.ItemRequest{Viewer: viewer, Device: dev, Key: key}); err != nil {
			return err
		}
	}
	return s.pickLibraryTitles(ctx, lib, keys)
}
