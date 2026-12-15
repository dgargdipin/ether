package plex

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

type audiobookCounterExperience struct {
	frontendtest.Experience
	author int64
	state  *fakeState
}

func (e audiobookCounterExperience) StateSource() core.State { return e.state }

func (e audiobookCounterExperience) LibraryFacetPeople(context.Context, *frontend.Viewer, frontend.Device, string, string, string, frontend.PageQuery) (frontend.FacetPersonPage, error) {
	return frontend.FacetPersonPage{Total: 1, Items: []frontend.FacetPerson{
		{Person: frontend.PersonDetail{TMDB: e.author, Name: "Book Author"}, ItemCount: 2},
	}}, nil
}

func TestPlexAudiobookLeafCountsFollowTrackWatchState(t *testing.T) {
	const library = 7
	author := core.PluginPersonID("Book Author")
	credit := []core.MediaCredit{{TMDB: author, Name: "Book Author", Role: "author"}}
	book := core.Title{Key: core.PluginKey(501), LibraryID: library, Title: "Chaptered Book", Type: core.TypeMovie,
		MediaClass: core.MediaClassAudiobook, MediaRole: core.MediaRoleAudiobook, ChildCount: 1, LeafCount: 1, MediaCredits: credit}
	multipart := book
	multipart.Key, multipart.Title, multipart.ChildCount, multipart.LeafCount = core.PluginKey(502), "Multi-part Book", 2, 2
	albums := []core.Title{book, multipart}
	children := make(map[core.RatingKey][]core.Title)
	items := make(map[core.RatingKey]core.Title)
	for j, album := range albums {
		items[album.Key] = album
		for i := range [...]int{4, 2}[j] {
			key, ok := core.PluginPartKey(album.Key, i)
			track := core.Title{Type: core.TypeEpisode, LibraryID: library, ParentKey: album.Key, ParentTitle: album.Title,
				Title: "Track " + strconv.Itoa(i+1), MediaClass: core.MediaClassAudiobook, MediaRole: core.MediaRolePart,
				Runtime: time.Minute, Episode: i + 1}
			if album.Key == book.Key {
				key, ok = core.PluginChapterKey(album.Key, i)
				track.Audio = &core.TitleAudio{Chapter: &core.Chapter{
					Start: time.Duration(i) * time.Minute,
					End:   time.Duration(i+1) * time.Minute,
				}}
			}
			if !ok {
				t.Fatalf("could not build track key for %s at %d", album.Key, i)
			}
			track.Key = key
			children[album.Key] = append(children[album.Key], track)
			items[key] = track
		}
	}
	exp := audiobookCounterExperience{author: author, state: newFakeState(), Experience: frontendtest.Experience{
		PublishedViewsFunc: func(context.Context) ([]frontend.View, error) {
			return []frontend.View{{ID: "7", LibraryID: library, Name: "Audiobooks", Type: core.TypeShow,
				KindKey: "books", PluginID: "test-books", Native: plexBaseArtist, Media: core.MediaClassAudiobook,
				Facets: []frontend.ViewFacet{{ID: "authors", Type: "people"}}}}, nil
		},
		ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			if item, ok := items[req.Key]; ok {
				return frontend.ItemDetail{Title: item}, nil
			}
			return frontend.ItemDetail{}, core.ErrNotFound
		},
		ChildrenFunc: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey, q frontend.ItemQuery) (core.Page, error) {
			if !q.SplitAudioChapters {
				t.Errorf("audiobook %s children requested without chapter splitting", key)
			}
			return core.Page{Items: children[key], Total: len(children[key]), TotalExact: true}, nil
		},
		LibraryItemsFunc: func(_ context.Context, _ *core.Viewer, _ core.Device, id string, q frontend.ItemQuery) (core.Page, error) {
			if id != "7" || !slices.Equal(q.Filter.Facets["authors"], []string{strconv.FormatInt(author, 10)}) || !q.SuppressExpand {
				t.Errorf("author books requested outside the indexed author scope: %s %+v", id, q)
			}
			start := min(q.Offset, len(albums))
			return core.Page{Items: albums[start:min(start+q.Limit, len(albums))], Total: len(albums), TotalExact: true}, nil
		},
	}}
	f := newFixture(func(d *testServerDeps) { d.Experience = exp })
	t.Cleanup(func() { f.srv.Close() })
	get := func(path string) []map[string]any {
		t.Helper()
		rec := f.get(t, path, jsonAccept...)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d %s", path, rec.Code, rec.Body)
		}
		return decodeMetadata(t, rec.Body.Bytes())
	}
	check := func(path string, want ...[2]int) {
		t.Helper()
		rows := get(path)
		if len(rows) != len(want) {
			t.Fatalf("%s: got %d rows, want %d", path, len(rows), len(want))
		}
		for i, pair := range want {
			if row := rows[i]; row["leafCount"] != float64(pair[0]) || row["viewedLeafCount"] != float64(pair[1]) {
				t.Fatalf("%s: %v has counts %v/%v, want %d/%d", path, row["title"], row["leafCount"], row["viewedLeafCount"], pair[0], pair[1])
			}
		}
	}
	metadata := "/library/metadata/"
	artistKey := core.PluginArtistKey(library, author).String()
	artistPath := metadata + artistKey
	bookPath := metadata + book.Key.String()
	exp.state.set(ownerUser.ID, core.WatchStatus{Key: book.Key, ViewOffset: 2*time.Minute + time.Second, LastViewedAt: fixedNow})
	exp.state.set(ownerUser.ID, core.WatchStatus{Key: multipart.Key, ViewCount: 1, LastViewedAt: fixedNow})
	check(bookPath, [2]int{4, 2})
	check(artistPath+"/children", [2]int{4, 2}, [2]int{2, 2})
	check(artistPath, [2]int{6, 4})
	check("/library/sections/7/all?type=8", [2]int{6, 4})
	check(bookPath+","+artistKey, [2]int{4, 2}, [2]int{6, 4})

	exp.state.set(ownerUser.ID, core.WatchStatus{Key: book.Key, ViewCount: 1, LastViewedAt: fixedNow.Add(time.Minute)})
	check(artistPath+"/children", [2]int{4, 4}, [2]int{2, 2})
	check(artistPath, [2]int{6, 6})
	for _, album := range albums {
		for _, sub := range []string{"/children", "/allLeaves"} {
			path := metadata + album.Key.String() + sub
			rows := get(path)
			if len(rows) != len(children[album.Key]) {
				t.Fatalf("%s: got %d tracks, want %d", path, len(rows), len(children[album.Key]))
			}
			for _, track := range rows {
				if track["type"] != plexBaseTrack || track["viewCount"] != float64(1) {
					t.Fatalf("%s: track %v has type %v and view count %v", path, track["title"], track["type"], track["viewCount"])
				}
			}
		}
	}
	exp.state.set(ownerUser.ID, core.WatchStatus{Key: children[book.Key][0].Key, LastViewedAt: fixedNow.Add(2 * time.Minute)})
	check(bookPath, [2]int{4, 3})
	check(artistPath, [2]int{6, 5})
}

func TestPlexAudioQueryParamsBookRefusalAndReadingOffset(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	ctx := context.Background()
	owner := &core.User{ID: 1, Username: "owner"}

	// 1. playableTitle refuses Book items (both MediaClassBook and MBItemType="Book").
	book1 := &core.Title{Key: core.PluginKey(501), Type: core.TypeMovie, MediaClass: core.MediaClassBook}
	book2 := &core.Title{Key: core.PluginKey(502), Type: core.TypeMovie, MBItemType: "Book"}
	track := &core.Title{Key: core.PluginKey(503), Type: core.TypeMovie, MediaClass: core.MediaClassMusic}
	if f.srv.playableTitle(ctx, owner, book1) {
		t.Fatal("playableTitle accepted MediaClassBook")
	}
	if f.srv.playableTitle(ctx, owner, book2) {
		t.Fatal("playableTitle accepted MBItemType=Book")
	}
	if !f.srv.playableTitle(ctx, owner, track) {
		t.Fatal("playableTitle rejected music track")
	}

	// 2. applyDecisionQuery parses musicBitrate, maxAudioChannels, and audioCodec.
	q := url.Values{
		"musicBitrate":     {"192"},
		"maxAudioChannels": {"2"},
		"audioCodec":       {"mp3"},
	}
	var caps core.ClientCaps
	applyDecisionQuery(&caps, q)
	if caps.MaxBitrateKbps != 192 {
		t.Fatalf("MaxBitrateKbps = %d, want 192", caps.MaxBitrateKbps)
	}
	foundChannels := false
	for _, lim := range caps.AudioLimits {
		if lim.Name == "audio.channels" && lim.Value == 2 {
			foundChannels = true
		}
	}
	if !foundChannels {
		t.Fatalf("AudioLimits = %+v, want audio.channels upperBound 2", caps.AudioLimits)
	}
	foundMP3 := false
	for _, c := range caps.TranscodeAudioCodecs {
		if c == "mp3" {
			foundMP3 = true
		}
	}
	if !foundMP3 {
		t.Fatalf("TranscodeAudioCodecs = %v, want mp3", caps.TranscodeAudioCodecs)
	}

	// 3. Reading progress fraction maps onto Plex ViewOffset when ViewOffset is unset.
	book := core.Title{
		Key:        core.PluginKey(504),
		Type:       core.TypeMovie,
		Title:      "Dune",
		MediaClass: core.MediaClassBook,
		Runtime:    100 * time.Minute,
	}
	f.catalog.titles[book.Key] = book
	watch := state.New(store.OpenTest(t), state.Options{})
	f.srv.setState(watch)
	if err := watch.SetReadingProgress(ctx, owner.ID, book.Key, core.ReadingProgress{Locator: "epubcfi(/6/4)", Fraction: 0.25}); err != nil {
		t.Fatalf("SetReadingProgress: %v", err)
	}
	st, err := watch.Get(ctx, owner.ID, book.Key)
	if err != nil {
		t.Fatalf("watch.Get: %v", err)
	}
	pr := &Request{User: owner}
	m := f.srv.metadata(ctx, pr, &book, renderOpts{state: map[core.RatingKey]core.WatchStatus{book.Key: st}})
	wantOffset := int64(25 * time.Minute / time.Millisecond)
	if m.ViewOffset != wantOffset {
		t.Fatalf("Plex ViewOffset from reading fraction = %d, want %d", m.ViewOffset, wantOffset)
	}

	// 4. /music/:/transcode/universal/decision rejects Book without probing.
	r := f.get(t, "/music/:/transcode/universal/decision?path="+url.QueryEscape("/library/metadata/"+book.Key.String())+"&protocol=http&musicBitrate=192")
	if r.Code == http.StatusOK {
		t.Fatalf("music transcode decision on Book returned 200: %s", r.Body.String())
	}
}
