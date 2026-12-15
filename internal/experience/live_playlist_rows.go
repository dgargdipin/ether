package experience

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// PlaylistRowSource is scoped to a viewer's own playlists.
type PlaylistRowSource interface {
	List(context.Context, int64) ([]core.Playlist, error)
}

// PlaylistEntries returns newest playlists first. Cross-viewer records are
// discarded even if a source accidentally returns them.
func PlaylistEntries(ctx context.Context, viewer *core.User, source PlaylistRowSource, limit int) ([]frontend.RowEntry, bool, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if viewer == nil || source == nil {
		return nil, false, errors.New("experience: missing viewer or playlist source")
	}
	list := source.List
	if headers, ok := source.(interface {
		ListHeaders(context.Context, int64) ([]core.Playlist, error)
	}); ok {
		// The cards never read the items.
		list = headers.ListHeaders
	}
	playlists, err := list(ctx, viewer.ID)
	if err != nil {
		return nil, false, err
	}
	owned := make([]core.Playlist, 0, len(playlists))
	for _, p := range playlists {
		if p.UserID == viewer.ID {
			p.Items = nil // Item access is checked separately when the playlist is opened.
			owned = append(owned, p)
		}
	}
	sort.SliceStable(owned, func(i, j int) bool { return owned[i].UpdatedAt.After(owned[j].UpdatedAt) })
	more := limit > 0 && len(owned) > limit
	if more {
		owned = owned[:limit]
	}
	out := make([]frontend.RowEntry, 0, len(owned))
	for i := range owned {
		out = append(out, frontend.RowEntry{Kind: frontend.RowEntryPlaylist, Playlist: &owned[i]})
	}
	return out, more, nil
}

// LiveGuideSource must enforce channel and programme access for the viewer.
type LiveGuideSource interface {
	AllowedChannels(context.Context, *core.User) ([]livetv.Channel, error)
	Guide(context.Context, *core.User, time.Time, time.Time) ([]livetv.Programme, error)
}

// LiveEntries projects allowed channels and their current and next programme.
// The caller supplies the guide horizon; stream and provider URLs never leave
// this projection. Image is an optional server-controlled logo resolver.
func LiveEntries(ctx context.Context, viewer *core.User, source LiveGuideSource, now, until time.Time, image func(livetv.Channel) string) ([]frontend.RowEntry, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	return liveEntries(ctx, viewer, source, now, until, image, 0)
}

func liveEntries(ctx context.Context, viewer *core.User, source LiveGuideSource, now, until time.Time, image func(livetv.Channel) string, limit int) ([]frontend.RowEntry, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if viewer == nil || source == nil || !until.After(now) {
		return nil, errors.New("experience: invalid live guide request")
	}
	var channels []livetv.Channel
	var programmes []livetv.Programme
	var err error
	loaded := false
	if limit > 0 {
		if limited, ok := source.(interface {
			OnNowN(context.Context, *core.User, time.Time, time.Time, int) ([]livetv.Channel, []livetv.Programme, error)
		}); ok {
			channels, programmes, err = limited.OnNowN(ctx, viewer, now, until, limit)
			loaded = true
		}
	}
	if !loaded {
		if nowSource, ok := source.(interface {
			OnNow(context.Context, *core.User, time.Time, time.Time) ([]livetv.Channel, []livetv.Programme, error)
		}); ok {
			channels, programmes, err = nowSource.OnNow(ctx, viewer, now, until)
		} else {
			channels, err = source.AllowedChannels(ctx, viewer)
			if err != nil {
				return nil, err
			}
			programmes, err = source.Guide(ctx, viewer, now, until)
		}
	}
	if err != nil {
		return nil, err
	}
	return liveChannelEntries(channels, programmes, now, until, image, source, viewer), nil
}

// SnapshotLiveSource resolves snapshot channel IDs without scanning the lineup.
type SnapshotLiveSource interface {
	OnNowForIDs(context.Context, *core.User, time.Time, time.Time, []string) ([]livetv.Channel, []livetv.Programme, error)
}

// snapshotLiveEntries rechecks channel visibility and reads current programme
// cards for the referenced channels, even if their lineup position changed.
func snapshotLiveEntries(ctx context.Context, viewer *core.User, source SnapshotLiveSource, refs []core.NeutralEntryRef) ([]frontend.RowEntry, error) {
	now := time.Now()
	until := now.Add(24 * time.Hour)
	var ids []string
	seen := map[string]bool{}
	for _, ref := range refs {
		if ref.Kind == string(frontend.RowEntryLiveChannel) && !seen[ref.ID] {
			seen[ref.ID] = true
			ids = append(ids, ref.ID)
		}
	}
	cs, ps, err := source.OnNowForIDs(core.WithCatalogViewer(ctx, viewer), viewer, now, until, ids)
	if err != nil {
		return nil, err
	}
	return liveChannelEntries(cs, ps, now, until, nil, source, viewer), nil
}

func liveChannelEntries(channels []livetv.Channel, programmes []livetv.Programme, now, until time.Time, image func(livetv.Channel) string, source any, viewer *core.User) []frontend.RowEntry {
	art, _ := source.(interface {
		ChannelImage(*core.User, livetv.Channel) frontend.Image
		ProgrammeImages(*core.User, livetv.Programme) []frontend.Image
		ProgrammeCard(*core.User, livetv.Programme) frontend.Image
	})
	type nowNext struct{ current, next *livetv.Programme }
	byChannel := make(map[string]nowNext)
	for i := range programmes {
		p := &programmes[i]
		if !p.End.After(now) || !p.Start.Before(until) {
			continue
		}
		pair := byChannel[p.ChannelID]
		if p.Start.After(now) {
			if pair.next == nil || p.Start.Before(pair.next.Start) {
				pair.next = p
			}
		} else if pair.current == nil || p.Start.After(pair.current.Start) {
			pair.current = p
		}
		byChannel[p.ChannelID] = pair
	}
	out := make([]frontend.RowEntry, 0, len(channels))
	for _, c := range channels {
		channel := &frontend.RowLiveChannel{ID: c.ID, Number: c.Number, Name: c.Name, GuideReference: c.GuideID}
		if image != nil {
			channel.Logo = image(c)
		}
		if art != nil {
			channel.Images = []frontend.Image{art.ChannelImage(viewer, c)}
		}
		pair := byChannel[c.ID]
		if p := pair.current; p != nil {
			item := &frontend.RowProgramme{ID: p.ID, Title: p.Item.Title, Rating: p.Item.Rating, Start: p.Start, End: p.End, Item: p.Item.Key}
			if art != nil {
				item.Images = art.ProgrammeImages(viewer, *p)
				if len(item.Images) == 0 && c.Logo == "" && c.GuideID == "" && p.Item.Title != "" {
					item.Images = []frontend.Image{art.ProgrammeCard(viewer, *p)}
				}
			}
			channel.Current = item
		}
		if p := pair.next; p != nil {
			channel.Next = &frontend.RowProgramme{ID: p.ID, Title: p.Item.Title, Rating: p.Item.Rating, Start: p.Start, End: p.End, Item: p.Item.Key}
		}
		out = append(out, frontend.RowEntry{Kind: frontend.RowEntryLiveChannel, LiveChannel: channel})
	}
	return out
}

// RecentPlaylists preserves source records for adapters that render item counts.
func RecentPlaylists(ctx context.Context, viewer *core.User, source PlaylistRowSource, limit int) ([]core.Playlist, bool, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if viewer == nil || source == nil {
		return nil, false, nil
	}
	list := source.List
	if headers, ok := source.(interface {
		ListHeaders(context.Context, int64) ([]core.Playlist, error)
	}); ok {
		// The cards never read the items.
		list = headers.ListHeaders
	}
	playlists, err := list(ctx, viewer.ID)
	if err != nil {
		return nil, false, err
	}
	if len(playlists) == 0 {
		return playlists, false, nil
	}
	sort.SliceStable(playlists, func(i, j int) bool { return playlists[i].UpdatedAt.After(playlists[j].UpdatedAt) })
	more := len(playlists) > limit
	if more {
		playlists = playlists[:limit]
	}
	return playlists, more, nil
}

// PlaylistDuration uses cached runtimes and visits every member so a cache can
// schedule missing titles. The total stays unknown until every runtime is known.
func PlaylistDuration(items []core.RatingKey, get func(core.RatingKey) *core.Title) time.Duration {
	if get == nil || len(items) == 0 || len(items) > 200 {
		return 0
	}
	var total time.Duration
	known := true
	for _, key := range items {
		title := get(key)
		if title == nil || title.Runtime <= 0 {
			known = false
			continue
		}
		total += title.Runtime
	}
	if !known {
		return 0
	}
	return total
}
