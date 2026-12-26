package experience

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type storedPlaylists struct {
	list    core.Playlist
	removed int
	marked  *core.Playlist
}

func (p *storedPlaylists) List(context.Context, int64) ([]core.Playlist, error) {
	return []core.Playlist{p.list}, nil
}
func (p *storedPlaylists) Get(context.Context, int64, core.RatingKey) (*core.Playlist, error) {
	copy := p.list
	return &copy, nil
}
func (p *storedPlaylists) Create(context.Context, int64, string, []core.RatingKey) (*core.Playlist, error) {
	return &p.list, nil
}
func (p *storedPlaylists) Add(context.Context, int64, core.RatingKey, []core.RatingKey) error {
	return nil
}
func (p *storedPlaylists) Remove(_ context.Context, _ int64, _ core.RatingKey, index int) error {
	p.removed = index
	return nil
}
func (p *storedPlaylists) MutatePlaylist(_ context.Context, _ int64, _ core.RatingKey, edit core.PlaylistMutation) (*core.Playlist, int, error) {
	p.removed = int(edit.ItemID)
	return &p.list, 1, nil
}
func (p *storedPlaylists) Move(context.Context, int64, core.RatingKey, int, int) error { return nil }
func (p *storedPlaylists) Delete(context.Context, int64, core.RatingKey) error         { return nil }
func (p *storedPlaylists) MarkedPlaylist(context.Context, int64, string) (*core.Playlist, error) {
	if p.marked == nil {
		return nil, core.ErrNotFound
	}
	return p.marked, nil
}
func (p *storedPlaylists) EnsureMarkedPlaylist(context.Context, int64, string, string) (*core.Playlist, error) {
	return p.marked, nil
}

func TestPlaylistLibraryHidesTitlesAndKeepsVisibleIndexes(t *testing.T) {
	ctx := context.Background()
	v := &core.User{ID: 1}
	visible := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Seen"}
	hidden := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Hidden", Adult: true}
	pk := core.PlaylistKey(4)
	store := &storedPlaylists{list: core.Playlist{Key: pk, UserID: 1, Title: "Mine", Items: []core.RatingKey{hidden.Key, visible.Key}, ItemIDs: []int64{30, 40}}}
	get := func(_ context.Context, _ *core.User, k core.RatingKey) (*core.Title, error) {
		switch k {
		case visible.Key:
			return &visible, nil
		case hidden.Key:
			return &hidden, nil
		default:
			return nil, core.ErrNotFound
		}
	}
	s := &Service{d: ServiceDeps{Active: func(context.Context, int64) (*core.User, error) { return v, nil }, Get: get, Visibility: Visibility{SectionFor: func(core.MediaType) (int, bool) { return 1, true }}, Playlists: store}}
	page, err := s.Playlists(ctx, v, frontend.PageQuery{})
	if err != nil || page.Total != 1 || len(page.Items[0].Items) != 1 || page.Items[0].Items[0] != visible.Key {
		t.Fatalf("list %+v %v", page, err)
	}
	if err = s.RemovePlaylistItem(ctx, v, pk, 0); err != nil || store.removed != 40 {
		t.Fatalf("remove visible index mapped to entry ID %d: %v", store.removed, err)
	}
	if _, err = s.CreatePlaylist(ctx, v, "Nope", []core.RatingKey{hidden.Key}); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	store.list.Smart = true
	if err = s.DeletePlaylist(ctx, v, pk); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatal(err)
	}
	store.list.Smart = false
	store.marked = &core.Playlist{Key: pk, UserID: 1}
	if err = s.DeletePlaylist(ctx, v, pk); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatal(err)
	}
}

type pagedPlaylistLibraries struct {
	recapLibraries
	pages        map[string]PluginBrowsePage
	scanOverhead int
}

func (p *pagedPlaylistLibraries) Item(_ context.Context, key core.RatingKey) (PluginItemView, error) {
	if view, ok := p.views[key]; ok {
		return view, nil
	}
	return PluginItemView{}, core.ErrNotFound
}

func (p *pagedPlaylistLibraries) VisitPlaylistChildren(_ context.Context, _ core.RatingKey, _ bool, scanLimit, _ int, visit func([]PluginItemView) (int, error)) (int, error) {
	scanned := p.scanOverhead
	for cursor := ""; ; {
		page := p.pages[cursor]
		scanned += len(page.Items)
		if scanned > scanLimit {
			return scanned, frontend.ErrPlaylistTooLarge
		}
		children := make([]PluginItemView, 0, len(page.Items))
		for _, title := range page.Items {
			children = append(children, p.views[title.Key])
		}
		_, err := visit(children)
		if err != nil || page.NextCursor == "" {
			return scanned, err
		}
		cursor = page.NextCursor
	}
}

func playlistPluginFixture() (*pagedPlaylistLibraries, core.Title, core.Title, core.Title) {
	lib := core.Library{ID: 9, Source: core.LibraryPlugin}
	show := core.Title{Key: core.PluginKey(1), Type: core.TypeShow}
	first := core.Title{Key: core.PluginKey(2), Type: core.TypeEpisode, ShowKey: show.Key}
	second := core.Title{Key: core.PluginKey(3), Type: core.TypeEpisode, ShowKey: show.Key}
	hiddenLib := lib
	hiddenLib.ID = 10
	hidden := core.Title{Key: core.PluginKey(4), Type: core.TypeEpisode, ShowKey: show.Key}
	return &pagedPlaylistLibraries{
		recapLibraries: recapLibraries{views: map[core.RatingKey]PluginItemView{
			show.Key: {Library: lib, Title: show}, first.Key: {Library: lib, Title: first, Playable: true},
			second.Key: {Library: lib, Title: second, Playable: true}, hidden.Key: {Library: hiddenLib, Title: hidden, Playable: true},
		}},
		pages: map[string]PluginBrowsePage{
			"":       {Items: []core.Title{hidden, first}, NextCursor: "second"},
			"second": {Items: []core.Title{second}},
		},
	}, show, first, second
}

func TestPluginPlaylistExpansionCountsAuthorizedChildrenAcrossPages(t *testing.T) {
	ctx := context.Background()
	libs, show, first, second := playlistPluginFixture()
	s := &Service{d: ServiceDeps{
		PluginLibraries:     libs,
		LibraryPresentation: func(_ core.Presentations, mt core.MediaType) (core.MediaType, string, bool) { return mt, "video", true },
	}}
	v := &core.User{ID: 1, AllowedLibraries: []core.LibraryID{9}}
	got, _, err := s.expandPlaylistKeys(ctx, v, []core.RatingKey{show.Key}, 2, 0)
	if err != nil || !slices.Equal(got, []core.RatingKey{first.Key, second.Key}) {
		t.Fatalf("expanded: %v, %v", got, err)
	}
	got, _, err = s.expandPlaylistKeys(ctx, v, []core.RatingKey{show.Key}, 1, 0)
	if got != nil || !errors.Is(err, frontend.ErrPlaylistTooLarge) {
		t.Fatalf("overflow: %v, %v", got, err)
	}
	libs.scanOverhead = frontend.PlaylistChildScanLimit / 2
	got, _, err = s.expandPlaylistKeys(ctx, v, []core.RatingKey{show.Key, show.Key}, 4, 0)
	if got != nil || !errors.Is(err, frontend.ErrPlaylistTooLarge) {
		t.Fatalf("shared scan overflow: %v, %v", got, err)
	}
}

func TestTitlePlaylistsMatchesAuthorizedDescendants(t *testing.T) {
	ctx := context.Background()
	libs, pluginShow, pluginEpisode, _ := playlistPluginFixture()
	libs.libs = []core.Library{{ID: core.LibraryShows, Source: core.LibraryBuiltin}}
	v := &core.User{ID: 1, AllowedLibraries: []core.LibraryID{core.LibraryShows, 9}}
	show := core.Title{Key: core.ShowKey(8), Type: core.TypeShow}
	episode := core.Title{Key: core.EpisodeKey(8, 1, 6001), Type: core.TypeEpisode, ShowKey: show.Key}
	store := &storedPlaylists{list: core.Playlist{Key: core.PlaylistKey(7), UserID: v.ID,
		Items: []core.RatingKey{episode.Key, pluginEpisode.Key, core.PluginKey(4)}, ItemIDs: []int64{13, 20, 42}}}
	s := &Service{d: ServiceDeps{
		Active:    func(context.Context, int64) (*core.User, error) { return v, nil },
		Playlists: store, PluginLibraries: libs,
		LibraryPresentation: func(_ core.Presentations, mt core.MediaType) (core.MediaType, string, bool) { return mt, "video", true },
		Visibility: Visibility{
			SectionFor: func(core.MediaType) (int, bool) { return int(core.LibraryShows), true },
			GetTitle: func(_ context.Context, key core.RatingKey) (*core.Title, error) {
				if key == show.Key {
					return &show, nil
				}
				return nil, core.ErrNotFound
			},
		},
		Get: func(_ context.Context, _ *core.User, key core.RatingKey) (*core.Title, error) {
			switch key {
			case show.Key:
				return &show, nil
			case episode.Key:
				return &episode, nil
			default:
				return nil, core.ErrNotFound
			}
		},
		Grandchildren: func(context.Context, *core.User, core.RatingKey) ([]core.Title, error) {
			t.Fatal("membership should not expand the entire show")
			return nil, nil
		},
	}}
	entryIDs := playlistEntryIDs(&store.list)
	for _, tc := range []struct {
		key  core.RatingKey
		want string
	}{{show.Key, entryIDs[0]}, {pluginShow.Key, entryIDs[1]}} {
		got, err := s.TitlePlaylists(ctx, v, tc.key)
		if err != nil || len(got) != 1 || !slices.Equal(got[0].EntryIDs, []string{tc.want}) {
			t.Fatalf("%v membership: %+v, %v", tc.key, got, err)
		}
	}
}

func TestPlaylistAddRejectsExplicitPendingShowBeforeMutation(t *testing.T) {
	v := &core.User{ID: 1}
	ready, pending := core.ShowKey(601), core.ShowKey(602)
	pk := core.PlaylistKey(4)
	store := &storedPlaylists{list: core.Playlist{Key: pk, UserID: v.ID, Title: "Mine"}, removed: -1}
	s := &Service{d: ServiceDeps{
		Active: func(context.Context, int64) (*core.User, error) { return v, nil },
		Get: func(_ context.Context, _ *core.User, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key, Type: core.TypeShow}, nil
		},
		Grandchildren: func(ctx context.Context, _ *core.User, key core.RatingKey) ([]core.Title, error) {
			if !core.CompleteEpisodeList(ctx, key) {
				t.Fatal("explicit show did not request a complete list")
			}
			if key == pending {
				return nil, errors.Join(core.ErrNotAvailable, core.ErrDetailPending)
			}
			return []core.Title{{Key: core.EpisodeKey(key.TMDB(), 1, 1), ShowKey: key, Type: core.TypeEpisode}}, nil
		},
		Visibility: Visibility{SectionFor: func(core.MediaType) (int, bool) { return 1, true }},
		Playlists:  store,
	}}
	err := s.AddPlaylistItems(t.Context(), v, pk, []core.RatingKey{ready, pending})
	if !errors.Is(err, core.ErrDetailPending) || !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("add returned %v, want retryable pending error", err)
	}
	if store.removed != -1 {
		t.Fatal("playlist mutation ran after a pending show")
	}
}
