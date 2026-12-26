package collections_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

type fakePluginCatalog struct {
	mu    sync.RWMutex
	items map[core.ItemRef]core.Title
}

func newFakePluginCatalog(seed ...core.Title) *fakePluginCatalog {
	m := make(map[core.ItemRef]core.Title, len(seed))
	for _, t := range seed {
		m[t.ItemRef] = t
	}
	return &fakePluginCatalog{items: m}
}

func (f *fakePluginCatalog) upsert(t core.Title) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items[t.ItemRef] = t
}

func (f *fakePluginCatalog) remove(ref core.ItemRef) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.items, ref)
}

func (f *fakePluginCatalog) ResolveTokens(_ context.Context, tokens []string) (map[string]core.RatingKey, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	byKey := make(map[core.RatingKey]core.Title, len(f.items))
	for _, t := range f.items {
		byKey[t.Key] = t
	}
	out := make(map[string]core.RatingKey, len(tokens))
	for _, tok := range tokens {
		trimmed := strings.TrimSpace(tok)
		if ref, err := core.ParseItemRef(trimmed); err == nil {
			if t, ok := f.items[ref]; ok {
				out[tok] = t.Key
			}
			continue
		}
		if rk, err := core.ParseRatingKey(trimmed); err == nil && rk.IsPluginKey() {
			if t, ok := byKey[rk]; ok {
				out[tok] = t.Key
			}
		}
	}
	return out, nil
}

func (f *fakePluginCatalog) Identities(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]collections.PluginItemIdentity, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	byKey := make(map[core.RatingKey]core.Title, len(f.items))
	for _, t := range f.items {
		byKey[t.Key] = t
	}
	out := make(map[core.RatingKey]collections.PluginItemIdentity, len(keys))
	for _, rk := range keys {
		t, ok := byKey[rk]
		if !ok {
			continue
		}
		pluginID, kindKey, _, valid := t.ItemRef.Parse()
		if !valid {
			continue
		}
		out[rk] = collections.PluginItemIdentity{
			PluginID:  pluginID,
			KindKey:   kindKey,
			ItemRef:   t.ItemRef,
			LibraryID: t.LibraryID,
		}
	}
	return out, nil
}

func (f *fakePluginCatalog) Titles(_ context.Context, keys []core.RatingKey) ([]core.Title, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	byKey := make(map[core.RatingKey]core.Title, len(f.items))
	for _, t := range f.items {
		byKey[t.Key] = t
	}
	var out []core.Title
	seen := make(map[core.RatingKey]bool, len(keys))
	for _, rk := range keys {
		if seen[rk] {
			continue
		}
		if t, ok := byKey[rk]; ok {
			seen[rk] = true
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *fakePluginCatalog) CandidateTitles(_ context.Context, scopes []string) ([]core.Title, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	wantAll := slices.Contains(scopes, "all")
	var out []core.Title
	for _, t := range f.items {
		libToken := "library:" + strconv.FormatInt(int64(t.LibraryID), 10)
		if wantAll || slices.Contains(scopes, string(t.ContentKind)) || slices.Contains(scopes, libToken) {
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *fakePluginCatalog) SearchTitles(_ context.Context, query string, mediaType core.MediaType, limit int) ([]core.Title, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	want := strings.ToLower(strings.TrimSpace(query))
	var out []core.Title
	for _, t := range f.items {
		if mediaType != "" && t.ContentKind != mediaType {
			continue
		}
		if want != "" && !strings.Contains(strings.ToLower(t.Title), want) {
			continue
		}
		out = append(out, t)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func setupWithPlugins(t *testing.T, opts ...collections.Option) (*sql.DB, *collections.Service, *fakePluginCatalog) {
	t.Helper()
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	cfg := config.Catalog{Language: "en-US", Region: "US", MinPopularity: 1, MinVotes: 1}
	cat, err := catalog.New(db, nil, cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	catalogSeed := []core.Title{
		{
			Key: core.MovieKey(101), Type: core.TypeMovie, IDs: core.IDs{TMDB: 101},
			Title: "Dune Part One", Genres: []string{"Science Fiction"},
			Year: 2021, Released: time.Date(2021, 10, 22, 0, 0, 0, 0, time.UTC),
			Rating: 8.2, Popularity: 80, VoteCount: 1000, PosterPath: "/dune.jpg",
		},
		{
			Key: core.ShowKey(202), Type: core.TypeShow, IDs: core.IDs{TMDB: 202},
			Title: "Foundation", Genres: []string{"Science Fiction"},
			Year: 2021, Released: time.Date(2021, 9, 24, 0, 0, 0, 0, time.UTC),
			Rating: 7.6, Popularity: 65, VoteCount: 600, PosterPath: "/foundation.jpg",
		},
	}
	for _, title := range catalogSeed {
		if err := cat.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}

	pc := newFakePluginCatalog(
		core.Title{
			Key:         core.PluginKey(10),
			ItemRef:     core.NewItemRef("subsonic", "music", "alb-dune-ost"),
			Type:        core.TypeShow,
			ContentKind: core.PluginMediaType("subsonic", "music"),
			KindLabel:   "Albums",
			LibraryID:   10,
			Title:       "Dune Sketchbook Soundtrack",
			Genres:      []string{"Science Fiction", "Soundtrack"},
			Year:        2021,
			Released:    time.Date(2021, 9, 3, 0, 0, 0, 0, time.UTC),
			Rating:      9.0,
			Popularity:  55,
			PosterPath:  "https://img.example/dune-ost.jpg",
		},
		core.Title{
			Key:         core.PluginKey(11),
			ItemRef:     core.NewItemRef("audiobookshelf", "audiobook", "ab-dune"),
			Type:        core.TypeMovie,
			ContentKind: core.PluginMediaType("audiobookshelf", "audiobook"),
			KindLabel:   "Audiobooks",
			LibraryID:   11,
			Title:       "Dune Unabridged Audiobook",
			Genres:      []string{"Science Fiction"},
			Year:        2007,
			Released:    time.Date(2007, 5, 1, 0, 0, 0, 0, time.UTC),
			Rating:      9.4,
			Popularity:  75,
			PosterPath:  "https://img.example/dune-ab.jpg",
		},
	)

	sections := func(context.Context) map[int]core.MediaType {
		return map[int]core.MediaType{
			1:  core.TypeMovie,
			2:  core.TypeShow,
			10: core.PluginMediaType("subsonic", "music"),
			11: core.PluginMediaType("audiobookshelf", "audiobook"),
		}
	}
	scopeMembers := func(_ context.Context, libID core.LibraryID, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
		ids, err := pc.Identities(ctx, keys)
		if err != nil {
			return nil, err
		}
		out := make(map[core.RatingKey]bool)
		for _, k := range keys {
			if id, ok := ids[k]; ok && id.LibraryID == libID {
				out[k] = true
			}
		}
		return out, nil
	}
	cardFilter := func(_ context.Context, _ *core.User, typ core.MediaType) (core.Filter, bool, error) {
		return core.Filter{Type: typ}, true, nil
	}

	defaults := []collections.Option{
		collections.WithLiveTTL(0),
		collections.WithPluginCatalog(pc),
		collections.WithLibrarySections(sections),
		collections.WithScopeMembers(scopeMembers),
		collections.WithCollectionCardFilter(cardFilter),
	}
	svc, err := collections.New(db, cat, slog.Default(), append(defaults, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return db, svc, pc
}

func TestScheduledEmptyPluginPicksCheckDeadlineWithoutWriting(t *testing.T) {
	ctx := perftrace.WithOrigin(t.Context(), "scheduled collection test")
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	const ttl = 2 * time.Minute
	db, svc, pc := setupWithPlugins(t, collections.WithNow(func() time.Time { return now }), collections.WithLiveTTL(ttl))
	ref := core.NewItemRef("subsonic", "music", "not-yet-published")
	key := core.PluginKey(91)
	live, err := svc.CreateSpec(ctx, core.CollectionSpec{
		Name: "Hand-picked albums", MediaType: "mixed", ContentScope: []string{"all"},
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{key.String()}}},
		Sort:    "source", Refresh: collections.RefreshLive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if live.LastBuiltAt == nil || live.ItemCount != 0 {
		t.Fatalf("first empty build = %+v", live)
	}
	if _, err := svc.CreateSpec(ctx, core.CollectionSpec{
		Name: "Weekly movie", MediaType: "movie", Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{core.MovieKey(101).String()}}},
		Sort: "source", Refresh: collections.RefreshWeekly,
	}); err != nil {
		t.Fatal(err)
	}
	if built := svc.RunDueRebuilds(ctx); built != 0 {
		t.Fatalf("warm schedule rebuilt %d collections", built)
	}

	now = now.Add(ttl)
	census := store.StartCensus()
	defer census.Stop()
	built := svc.RunDueRebuilds(ctx)
	census.Stop()
	if built != 0 {
		t.Fatalf("unchanged check published %d builds", built)
	}
	checked := false
	for _, origin := range census.Origins() {
		if origin.Origin != "scheduled collection test" {
			continue
		}
		if origin.Writes != 0 || origin.Transactions() != 0 {
			t.Fatalf("unchanged check wrote to the database: %+v", origin)
		}
		for _, stmt := range origin.SQL {
			if strings.Contains(stmt.SQL, "ORDER BY builtin ASC, id ASC") {
				t.Fatalf("a single due collection scanned all specs: %s", stmt.SQL)
			}
			checked = checked || strings.Contains(stmt.SQL, "s.member_count=0")
		}
	}
	if !checked {
		t.Fatal("live collection did not check its existing build at its deadline")
	}
	current, err := svc.GetSpec(ctx, live.ID)
	if err != nil || current.LastBuiltAt == nil || !current.LastBuiltAt.Equal(*live.LastBuiltAt) {
		t.Fatalf("unchanged check replaced the published build: %+v, %v", current, err)
	}

	pc.upsert(core.Title{Key: key, ItemRef: ref, Title: "Published album", Type: core.TypeShow,
		ContentKind: core.PluginMediaType("subsonic", "music"), LibraryID: 10})
	now = now.Add(ttl - time.Second)
	if built := svc.RunDueRebuilds(ctx); built != 0 {
		t.Fatalf("rebuilt before the next live deadline: %d", built)
	}
	_, tabBefore, err := svc.CollectionTabState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if built := svc.RunDueRebuilds(ctx); built != 1 {
		t.Fatalf("published %d builds at the next live deadline, want 1", built)
	}
	var storedRef string
	if err := db.QueryRowContext(ctx, `SELECT item_ref FROM collections_plugin_members WHERE spec_id=?`,
		mustInt(t, live.ID)).Scan(&storedRef); err != nil || storedRef != string(ref) {
		t.Fatalf("published reference = %q, %v", storedRef, err)
	}
	if _, tabAfter, err := svc.CollectionTabState(ctx); err != nil || tabAfter == tabBefore {
		t.Fatalf("publishing membership did not advance the tab revision: %q, %v", tabAfter, err)
	}

	census = store.StartCensus()
	defer census.Stop()
	built = svc.RunDueRebuilds(ctx)
	census.Stop()
	if built != 0 {
		t.Fatalf("idle pass after the published build rebuilt %d collections", built)
	}
	for _, origin := range census.Origins() {
		for _, stmt := range origin.SQL {
			if strings.Contains(stmt.SQL, "ORDER BY builtin ASC, id ASC") {
				t.Fatalf("publishing membership invalidated the whole schedule: %s", stmt.SQL)
			}
		}
	}

	if results := svc.BulkAction(ctx, []string{live.ID}, "rebuild"); results[0] != nil {
		t.Fatal(results[0])
	}
	if built := svc.RunDueRebuilds(ctx); built != 1 {
		t.Fatalf("explicit rebuild did not run ahead of the deadline: %d", built)
	}
	// Reset the stored build outside the service so no in-process cache is notified.
	if _, err := db.ExecContext(ctx, `UPDATE collections_specs SET last_built_at=0 WHERE id=?`, mustInt(t, live.ID)); err != nil {
		t.Fatal(err)
	}
	if built := svc.RunDueRebuilds(ctx); built != 1 {
		t.Fatalf("stored deadline change did not trigger a build: %d", built)
	}
}

func TestPluginCollectionMembersPersistAndReresolve(t *testing.T) {
	ctx := context.Background()
	db, svc, pc := setupWithPlugins(t)
	owner := &core.User{ID: 1, Username: "owner", IsOwner: true}

	// Hand-picked mixed collection combining a movie RatingKey, a durable plugin ItemRef,
	// and a plugin RatingKey.
	spec, err := svc.CreateSpec(ctx, core.CollectionSpec{
		Name:         "Dune Universe",
		MediaType:    "mixed",
		ContentScope: []string{"all"},
		Sources: []core.CollectionSource{{
			Kind: "titles",
			Keys: []string{
				core.MovieKey(101).String(),
				"pk:subsonic:music:alb-dune-ost",
				core.PluginKey(11).String(),
			},
		}},
		Sort:         "source",
		BrowseInApps: true,
	})
	if err != nil {
		t.Fatalf("CreateSpec: %v", err)
	}
	if spec.ItemCount != 3 {
		t.Fatalf("ItemCount = %d, want 3", spec.ItemCount)
	}
	specID, err := strconv.ParseInt(spec.ID, 10, 64)
	if err != nil {
		t.Fatalf("parse spec.ID %q: %v", spec.ID, err)
	}
	specKey := core.SmartKey(specID)

	// Verify durable (plugin_id, kind_key, item_ref) columns were persisted alongside collections_members.
	rows, err := db.QueryContext(ctx, `SELECT m.key, COALESCE(p.plugin_id,''), COALESCE(p.kind_key,''), COALESCE(p.item_ref,'') FROM collections_members m LEFT JOIN collections_plugin_members p ON p.spec_id=m.spec_id AND p.pos=m.pos WHERE m.spec_id = ? ORDER BY m.pos`, specID)
	if err != nil {
		t.Fatalf("query collections_members: %v", err)
	}
	type memberRow struct {
		key      core.RatingKey
		pluginID string
		kindKey  string
		itemRef  string
	}
	var gotRows []memberRow
	for rows.Next() {
		var r memberRow
		var rawKey int64
		if err := rows.Scan(&rawKey, &r.pluginID, &r.kindKey, &r.itemRef); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		r.key = core.RatingKey(rawKey)
		gotRows = append(gotRows, r)
	}
	rows.Close()

	if len(gotRows) != 3 {
		t.Fatalf("stored rows = %+v, want 3 rows", gotRows)
	}
	if gotRows[0].itemRef != "" || gotRows[0].key != core.MovieKey(101) {
		t.Fatalf("row 0 = %+v, want movie 101 with empty item_ref", gotRows[0])
	}
	if gotRows[1].pluginID != "subsonic" || gotRows[1].kindKey != "music" || gotRows[1].itemRef != "pk:subsonic:music:alb-dune-ost" {
		t.Fatalf("row 1 = %+v, want subsonic/music durable identity", gotRows[1])
	}
	if gotRows[2].pluginID != "audiobookshelf" || gotRows[2].kindKey != "audiobook" || gotRows[2].itemRef != "pk:audiobookshelf:audiobook:ab-dune" {
		t.Fatalf("row 2 = %+v, want audiobookshelf/audiobook durable identity", gotRows[2])
	}

	// Simulate plugin re-indexing alb-dune-ost onto a new seq (PluginKey(99)) and removing ab-dune.
	pc.upsert(core.Title{
		Key:         core.PluginKey(99),
		ItemRef:     core.NewItemRef("subsonic", "music", "alb-dune-ost"),
		Type:        core.TypeShow,
		ContentKind: core.PluginMediaType("subsonic", "music"),
		KindLabel:   "Albums",
		LibraryID:   10,
		Title:       "Dune Sketchbook Soundtrack",
		Genres:      []string{"Science Fiction", "Soundtrack"},
		Year:        2021,
		Rating:      9.0,
		PosterPath:  "https://img.example/dune-ost.jpg",
	})
	pc.remove(core.NewItemRef("audiobookshelf", "audiobook", "ab-dune"))

	// Without rebuilding, SavedBuild, Items, and CollectionReadPage re-resolve item_ref -> PluginKey(99)
	// and drop the deleted item cleanly.
	savedItems, _, err := svc.SavedBuild(ctx, spec.ID)
	if err != nil {
		t.Fatalf("SavedBuild: %v", err)
	}
	if len(savedItems) != 2 || savedItems[0].Key != core.MovieKey(101) || savedItems[1].Key != core.PluginKey(99) {
		t.Fatalf("SavedBuild after re-index = %+v, want [MovieKey(101), PluginKey(99)]", savedItems)
	}

	page, err := svc.Items(ctx, owner, specKey, 0, 10)
	if err != nil {
		t.Fatalf("Items: %v", err)
	}
	if page.Total != 2 || len(page.Items) != 2 || page.Items[1].Key != core.PluginKey(99) {
		t.Fatalf("Items after re-index = %+v", page)
	}

	readMembers, rev, err := svc.CollectionReadPage(ctx, owner, specKey, -1, 0, 10)
	if err != nil || rev == "" {
		t.Fatalf("CollectionReadPage: rev=%q err=%v", rev, err)
	}
	if len(readMembers) != 2 || readMembers[0].Key != core.MovieKey(101) || readMembers[1].Key != core.PluginKey(99) {
		t.Fatalf("CollectionReadPage after re-index = %+v", readMembers)
	}

	// Mixed collection also projects into the plugin kind's Collections listing with a distinct section key.
	musicCollections, err := svc.List(ctx, owner, core.PluginMediaType("subsonic", "music"))
	if err != nil {
		t.Fatalf("List(plugin:subsonic:music): %v", err)
	}
	if len(musicCollections) != 1 || musicCollections[0].ChildCount != 1 {
		t.Fatalf("List(plugin:subsonic:music) = %+v, want 1 collection with ChildCount=1", musicCollections)
	}
	base, library, ok := musicCollections[0].Key.PluginCollectionSection()
	if !ok || base != specKey || library != 10 {
		t.Fatalf("plugin section = (%v, %v, %v), want (%v, 10, true)", base, library, ok, specKey)
	}
}

func TestCatalogRulesAcrossMixedAndPluginScopes(t *testing.T) {
	ctx := context.Background()
	_, svc, _ := setupWithPlugins(t)
	owner := &core.User{ID: 1, Username: "owner", IsOwner: true}

	// 1. All-content rule collection: genre Science Fiction, year >= 2020 -> matches Movie(101), Show(202), and Subsonic Album(10), excludes 2007 Audiobook(11).
	preview, err := svc.Preview(ctx, core.CollectionSpec{
		Name:         "Recent Sci-Fi Across Everything",
		MediaType:    "mixed",
		ContentScope: []string{"all"},
		Sources:      []core.CollectionSource{{Kind: "catalog"}},
		Rules: []core.CollectionRule{
			{Field: "genre", Op: "in", Value: json.RawMessage(`["Science Fiction"]`)},
			{Field: "year", Op: "gte", Value: json.RawMessage(`2020`)},
		},
		Sort:     "rating",
		SortDesc: true,
	}, 20)
	if err != nil {
		t.Fatalf("Preview(all): %v", err)
	}
	if preview.Total != 3 || len(preview.Items) != 3 {
		t.Fatalf("Preview(all) = %d items (%+v), want 3", preview.Total, preview.Items)
	}
	// Sorted by rating desc: Album (9.0), Movie (8.2), Show (7.6).
	wantOrder := []core.RatingKey{core.PluginKey(10), core.MovieKey(101), core.ShowKey(202)}
	for i, want := range wantOrder {
		if preview.Items[i].Key != want {
			t.Fatalf("Preview(all) item %d = %v, want %v", i, preview.Items[i].Key, want)
		}
	}

	// 2. Single plugin kind collection: mediaType = "plugin:audiobookshelf:audiobook".
	abSpec, err := svc.CreateSpec(ctx, core.CollectionSpec{
		Name:         "Sci-Fi Audiobooks",
		MediaType:    "plugin:audiobookshelf:audiobook",
		Sources:      []core.CollectionSource{{Kind: "catalog"}},
		Rules:        []core.CollectionRule{{Field: "genre", Op: "in", Value: json.RawMessage(`["Science Fiction"]`)}},
		BrowseInApps: true,
	})
	if err != nil {
		t.Fatalf("CreateSpec(audiobook): %v", err)
	}
	if abSpec.ItemCount != 1 {
		t.Fatalf("audiobook ItemCount = %d, want 1", abSpec.ItemCount)
	}
	abID, err := strconv.ParseInt(abSpec.ID, 10, 64)
	if err != nil {
		t.Fatalf("parse abSpec.ID: %v", err)
	}
	abKey := core.SmartKey(abID)
	headers, err := svc.CollectionCardHeaders(ctx, owner, []core.RatingKey{abKey})
	if err != nil {
		t.Fatalf("CollectionCardHeaders(audiobook): %v", err)
	}
	if headers[abKey] == nil || headers[abKey].Title != "Sci-Fi Audiobooks" || headers[abKey].ChildCount != 1 {
		t.Fatalf("CollectionCardHeaders(audiobook) = %+v", headers)
	}

	// 3. Exact plugin library scope: ContentScope = ["library:10"] normalizes MediaType to "plugin:subsonic:music".
	libScoped, err := svc.CreateSpec(ctx, core.CollectionSpec{
		Name:         "Subsonic Soundtracks",
		ContentScope: []string{"library:10"},
		Sources:      []core.CollectionSource{{Kind: "catalog"}},
		Rules:        []core.CollectionRule{{Field: "genre", Op: "in", Value: json.RawMessage(`["Soundtrack"]`)}},
	})
	if err != nil {
		t.Fatalf("CreateSpec(library:10): %v", err)
	}
	if libScoped.MediaType != "plugin:subsonic:music" || libScoped.ItemCount != 1 {
		t.Fatalf("libScoped = mediaType=%q count=%d, want plugin:subsonic:music count=1", libScoped.MediaType, libScoped.ItemCount)
	}

	// 4. SearchTitles and SearchAllTitles find plugin items for both plugin-specific and mixed queries.
	onlyMusic, err := svc.SearchTitles(ctx, "Dune", core.PluginMediaType("subsonic", "music"), 10)
	if err != nil {
		t.Fatalf("SearchTitles(music): %v", err)
	}
	if len(onlyMusic) != 1 || onlyMusic[0].Key != core.PluginKey(10) {
		t.Fatalf("SearchTitles(music) = %+v, want [PluginKey(10)]", onlyMusic)
	}
	mixedHits, err := svc.SearchAllTitles(ctx, "Dune", "", 10)
	if err != nil {
		t.Fatalf("SearchAllTitles(mixed): %v", err)
	}
	if len(mixedHits) != 3 {
		t.Fatalf("SearchAllTitles(mixed) = %+v, want 3 Dune items across movie + music + audiobook", mixedHits)
	}
}
