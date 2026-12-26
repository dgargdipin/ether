package favorites

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// Playlists projects the marked Favorites playlist from the authoritative set.
// The underlying playlist contains no duplicated favorite item list.
type Playlists struct {
	Base      core.Playlists
	Favorites *Service
	Marked    core.MarkedPlaylists
}

func NewPlaylists(base core.Playlists, favorites *Service) (*Playlists, error) {
	marked, ok := base.(core.MarkedPlaylists)
	if base == nil || favorites == nil || !ok {
		return nil, errors.New("favorites: missing marked playlist support")
	}
	return &Playlists{base, favorites, marked}, nil
}
func (p *Playlists) favorite(ctx context.Context, uid int64) (*core.Playlist, error) {
	return p.Marked.MarkedPlaylist(ctx, uid, "favorites")
}
func (p *Playlists) project(ctx context.Context, uid int64, pl *core.Playlist) (*core.Playlist, error) {
	entries, err := p.Favorites.List(ctx, &core.User{ID: uid}, KindTitle, 0)
	if err != nil {
		return nil, err
	}
	cp := *pl
	cp.Items = make([]core.RatingKey, 0, len(entries))
	cp.ItemIDs = make([]int64, 0, len(entries))
	cp.ItemAddedAt = make([]time.Time, 0, len(entries))
	updated, err := p.Favorites.UpdatedAt(ctx, uid)
	if err != nil {
		return nil, err
	}
	if updated.After(cp.UpdatedAt) {
		cp.UpdatedAt = updated
	}
	for _, e := range entries {
		k, err := core.ParseRatingKey(e.Subject.ID)
		if err != nil {
			return nil, err
		}
		cp.Items = append(cp.Items, k)
		cp.ItemIDs = append(cp.ItemIDs, int64(k))
		cp.ItemAddedAt = append(cp.ItemAddedAt, e.AddedAt)
	}
	return &cp, nil
}
func (p *Playlists) List(ctx context.Context, uid int64) ([]core.Playlist, error) {
	items, err := p.Base.List(ctx, uid)
	return p.projectList(ctx, uid, items, err)
}

func (p *Playlists) ListTitleMembership(ctx context.Context, uid int64, title core.RatingKey) ([]core.Playlist, error) {
	if base, ok := p.Base.(interface {
		ListTitleMembership(context.Context, int64, core.RatingKey) ([]core.Playlist, error)
	}); ok {
		items, err := base.ListTitleMembership(ctx, uid, title)
		return p.projectList(ctx, uid, items, err)
	}
	return p.List(ctx, uid)
}

func (p *Playlists) projectList(ctx context.Context, uid int64, items []core.Playlist, err error) ([]core.Playlist, error) {
	if err != nil {
		return nil, err
	}
	fav, err := p.favorite(ctx, uid)
	if errors.Is(err, core.ErrNotFound) {
		return items, nil
	}
	if err != nil {
		return nil, err
	}
	if core.FavoritesPlaylistHidden(ctx) {
		return slices.DeleteFunc(items, func(pl core.Playlist) bool { return pl.Key == fav.Key }), nil
	}
	for i := range items {
		if items[i].Key == fav.Key {
			projected, e := p.project(ctx, uid, &items[i])
			if e != nil {
				return nil, e
			}
			items[i] = *projected
		}
	}
	sortProjectedPlaylists(items)
	return items, nil
}

func sortProjectedPlaylists(items []core.Playlist) {
	slices.SortFunc(items, func(a, b core.Playlist) int {
		if order := b.UpdatedAt.Compare(a.UpdatedAt); order != 0 {
			return order
		}
		return cmp.Compare(b.Key, a.Key)
	})
}

func (p *Playlists) LoadPlaylistMembers(ctx context.Context, uid int64, headers []core.Playlist) ([]core.Playlist, error) {
	loader, ok := p.Base.(interface {
		LoadPlaylistMembers(context.Context, int64, []core.Playlist) ([]core.Playlist, error)
	})
	if !ok {
		out := make([]core.Playlist, 0, len(headers))
		for _, header := range headers {
			pl, err := p.Get(ctx, uid, header.Key)
			if err != nil {
				return nil, err
			}
			out = append(out, *pl)
		}
		return out, nil
	}
	out, err := loader.LoadPlaylistMembers(ctx, uid, headers)
	if err != nil || len(out) == 0 {
		return out, err
	}
	fav, err := p.favorite(ctx, uid)
	if errors.Is(err, core.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Key == fav.Key {
			pl, err := p.project(ctx, uid, &out[i])
			if err != nil {
				return nil, err
			}
			out[i] = *pl
			break
		}
	}
	return out, nil
}

// ListHeaders lists the viewer's playlists without their items, with the
// favorites playlist's date as List projects it; Get reads one with its
// items.
func (p *Playlists) ListHeaders(ctx context.Context, uid int64) ([]core.Playlist, error) {
	base, ok := p.Base.(interface {
		ListHeaders(context.Context, int64) ([]core.Playlist, error)
	})
	if !ok {
		return p.List(ctx, uid)
	}
	items, err := base.ListHeaders(ctx, uid)
	if err != nil {
		return nil, err
	}
	fav, err := p.favorite(ctx, uid)
	if errors.Is(err, core.ErrNotFound) {
		return items, nil
	}
	if err != nil {
		return nil, err
	}
	if core.FavoritesPlaylistHidden(ctx) {
		return slices.DeleteFunc(items, func(pl core.Playlist) bool { return pl.Key == fav.Key }), nil
	}
	for i := range items {
		if items[i].Key == fav.Key {
			updated, err := p.Favorites.UpdatedAt(ctx, uid)
			if err != nil {
				return nil, err
			}
			if updated.After(items[i].UpdatedAt) {
				items[i].UpdatedAt = updated
			}
		}
	}
	sortProjectedPlaylists(items)
	return items, nil
}

// GetHeader returns one playlist header without loading its items, with the
// favorites playlist's UpdatedAt projected as in ListHeaders.
func (p *Playlists) GetHeader(ctx context.Context, uid int64, key core.RatingKey) (*core.Playlist, error) {
	base, ok := p.Base.(interface {
		GetHeader(context.Context, int64, core.RatingKey) (*core.Playlist, error)
	})
	if !ok {
		pl, err := p.Get(ctx, uid, key)
		if err != nil || pl == nil {
			return pl, err
		}
		cp := *pl
		cp.Items = nil
		return &cp, nil
	}
	pl, err := base.GetHeader(ctx, uid, key)
	if err != nil {
		return nil, err
	}
	fav, e := p.favorite(ctx, uid)
	if e != nil && !errors.Is(e, core.ErrNotFound) {
		return nil, e
	}
	if e == nil && fav.Key == key {
		if core.FavoritesPlaylistHidden(ctx) {
			return nil, core.ErrNotFound
		}
		updated, err := p.Favorites.UpdatedAt(ctx, uid)
		if err != nil {
			return nil, err
		}
		if updated.After(pl.UpdatedAt) {
			pl.UpdatedAt = updated
		}
	}
	return pl, nil
}

// GetHeaders returns headers for the requested playlists in a batch without
// loading playlist items, projecting the favorites playlist's UpdatedAt once.
func (p *Playlists) GetHeaders(ctx context.Context, uid int64, keys []core.RatingKey) (map[core.RatingKey]core.Playlist, error) {
	base, ok := p.Base.(interface {
		GetHeaders(context.Context, int64, []core.RatingKey) (map[core.RatingKey]core.Playlist, error)
	})
	if !ok {
		out := make(map[core.RatingKey]core.Playlist, len(keys))
		for _, k := range keys {
			pl, err := p.GetHeader(ctx, uid, k)
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if pl != nil {
				out[pl.Key] = *pl
			}
		}
		return out, nil
	}
	out, err := base.GetHeaders(ctx, uid, keys)
	if err != nil || len(out) == 0 {
		return out, err
	}
	fav, e := p.favorite(ctx, uid)
	if e != nil && !errors.Is(e, core.ErrNotFound) {
		return nil, e
	}
	if e == nil {
		if core.FavoritesPlaylistHidden(ctx) {
			delete(out, fav.Key)
			return out, nil
		}
		if pl, exists := out[fav.Key]; exists {
			updated, err := p.Favorites.UpdatedAt(ctx, uid)
			if err != nil {
				return nil, err
			}
			if updated.After(pl.UpdatedAt) {
				pl.UpdatedAt = updated
				out[fav.Key] = pl
			}
		}
	}
	return out, nil
}

type playlistOwnershipKey struct{}

type playlistOwnership struct {
	viewer   int64
	favorite *core.Playlist
	owned    map[core.RatingKey]bool
	heads    map[core.RatingKey][]core.RatingKey
}

const playlistArtworkHeadLimit = 16

// PreparePlaylistArtwork shares ownership checks and the first member window
// across the artwork page.
func (p *Playlists) PreparePlaylistArtwork(ctx context.Context, uid int64, keys []core.RatingKey) (context.Context, []core.RatingKey, error) {
	fav, err := p.favorite(ctx, uid)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return ctx, nil, err
	}
	// Keep the marker result, including absence, for every lookup on this page.
	page := playlistOwnership{viewer: uid, favorite: fav, owned: make(map[core.RatingKey]bool, len(keys))}
	if base, ok := p.Base.(interface {
		PlaylistArtworkHeads(context.Context, int64, []core.RatingKey, int) (map[core.RatingKey][]core.RatingKey, error)
	}); ok {
		heads, err := base.PlaylistArtworkHeads(ctx, uid, keys, playlistArtworkHeadLimit)
		if err != nil {
			return ctx, nil, err
		}
		page.heads = heads
		for _, key := range keys {
			_, page.owned[key] = heads[key]
		}
	} else {
		owned, err := p.ExistsBatch(ctx, uid, keys)
		if err != nil {
			return ctx, nil, err
		}
		for _, key := range keys {
			page.owned[key] = owned[key]
		}
	}
	var candidates []core.RatingKey
	for _, key := range keys {
		candidates = append(candidates, page.heads[key]...)
	}
	return context.WithValue(ctx, playlistOwnershipKey{}, page), candidates, nil
}

// QueueWindow reads only the queue's stored membership window. The Favorites
// playlist takes its members from the favorites store.
func (p *Playlists) QueueWindow(ctx context.Context, uid int64, key, start core.RatingKey, limit int) (*core.Playlist, int, int, error) {
	fav, err := p.favorite(ctx, uid)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, 0, 0, err
	}
	if err == nil && fav.Key == key {
		fav, err = p.project(ctx, uid, fav)
		if err != nil {
			return nil, 0, 0, err
		}
		index := 0
		if start != 0 {
			index = slices.Index(fav.Items, start)
			if index < 0 {
				return nil, 0, 0, core.ErrNotFound
			}
		}
		total := len(fav.Items)
		before := max(0, min(index-limit/2, total-limit))
		end := min(before+limit, total)
		fav.Items = fav.Items[before:end]
		fav.ItemIDs = fav.ItemIDs[before:end]
		fav.ItemAddedAt = fav.ItemAddedAt[before:end]
		return fav, before, total - end, nil
	}
	base, ok := p.Base.(interface {
		QueueWindow(context.Context, int64, core.RatingKey, core.RatingKey, int) (*core.Playlist, int, int, error)
	})
	if !ok {
		// The caller still takes the window when a custom store supports
		// only the original playlist contract.
		pl, err := p.Base.Get(ctx, uid, key)
		return pl, 0, 0, err
	}
	return base.QueueWindow(ctx, uid, key, start, limit)
}

// ShuffleQueueWindow preserves the Favorites projection while allowing the
// normal stored playlist path to read only the shuffled membership page.
func (p *Playlists) ShuffleQueueWindow(ctx context.Context, uid int64, key, start core.RatingKey, seed uint64, limit int) (*core.Playlist, []int, int, error) {
	fav, err := p.favorite(ctx, uid)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, nil, 0, err
	}
	if err == nil && fav.Key == key {
		fav, err = p.project(ctx, uid, fav)
	} else if base, ok := p.Base.(interface {
		ShuffleQueueWindow(context.Context, int64, core.RatingKey, core.RatingKey, uint64, int) (*core.Playlist, []int, int, error)
	}); ok {
		return base.ShuffleQueueWindow(ctx, uid, key, start, seed, limit)
	} else {
		fav, err = p.Base.Get(ctx, uid, key)
	}
	if err != nil || fav.SmartURI != "" {
		return fav, nil, 0, err
	}
	return core.ShufflePlaylistWindow(fav, start, seed, limit)
}

// Exists reports whether the viewer owns a playlist with key without reading
// its items or the favorites marker.
func (p *Playlists) Exists(ctx context.Context, uid int64, key core.RatingKey) (bool, error) {
	if page, ok := ctx.Value(playlistOwnershipKey{}).(playlistOwnership); ok && page.viewer == uid {
		if found, checked := page.owned[key]; checked {
			return found, nil
		}
	}
	if base, ok := p.Base.(interface {
		GetHeader(context.Context, int64, core.RatingKey) (*core.Playlist, error)
	}); ok {
		pl, err := base.GetHeader(ctx, uid, key)
		if errors.Is(err, core.ErrNotFound) {
			return false, nil
		}
		return pl != nil, err
	}
	pl, err := p.Base.Get(ctx, uid, key)
	if errors.Is(err, core.ErrNotFound) {
		return false, nil
	}
	return pl != nil, err
}

// ExistsBatch checks ownership of multiple playlists in one base header query
// without loading items or the favorites marker.
func (p *Playlists) ExistsBatch(ctx context.Context, uid int64, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := make(map[core.RatingKey]bool, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	if base, ok := p.Base.(interface {
		GetHeaders(context.Context, int64, []core.RatingKey) (map[core.RatingKey]core.Playlist, error)
	}); ok {
		hdrs, err := base.GetHeaders(ctx, uid, keys)
		if err != nil {
			return nil, err
		}
		for k := range hdrs {
			out[k] = true
		}
		return out, nil
	}
	for _, k := range keys {
		ok, err := p.Exists(ctx, uid, k)
		if err != nil {
			return nil, err
		}
		if ok {
			out[k] = true
		}
	}
	return out, nil
}

// PlaylistItemKeys keeps artwork selection on the ordered member window.
func (p *Playlists) PlaylistItemKeys(ctx context.Context, uid int64, key core.RatingKey, offset, limit int) ([]core.RatingKey, error) {
	reader, paged := p.Base.(interface {
		PlaylistItemKeys(context.Context, int64, core.RatingKey, int, int) ([]core.RatingKey, error)
	})
	if paged {
		page, _ := ctx.Value(playlistOwnershipKey{}).(playlistOwnership)
		fav := page.favorite
		if page.viewer != uid {
			var err error
			fav, err = reqmemo.Do(ctx, "favorites:artwork-marker:"+strconv.FormatInt(uid, 10), func() (*core.Playlist, error) {
				pl, err := p.favorite(ctx, uid)
				if errors.Is(err, core.ErrNotFound) {
					return nil, nil
				}
				return pl, err
			})
			if err != nil {
				return nil, err
			}
		}
		if fav == nil || fav.Key != key {
			if page.viewer == uid && offset == 0 && limit <= playlistArtworkHeadLimit {
				if keys, loaded := page.heads[key]; loaded {
					return keys[:min(limit, len(keys))], nil
				}
			}
			return reader.PlaylistItemKeys(ctx, uid, key, offset, limit)
		}
	}
	pl, err := reqmemo.Do(ctx, "favorites:artwork-members:"+strconv.FormatInt(uid, 10)+":"+key.String(), func() (*core.Playlist, error) {
		return p.Get(ctx, uid, key)
	})
	if err != nil {
		return nil, err
	}
	start := min(offset, len(pl.Items))
	return pl.Items[start:min(start+limit, len(pl.Items))], nil
}

func (p *Playlists) Get(ctx context.Context, uid int64, key core.RatingKey) (*core.Playlist, error) {
	pl, err := p.Base.Get(ctx, uid, key)
	if err != nil {
		return nil, err
	}
	fav, e := p.favorite(ctx, uid)
	if e != nil && !errors.Is(e, core.ErrNotFound) {
		return nil, e
	}
	if e == nil && fav.Key == key {
		if core.FavoritesPlaylistHidden(ctx) {
			return nil, core.ErrNotFound
		}
		return p.project(ctx, uid, pl)
	}
	return pl, nil
}
func (p *Playlists) Create(ctx context.Context, uid int64, title string, items []core.RatingKey) (*core.Playlist, error) {
	return p.Base.Create(ctx, uid, title, items)
}
func (p *Playlists) CreateSmartPlaylist(ctx context.Context, uid int64, title, uri string) (*core.Playlist, error) {
	base, ok := p.Base.(core.SmartPlaylists)
	if !ok {
		return nil, errors.New("smart playlists unavailable")
	}
	return base.CreateSmartPlaylist(ctx, uid, title, uri)
}

// MutatePlaylist forwards ordinary playlists to their transactional store.
// The Favorites projection keeps membership and order in the favorite set.
func (p *Playlists) MutatePlaylist(ctx context.Context, uid int64, key core.RatingKey, edit core.PlaylistMutation) (*core.Playlist, int, error) {
	fav, err := p.favorite(ctx, uid)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, 0, err
	}
	if fav == nil || fav.Key != key {
		base, ok := p.Base.(core.PlaylistMutator)
		if !ok {
			return nil, 0, core.ErrNotAvailable
		}
		return base.MutatePlaylist(ctx, uid, key, edit)
	}
	if core.FavoritesPlaylistHidden(ctx) {
		return nil, 0, core.ErrNotFound
	}
	viewer := &core.User{ID: uid}
	var changed []Subject
	switch edit.Operation {
	case "add":
		subjects := make([]Subject, len(edit.Items))
		for i, item := range edit.Items {
			subjects[i] = Subject{Kind: KindTitle, ID: item.String()}
		}
		changed, err = p.Favorites.setManyPlaylist(ctx, viewer, subjects, true, key, edit.MaxItems, false)
	case "remove", "clear":
		var subjects []Subject
		if edit.Operation == "clear" {
			entries, e := p.Favorites.List(ctx, viewer, KindTitle, 0)
			if e != nil {
				return nil, 0, e
			}
			for _, entry := range entries {
				subjects = append(subjects, entry.Subject)
			}
		} else {
			for _, id := range edit.ItemIDs {
				subjects = append(subjects, Subject{Kind: KindTitle, ID: core.RatingKey(id).String()})
			}
			if edit.ItemID != 0 {
				subjects = append(subjects, Subject{Kind: KindTitle, ID: core.RatingKey(edit.ItemID).String()})
			}
			if len(subjects) == 0 {
				return nil, 0, core.ErrNotFound
			}
		}
		changed, err = p.Favorites.setManyPlaylist(ctx, viewer, subjects, false, key, 0, edit.Operation == "remove")
	case "move":
		err = p.Favorites.moveTitle(ctx, viewer, key, func(visible []string) (int, int) {
			from := slices.Index(visible, core.RatingKey(edit.ItemID).String())
			if edit.AfterID == 0 && edit.BeforeID == 0 {
				return from, 0
			}
			anchor := edit.AfterID
			if edit.BeforeID != 0 {
				anchor = edit.BeforeID
			}
			to := slices.Index(visible, core.RatingKey(anchor).String())
			if to < 0 || to == from {
				return from, to
			}
			if edit.KeepOrder {
				return from, from
			}
			if edit.AfterID != 0 {
				to++
			}
			if from < to {
				to--
			}
			return from, to
		})
	default:
		return nil, 0, core.ErrNotAvailable
	}
	if err != nil {
		return nil, 0, err
	}
	if edit.SkipSnapshot {
		return nil, len(changed), nil
	}
	pl, err := p.project(ctx, uid, fav)
	return pl, len(changed), err
}

func (p *Playlists) Add(ctx context.Context, uid int64, key core.RatingKey, items []core.RatingKey) error {
	fav, err := p.favorite(ctx, uid)
	if errors.Is(err, core.ErrNotFound) {
		return p.Base.Add(ctx, uid, key, items)
	}
	if err != nil {
		return err
	}
	if fav.Key != key {
		return p.Base.Add(ctx, uid, key, items)
	}
	subjects := make([]Subject, len(items))
	for i, k := range items {
		subjects[i] = Subject{Kind: KindTitle, ID: k.String()}
	}
	_, err = p.Favorites.setMany(ctx, &core.User{ID: uid}, subjects, true, key)
	return err
}
func (p *Playlists) Remove(ctx context.Context, uid int64, key core.RatingKey, index int) error {
	fav, err := p.favorite(ctx, uid)
	if errors.Is(err, core.ErrNotFound) {
		return p.Base.Remove(ctx, uid, key, index)
	}
	if err != nil {
		return err
	}
	if fav.Key != key {
		return p.Base.Remove(ctx, uid, key, index)
	}
	return p.Favorites.removeTitleAt(ctx, &core.User{ID: uid}, key, index)
}
func (p *Playlists) Move(ctx context.Context, uid int64, key core.RatingKey, from, to int) error {
	fav, err := p.favorite(ctx, uid)
	if errors.Is(err, core.ErrNotFound) {
		return p.Base.Move(ctx, uid, key, from, to)
	}
	if err != nil {
		return err
	}
	if fav.Key == key {
		return p.Favorites.MoveTitle(ctx, &core.User{ID: uid}, key, from, to)
	}
	return p.Base.Move(ctx, uid, key, from, to)
}
func (p *Playlists) Delete(ctx context.Context, uid int64, key core.RatingKey) error {
	fav, err := p.favorite(ctx, uid)
	if errors.Is(err, core.ErrNotFound) {
		return p.Base.Delete(ctx, uid, key)
	}
	if err != nil {
		return err
	}
	if fav.Key != key {
		return p.Base.Delete(ctx, uid, key)
	}
	return p.Favorites.setMirror(ctx, &core.User{ID: uid}, false, key)
}
func (p *Playlists) EditPlaylist(ctx context.Context, uid int64, key core.RatingKey, edit core.PlaylistEdit) (*core.Playlist, error) {
	editor, ok := p.Base.(core.PlaylistEditor)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	pl, err := editor.EditPlaylist(ctx, uid, key, edit)
	if err != nil {
		return nil, err
	}
	fav, e := p.favorite(ctx, uid)
	if e != nil && !errors.Is(e, core.ErrNotFound) {
		return nil, e
	}
	if e == nil && fav.Key == key {
		return p.project(ctx, uid, pl)
	}
	return pl, nil
}

var _ core.Playlists = (*Playlists)(nil)
var _ core.PlaylistEditor = (*Playlists)(nil)
