package experience

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const playlistTitleBatchSize = 400

// PlaylistsAvailable reports whether viewer playlists are backed by storage.
func (s *Service) PlaylistsAvailable() bool {
	return s != nil && s.d.Playlists != nil
}

// Playlists lists the viewer's own playlists. Membership is the titles this
// viewer is allowed to see.
func (s *Service) Playlists(ctx context.Context, viewer *core.Viewer, q frontend.PageQuery) (frontend.PlaylistPage, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.PlaylistPage{}, err
	}
	if s.d.Playlists == nil {
		return frontend.PlaylistPage{}, nil
	}
	headers, paged := s.d.Playlists.(frontend.PlaylistHeaderLister)
	var lists []core.Playlist
	if paged {
		lists, err = headers.ListHeaders(ctx, v.ID)
	} else {
		lists, err = s.d.Playlists.List(ctx, v.ID)
	}
	if err != nil {
		return frontend.PlaylistPage{}, err
	}
	term := strings.ToLower(strings.TrimSpace(q.Query))
	owned := make([]core.Playlist, 0, len(lists))
	for _, playlist := range lists {
		if playlist.UserID != v.ID || playlist.Key == 0 {
			continue
		}
		if (!q.StoredPlaylistsOnly || playlist.SmartURI == "") && strings.Contains(strings.ToLower(playlist.Title), term) {
			owned = append(owned, playlist)
		}
	}
	switch q.Sort.Sort {
	case core.SortTitle, core.SortAdded, core.SortUpdated:
		slices.SortStableFunc(owned, func(a, b core.Playlist) int {
			order := 0
			switch q.Sort.Sort {
			case core.SortTitle:
				name := func(pl core.Playlist) string {
					if pl.TitleSort != "" {
						return strings.ToLower(pl.TitleSort)
					}
					return strings.ToLower(pl.Title)
				}
				order = cmp.Compare(name(a), name(b))
			case core.SortAdded:
				order = a.AddedAt.Compare(b.AddedAt)
			case core.SortUpdated:
				order = a.UpdatedAt.Compare(b.UpdatedAt)
			}
			if q.Sort.Desc {
				return -order
			}
			return order
		})
	}
	// Hash the ordered headers before loading the current page's membership.
	digest := sha256.New()
	encoder := json.NewEncoder(digest)
	for _, pl := range owned {
		if err := encoder.Encode(pl); err != nil {
			return frontend.PlaylistPage{}, err
		}
	}
	start, end := playlistPage(len(owned), q.Offset, q.Limit)
	page := owned[start:end]
	if loader, ok := s.d.Playlists.(frontend.PlaylistMemberLoader); paged && ok {
		page, err = loader.LoadPlaylistMembers(ctx, v.ID, page)
		if err != nil {
			return frontend.PlaylistPage{}, err
		}
	} else if paged {
		for i, pl := range page {
			full, err := s.ownedPlaylist(ctx, v, pl.Key)
			if err != nil {
				return frontend.PlaylistPage{}, err
			}
			page[i] = *full
		}
	}
	var allKeys []core.RatingKey
	for _, playlist := range page {
		allKeys = append(allKeys, playlist.Items...)
	}
	visibleMap, err := s.loadPlaylistTitles(ctx, v, allKeys, true)
	if err != nil {
		return frontend.PlaylistPage{}, err
	}
	out := make([]core.Playlist, 0, end-start)
	for _, playlist := range page {
		entries := visiblePlaylistEntries(&playlist, visibleMap)
		out = append(out, projectPlaylist(&playlist, entries, visibleMap))
	}
	return frontend.PlaylistPage{Items: out, Total: len(owned), Revision: fmt.Sprintf("%x", digest.Sum(nil))}, nil
}

// PlaylistSummary reads the same visible membership as Playlists for one
// viewer-owned playlist, without loading unrelated playlists.
func (s *Service) PlaylistSummary(ctx context.Context, viewer *core.Viewer, key core.RatingKey) (*core.Playlist, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	playlist, err := s.ownedPlaylist(ctx, v, key)
	if err != nil {
		return nil, err
	}
	visible, err := s.loadPlaylistTitles(ctx, v, playlist.Items, true)
	if err != nil {
		return nil, err
	}
	summary := projectPlaylist(playlist, visiblePlaylistEntries(playlist, visible), visible)
	return &summary, nil
}

func audioPlaylist(keys []core.RatingKey, titles map[core.RatingKey]core.Title) bool {
	for _, key := range keys {
		typ := titles[key].MBItemType
		if typ != "Audio" && typ != "AudioBook" {
			return false
		}
	}
	return len(keys) > 0
}

// ViewerPlaylistContents loads one viewer-owned playlist and its visible
// entries with stable entry identifiers in playlist order.
func (s *Service) ViewerPlaylistContents(ctx context.Context, viewer *core.Viewer, key core.RatingKey) (frontend.PlaylistContents, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.PlaylistContents{}, err
	}
	playlist, err := s.ownedPlaylist(ctx, v, key)
	if err != nil {
		return frontend.PlaylistContents{}, err
	}
	if playlist.SmartURI != "" {
		return frontend.PlaylistContents{}, core.ErrNotFound
	}
	return s.playlistContents(ctx, v, playlist)
}

func (s *Service) playlistContents(ctx context.Context, v *core.User, playlist *core.Playlist) (frontend.PlaylistContents, error) {
	visibleMap, err := s.loadVisiblePlaylistTitles(ctx, v, playlist.Items)
	if err != nil {
		return frontend.PlaylistContents{}, err
	}
	entries := visiblePlaylistEntries(playlist, visibleMap)
	return frontend.PlaylistContents{Playlist: projectPlaylist(playlist, entries, visibleMap), Entries: entries}, nil
}

func visiblePlaylistEntries(playlist *core.Playlist, visibleMap map[core.RatingKey]core.Title) []frontend.PlaylistEntry {
	entryIDs := playlistEntryIDs(playlist)
	entries := make([]frontend.PlaylistEntry, 0, len(playlist.Items))
	occurrences := make(map[core.RatingKey]int)
	for idx, itemKey := range playlist.Items {
		title, ok := visibleMap[itemKey]
		if !ok {
			continue
		}
		entry := frontend.PlaylistEntry{EntryID: entryIDs[idx], Title: title, Occurrence: occurrences[itemKey]}
		occurrences[itemKey]++
		if idx < len(playlist.ItemIDs) {
			entry.StorageID = playlist.ItemIDs[idx]
		}
		if idx < len(playlist.ItemAddedAt) {
			entry.AddedAt = playlist.ItemAddedAt[idx]
		}
		entries = append(entries, entry)
	}
	return entries
}

func projectPlaylist(playlist *core.Playlist, entries []frontend.PlaylistEntry, visible map[core.RatingKey]core.Title) core.Playlist {
	header := *playlist
	header.Items = make([]core.RatingKey, len(entries))
	header.ItemIDs = nil
	header.ItemAddedAt = nil
	if len(playlist.ItemAddedAt) > 0 {
		header.ItemAddedAt = make([]time.Time, len(entries))
	}
	for idx, entry := range entries {
		header.Items[idx] = entry.Title.Key
		if header.ItemAddedAt != nil {
			header.ItemAddedAt[idx] = entry.AddedAt
		}
	}
	header.Audio = audioPlaylist(header.Items, visible)
	return header
}

func (s *Service) CreatePlaylist(ctx context.Context, viewer *core.Viewer, name string, items []core.RatingKey) (*core.Playlist, error) {
	if s.d.Playlists == nil {
		return nil, frontend.ErrBadPlaylist
	}
	return s.createPlaylist(ctx, viewer, name, items, 0)
}

// CreateViewerPlaylist expands visible shows and seasons and enforces the
// viewer playlist capacity and supported entry kinds.
func (s *Service) CreateViewerPlaylist(ctx context.Context, viewer *core.Viewer, name string, items []core.RatingKey) (*core.Playlist, error) {
	return s.createPlaylist(ctx, viewer, name, items, frontend.MaxPlaylistEntries)
}

func (s *Service) createPlaylist(ctx context.Context, viewer *core.Viewer, name string, items []core.RatingKey, maxItems int) (*core.Playlist, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	if s.d.Playlists == nil {
		return nil, core.ErrNotAvailable
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 {
		return nil, frontend.ErrBadPlaylist
	}
	expanded, audio, err := s.expandPlaylistKeys(ctx, v, items, maxItems, 0)
	if err != nil {
		return nil, err
	}
	pl, err := s.d.Playlists.Create(ctx, v.ID, name, expanded)
	if err == nil {
		pl.Audio = audio
	}
	return pl, err
}

// RenameViewerPlaylist updates a viewer-owned mutable playlist's name and
// returns the updated playlist with visible item keys.
func (s *Service) RenameViewerPlaylist(ctx context.Context, viewer *core.Viewer, key core.RatingKey, name string) (*core.Playlist, error) {
	return s.EditViewerPlaylist(ctx, viewer, key, &name, nil)
}

var _ frontend.ViewerPlaylistEditor = (*Service)(nil)

// MaxPlaylistSummary bounds a playlist's description.
const MaxPlaylistSummary = 1000

// EditViewerPlaylist changes a viewer-owned mutable playlist's name and/or
// description and returns it with visible item keys.
func (s *Service) EditViewerPlaylist(ctx context.Context, viewer *core.Viewer, key core.RatingKey, name, summary *string) (*core.Playlist, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, playlist, err := s.mutablePlaylist(ctx, viewer, key, true)
	if err != nil {
		return nil, err
	}
	edit := core.PlaylistEdit{}
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" || len(trimmed) > 200 {
			return nil, frontend.ErrBadPlaylist
		}
		edit.Title = &trimmed
	}
	if summary != nil {
		trimmed := strings.TrimSpace(*summary)
		if len(trimmed) > MaxPlaylistSummary {
			return nil, frontend.ErrBadPlaylist
		}
		edit.Summary = &trimmed
	}
	if edit.Title == nil && edit.Summary == nil {
		return nil, frontend.ErrBadPlaylist
	}
	editor, ok := s.d.Playlists.(core.PlaylistEditor)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	updated, err := editor.EditPlaylist(ctx, v.ID, playlist.Key, edit)
	if err != nil {
		return nil, err
	}
	contents, err := s.playlistContents(ctx, v, updated)
	if err != nil {
		return nil, err
	}
	return &contents.Playlist, nil
}

func (s *Service) AddPlaylistItems(ctx context.Context, viewer *core.Viewer, key core.RatingKey, items []core.RatingKey) error {
	_, _, err := s.appendPlaylistItems(ctx, viewer, key, items, 0)
	return err
}

// AddViewerPlaylistEntries enforces the viewer playlist capacity and returns
// the updated visible entry count.
func (s *Service) AddViewerPlaylistEntries(ctx context.Context, viewer *core.Viewer, key core.RatingKey, items []core.RatingKey) (int, error) {
	pl, v, err := s.appendPlaylistItems(ctx, viewer, key, items, frontend.MaxPlaylistEntries)
	if err != nil {
		return 0, err
	}
	visible, err := s.loadVisiblePlaylistTitles(core.WithCatalogViewer(ctx, viewer), v, pl.Items)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, key := range pl.Items {
		if _, ok := visible[key]; ok {
			count++
		}
	}
	return count, nil
}

func (s *Service) appendPlaylistItems(ctx context.Context, viewer *core.Viewer, key core.RatingKey, items []core.RatingKey, maxItems int) (*core.Playlist, *core.User, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, playlist, err := s.mutablePlaylist(ctx, viewer, key, maxItems > 0)
	if err != nil {
		return nil, nil, err
	}
	if len(items) == 0 {
		return nil, nil, frontend.ErrBadPlaylist
	}
	expanded, _, err := s.expandPlaylistKeys(ctx, v, items, maxItems, len(playlist.Items))
	if err != nil {
		return nil, nil, err
	}
	if len(expanded) > 0 {
		playlist, err = s.mutatePlaylist(ctx, v.ID, playlist.Key, core.PlaylistMutation{
			Operation: "add", Items: expanded, MaxItems: maxItems, SkipSnapshot: maxItems == 0,
		})
	}
	return playlist, v, err
}

func (s *Service) RemovePlaylistItem(ctx context.Context, viewer *core.Viewer, key core.RatingKey, index int) error {
	return s.EditPlaylistEntries(ctx, viewer, key, func(entries []frontend.PlaylistEntry) (core.PlaylistMutation, error) {
		if index < 0 || index >= len(entries) {
			return core.PlaylistMutation{}, frontend.ErrBadPlaylist
		}
		return core.PlaylistMutation{Operation: "remove", ItemID: entries[index].StorageID}, nil
	})
}

// EditPlaylistEntries translates visible entries into an identity-addressed
// mutation. No catalog access is needed while holding the playlist write lock.
func (s *Service) EditPlaylistEntries(ctx context.Context, viewer *core.Viewer, key core.RatingKey, resolve func([]frontend.PlaylistEntry) (core.PlaylistMutation, error)) error {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, playlist, err := s.mutablePlaylist(ctx, viewer, key, true)
	if err != nil {
		return err
	}
	contents, err := s.playlistContents(ctx, v, playlist)
	if err != nil {
		return err
	}
	edit, err := resolve(contents.Entries)
	if err != nil || edit.Operation == "" {
		return err
	}
	edit.SkipSnapshot = true
	_, err = s.mutatePlaylist(ctx, v.ID, key, edit)
	return err
}

func (s *Service) mutatePlaylist(ctx context.Context, uid int64, key core.RatingKey, edit core.PlaylistMutation) (*core.Playlist, error) {
	store, ok := s.d.Playlists.(core.PlaylistMutator)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	updated, _, err := store.MutatePlaylist(ctx, uid, key, edit)
	return updated, err
}

func (s *Service) RemoveViewerPlaylistEntry(ctx context.Context, viewer *core.Viewer, key core.RatingKey, entryID string) error {
	return s.EditPlaylistEntries(ctx, viewer, key, func(entries []frontend.PlaylistEntry) (core.PlaylistMutation, error) {
		for _, entry := range entries {
			if entry.EntryID == entryID && entry.StorageID != 0 {
				return core.PlaylistMutation{Operation: "remove", ItemID: entry.StorageID}, nil
			}
		}
		return core.PlaylistMutation{}, core.ErrNotFound
	})
}

func (s *Service) MovePlaylistItem(ctx context.Context, viewer *core.Viewer, key core.RatingKey, from, to int) error {
	return s.EditPlaylistEntries(ctx, viewer, key, func(entries []frontend.PlaylistEntry) (core.PlaylistMutation, error) {
		if from < 0 || to < 0 || from >= len(entries) || to >= len(entries) {
			return core.PlaylistMutation{}, frontend.ErrBadPlaylist
		}
		edit := core.PlaylistMutation{Operation: "move", ItemID: entries[from].StorageID}
		if from > to {
			edit.BeforeID = entries[to].StorageID
		} else {
			edit.AfterID = entries[to].StorageID
		}
		if entries[to].StorageID == 0 {
			return core.PlaylistMutation{}, core.ErrNotFound
		}
		return edit, nil
	})
}

// MoveViewerPlaylistEntry moves an entry to the visible front or after the
// specified visible anchor, preserving the existing no-op cases.
func (s *Service) MoveViewerPlaylistEntry(ctx context.Context, viewer *core.Viewer, key core.RatingKey, entryID, afterEntryID string) error {
	return s.EditPlaylistEntries(ctx, viewer, key, func(entries []frontend.PlaylistEntry) (core.PlaylistMutation, error) {
		from := slices.IndexFunc(entries, func(entry frontend.PlaylistEntry) bool { return entry.EntryID == entryID })
		if from < 0 || entries[from].StorageID == 0 {
			return core.PlaylistMutation{}, core.ErrNotFound
		}
		edit := core.PlaylistMutation{Operation: "move", ItemID: entries[from].StorageID}
		if afterEntryID == "" {
			edit.VisibleFront = make([]int64, len(entries))
			for i, entry := range entries {
				edit.VisibleFront[i] = entry.StorageID
			}
			return edit, nil
		}
		after := slices.IndexFunc(entries, func(entry frontend.PlaylistEntry) bool { return entry.EntryID == afterEntryID })
		if after < 0 || entries[after].StorageID == 0 {
			return core.PlaylistMutation{}, core.ErrNotFound
		}
		edit.AfterID = entries[after].StorageID
		// Preserve hidden entries between two already-adjacent visible entries.
		// Validate both identities even when the requested visible order stands.
		if from == after+1 {
			edit.KeepOrder = true
		}
		return edit, nil
	})
}

func (s *Service) DeletePlaylist(ctx context.Context, viewer *core.Viewer, key core.RatingKey) error {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, playlist, err := s.mutablePlaylist(ctx, viewer, key, true)
	if err != nil {
		return err
	}
	return s.d.Playlists.Delete(ctx, v.ID, playlist.Key)
}

// TitlePlaylists lists every playlist of the viewer together with all entry
// identifiers holding titleKey (empty when absent). Smart playlists are
// included and flagged.
func (s *Service) TitlePlaylists(ctx context.Context, viewer *core.Viewer, titleKey core.RatingKey) ([]frontend.TitlePlaylistMembership, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	if s.d.Playlists == nil {
		return nil, core.ErrNotAvailable
	}
	if !titleKey.IsPluginKey() {
		switch titleKey.Kind() {
		case core.KindCollection, core.KindSmart, core.KindPlaylist:
			return nil, core.ErrNotFound
		}
	}
	target, err := s.item(core.WithNoContainerExpand(ctx), v, titleKey)
	if err != nil {
		return nil, err
	}
	list := s.d.Playlists.List
	container := target.Type == core.TypeShow || target.Type == core.TypeSeason
	if direct, ok := s.d.Playlists.(interface {
		ListTitleMembership(context.Context, int64, core.RatingKey) ([]core.Playlist, error)
	}); ok && !container {
		list = func(ctx context.Context, userID int64) ([]core.Playlist, error) {
			return direct.ListTitleMembership(ctx, userID, titleKey)
		}
	}
	lists, err := list(ctx, v.ID)
	if err != nil {
		return nil, err
	}
	// Match only entries in the viewer's playlists. A series' total number of
	// descendants has no bearing on the membership lookup.
	members := map[core.RatingKey]bool{titleKey: true}
	if container {
		plugin := titleKey.IsPluginKey()
		var candidates []core.RatingKey
		seen := make(map[core.RatingKey]bool)
		for _, pl := range lists {
			if pl.UserID != v.ID || pl.Key == 0 || pl.SmartURI != "" {
				continue
			}
			for _, key := range pl.Items {
				if key != titleKey && key.IsPluginKey() == plugin && (plugin || key.Kind() == core.KindEpisode) && !seen[key] {
					seen[key] = true
					candidates = append(candidates, key)
				}
			}
		}
		titles, err := s.loadPlaylistTitles(ctx, v, candidates, true)
		if err != nil {
			return nil, err
		}
		for key, title := range titles {
			if playlistDescendant(title, target) {
				members[key] = true
			}
		}
	}
	out := make([]frontend.TitlePlaylistMembership, 0, len(lists))
	for _, pl := range lists {
		if pl.UserID != v.ID || pl.Key == 0 || pl.SmartURI != "" {
			continue
		}
		entryIDs := playlistEntryIDs(&pl)
		matched := []string{}
		for idx, itemKey := range pl.Items {
			if members[itemKey] {
				matched = append(matched, entryIDs[idx])
			}
		}
		pl.Items = nil
		pl.ItemIDs = nil
		pl.ItemAddedAt = nil
		out = append(out, frontend.TitlePlaylistMembership{
			Playlist: pl,
			EntryIDs: matched,
		})
	}
	return out, nil
}

func playlistDescendant(title core.Title, target *core.Title) bool {
	if target.Key.IsPluginKey() {
		if title.ParentKey == target.Key || title.ShowKey == target.Key {
			return true
		}
		for _, p := range title.MediaParents {
			if p.Key == target.Key {
				return true
			}
		}
		return false
	}
	if target.Type == core.TypeShow {
		if title.ShowKey != 0 {
			return title.ShowKey == target.Key
		}
		return !title.Key.Allocated() && core.ShowKey(title.Key.TMDB()) == target.Key
	}
	if title.ParentKey != 0 {
		return title.ParentKey == target.Key
	}
	if title.ShowKey != 0 {
		return title.ShowKey == target.ShowKey && title.Season == target.Season
	}
	return !title.Key.Allocated() && core.SeasonKey(title.Key.TMDB(), title.Key.Season()) == target.Key
}

func (s *Service) mutablePlaylist(ctx context.Context, viewer *core.Viewer, key core.RatingKey, withMembers bool) (*core.User, *core.Playlist, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, nil, err
	}
	playlist, err := s.readOwnedPlaylist(ctx, v, key, withMembers)
	if err != nil {
		return nil, nil, err
	}
	if s.playlistProtected(ctx, v, playlist) {
		return nil, nil, frontend.ErrPlaylistReadOnly
	}
	return v, playlist, nil
}

func (s *Service) ownedPlaylist(ctx context.Context, v *core.User, key core.RatingKey) (*core.Playlist, error) {
	return s.readOwnedPlaylist(ctx, v, key, true)
}

func (s *Service) readOwnedPlaylist(ctx context.Context, v *core.User, key core.RatingKey, withMembers bool) (*core.Playlist, error) {
	if s.d.Playlists == nil || key.Kind() != core.KindPlaylist {
		return nil, core.ErrNotFound
	}
	load := s.d.Playlists.Get
	if reader, ok := s.d.Playlists.(frontend.PlaylistHeaderReader); ok && !withMembers {
		load = reader.GetHeader
	}
	playlist, err := load(ctx, v.ID, key)
	if err != nil {
		return nil, err
	}
	if playlist == nil || playlist.UserID != v.ID || playlist.Key != key {
		return nil, core.ErrNotFound
	}
	return playlist, nil
}

func (s *Service) playlistProtected(ctx context.Context, v *core.User, playlist *core.Playlist) bool {
	if playlist == nil || playlist.Smart {
		return true
	}
	marked, ok := s.d.Playlists.(core.MarkedPlaylists)
	if !ok {
		return false
	}
	favorite, err := marked.MarkedPlaylist(ctx, v.ID, "favorites")
	return err == nil && favorite != nil && favorite.Key == playlist.Key
}

func (s *Service) expandPlaylistKeys(ctx context.Context, v *core.User, keys []core.RatingKey, maxItems, existing int) ([]core.RatingKey, bool, error) {
	maxEntries := math.MaxInt - 1
	if maxItems > 0 {
		maxEntries = max(0, maxItems-existing)
	}
	if maxItems > 0 && len(keys) > frontend.PlaylistChildScanLimit {
		return nil, false, frontend.ErrPlaylistTooLarge
	}
	scanLeft := frontend.PlaylistChildScanLimit
	pubCache := make(map[core.LibraryID]bool)
	hiddenCopies := sync.OnceValue(func() map[core.RatingKey]bool { return s.hiddenCopyKeys(ctx, v) })
	expanded := make([]core.RatingKey, 0, len(keys))
	allAudio := true
	appendTitle := func(title core.Title) error {
		if len(expanded) >= maxEntries {
			return frontend.ErrPlaylistTooLarge
		}
		expanded = append(expanded, title.Key)
		allAudio = allAudio && (title.MBItemType == "Audio" || title.MBItemType == "AudioBook")
		return nil
	}
	for _, key := range keys {
		if key == 0 {
			return nil, false, frontend.ErrPlaylistUnsupportedKind
		}
		if key.IsPluginKey() {
			noExpandCtx := core.WithNoContainerExpand(ctx)
			piv, err := s.pluginItem(noExpandCtx, v, key)
			if err != nil {
				if maxItems == 0 {
					return nil, false, core.ErrNotFound
				}
				return nil, false, err
			}
			if maxItems > 0 {
				if scanLeft == 0 || len(expanded) >= maxEntries {
					return nil, false, frontend.ErrPlaylistTooLarge
				}
				scanLeft--
			}
			container := piv.Title.Type == core.TypeShow || piv.Title.Type == core.TypeSeason
			if piv.Playable || (!container && maxItems == 0) {
				if err := appendTitle(piv.Title); err != nil {
					return nil, false, err
				}
				continue
			}
			if !container {
				return nil, false, frontend.ErrPlaylistUnsupportedKind
			}
			reader, ok := s.d.PluginLibraries.(PluginPlaylistChildrenLibraries)
			if !ok {
				return nil, false, core.ErrNotAvailable
			}
			scanned, err := reader.VisitPlaylistChildren(noExpandCtx, piv.Title.Key, piv.Title.Type == core.TypeShow, scanLeft, maxEntries-len(expanded),
				func(children []PluginItemView) (int, error) {
					hidden := hiddenCopies()
					for _, child := range children {
						key := child.Title.Key
						if child.Playable && !hidden[key] && s.pluginItemAllowedCached(ctx, v, child, pubCache) {
							if err := appendTitle(child.Title); err != nil {
								return 0, err
							}
						}
					}
					return maxEntries - len(expanded), nil
				})
			if err != nil {
				return nil, false, err
			}
			scanLeft -= scanned
			continue
		}
		switch key.Kind() {
		case core.KindShow:
			expansionCtx := core.WithCompleteEpisodeList(core.WithColdDetail(ctx, key), key)
			if _, err := s.item(expansionCtx, v, key); err != nil {
				return nil, false, err
			}
			var eps []core.Title
			if s.d.Grandchildren != nil {
				var err error
				eps, err = s.d.Grandchildren(expansionCtx, v, key)
				if err != nil {
					return nil, false, err
				}
			} else if s.d.Children != nil {
				seasons, err := s.d.Children(ctx, v, key)
				if err != nil {
					return nil, false, err
				}
				for _, season := range seasons {
					children, err := s.d.Children(ctx, v, season.Key)
					if err != nil {
						return nil, false, err
					}
					eps = append(eps, children...)
				}
			}
			allowed, err := s.allowTitles(ctx, v, eps)
			if err != nil {
				return nil, false, err
			}
			for _, ep := range allowed {
				if err := appendTitle(ep); err != nil {
					return nil, false, err
				}
			}
		case core.KindSeason:
			if _, err := s.item(ctx, v, key); err != nil {
				return nil, false, err
			}
			if s.d.Children == nil {
				continue
			}
			eps, err := s.d.Children(ctx, v, key)
			if err != nil {
				return nil, false, err
			}
			allowed, err := s.allowTitles(ctx, v, eps)
			if err != nil {
				return nil, false, err
			}
			for _, ep := range allowed {
				if err := appendTitle(ep); err != nil {
					return nil, false, err
				}
			}
		default:
			if maxItems > 0 && key.Kind() != core.KindMovie && key.Kind() != core.KindEpisode {
				return nil, false, frontend.ErrPlaylistUnsupportedKind
			}
			title, err := s.item(ctx, v, key)
			if err != nil {
				return nil, false, err
			}
			if err := appendTitle(*title); err != nil {
				return nil, false, err
			}
		}
	}
	return expanded, len(expanded) > 0 && allAudio, nil
}

// loadVisiblePlaylistTitles hydrates and policy-filters all unique keys in
// bounded batches without per-entry queries.
func (s *Service) loadVisiblePlaylistTitles(ctx context.Context, v *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	return s.loadPlaylistTitles(ctx, v, keys, false)
}

func (s *Service) loadPlaylistTitles(ctx context.Context, v *core.User, keys []core.RatingKey, membershipOnly bool) (map[core.RatingKey]core.Title, error) {
	out := map[core.RatingKey]core.Title{}
	if len(keys) == 0 {
		return out, nil
	}
	seen := make(map[core.RatingKey]bool, len(keys))
	var pluginKeys, catalogKeys []core.RatingKey
	for _, k := range keys {
		if k == 0 || seen[k] {
			continue
		}
		seen[k] = true
		if k.IsPluginKey() {
			pluginKeys = append(pluginKeys, k)
		} else {
			catalogKeys = append(catalogKeys, k)
		}
	}
	if len(pluginKeys) > 0 && s.d.PluginLibraries != nil {
		for start := 0; start < len(pluginKeys); start += playlistTitleBatchSize {
			chunk := pluginKeys[start:min(start+playlistTitleBatchSize, len(pluginKeys))]
			views, err := s.d.PluginLibraries.ItemsMany(core.WithPluginDiscovery(ctx), chunk)
			if err != nil {
				return nil, err
			}
			for k, piv := range views {
				if s.pluginItemAllowed(ctx, v, piv) {
					out[k] = piv.Title
				}
			}
		}
	}
	if membershipOnly && len(catalogKeys) > 0 && s.d.VisibilityRows != nil {
		rows, err := s.policyRows(ctx, v, catalogKeys, 0, s.d.PlaylistVisibilityRows)
		if err != nil {
			return nil, err
		}
		if rows != nil {
			allowed, err := s.filterPlaylistMembership(ctx, v, rows)
			if err != nil {
				return nil, err
			}
			for _, title := range allowed {
				out[title.Key] = title
			}
			return out, nil
		}
	}
	if len(catalogKeys) > 0 {
		if s.d.CachedGetMany != nil {
			// The catalogue binds the whole key set and batches the facts it
			// needs. Splitting here repeated those reads for long playlists.
			titles, err := s.d.CachedGetMany(ctx, catalogKeys)
			if err != nil {
				return nil, err
			}
			loaded := make([]core.Title, 0, len(titles))
			for _, k := range catalogKeys {
				if t, ok := titles[k]; ok && t.Key == k {
					loaded = append(loaded, t)
				}
			}
			allowed, err := s.allowTitles(ctx, v, loaded)
			if err != nil {
				return nil, err
			}
			for _, t := range allowed {
				out[t.Key] = t
			}
		} else {
			for _, k := range catalogKeys {
				t, err := s.item(ctx, v, k)
				if err == nil && t != nil {
					out[k] = *t
					continue
				}
				if !errors.Is(err, core.ErrNotFound) {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

func (s *Service) filterPlaylistMembership(ctx context.Context, v *core.User, rows map[core.RatingKey]core.Title) ([]core.Title, error) {
	items := make([]core.Title, 0, len(rows))
	var parentKeys []core.RatingKey
	seen := make(map[core.RatingKey]bool)
	for key, title := range rows {
		if key != title.Key {
			continue
		}
		items = append(items, title)
		if title.ShowKey != 0 && !seen[title.ShowKey] {
			parentKeys = append(parentKeys, title.ShowKey)
			seen[title.ShowKey] = true
		}
	}
	parents, err := s.d.VisibilityRows(ctx, parentKeys, core.FactHomeRelease|s.d.Visibility.TitleFacts(v))
	if err != nil {
		return nil, err
	}
	return s.allowTitlesWithParents(ctx, v, items, func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error) {
		return parents, nil
	})
}

func playlistEntryIDs(pl *core.Playlist) []string {
	out := make([]string, len(pl.Items))
	hasDBIDs := len(pl.ItemIDs) == len(pl.Items)
	seen := map[core.RatingKey]int{}
	for idx, key := range pl.Items {
		if hasDBIDs && pl.ItemIDs[idx] > 0 {
			out[idx] = strconv.FormatInt(pl.ItemIDs[idx], 10)
			continue
		}
		seen[key]++
		out[idx] = "k-" + strconv.FormatInt(int64(key), 10) + "-" + strconv.Itoa(seen[key])
	}
	return out
}

func playlistPage(n, offset, limit int) (int, int) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	if offset > n {
		offset = n
	}
	end := offset + limit
	if end > n {
		end = n
	}
	return offset, end
}

var _ frontend.ViewerPlaylists = (*Service)(nil)
var _ frontend.PlaylistAvailability = (*Service)(nil)
