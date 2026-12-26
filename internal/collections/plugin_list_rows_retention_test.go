package collections

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/store"
)

type scriptedPluginListKind struct {
	mu         sync.Mutex
	id         string
	label      string
	titles     []core.Title
	incomplete bool
	partial    bool
	err        error
}

func (k *scriptedPluginListKind) ID() string { return k.id }

func (k *scriptedPluginListKind) Describe() KindDescribe {
	return KindDescribe{
		Label:      extend.T(k.label),
		Defaults:   `{}`,
		MediaTypes: []string{"show"},
		Order:      900,
	}
}

func (k *scriptedPluginListKind) Validate(_ *ValidationError, _ string, _ core.CollectionSource) {}

func (k *scriptedPluginListKind) Gather(g *Gather) {
	k.mu.Lock()
	titles := slices.Clone(k.titles)
	inc, partial := k.incomplete, k.partial
	err := k.err
	k.mu.Unlock()
	if err != nil {
		g.Fail(err)
		return
	}
	if partial {
		g.PartialList("partial fixture", len(titles), "failed", nil)
	}
	if inc {
		g.Incomplete()
		g.Warn("upstream HTTP 502")
	}
	g.Res.titles = append(g.Res.titles, titles...)
}

func seedTestShow(t *testing.T, cat *catalog.Catalog, id int64, title string, released time.Time) core.Title {
	t.Helper()
	sh := core.Title{
		Key:        core.ShowKey(id),
		Type:       core.TypeShow,
		IDs:        core.IDs{TMDB: id},
		Title:      title,
		Year:       released.Year(),
		Released:   released,
		Rating:     8.2,
		VoteCount:  1500,
		Popularity: 80,
	}
	if err := cat.UpsertTitle(context.Background(), sh, true); err != nil {
		t.Fatal(err)
	}
	return sh
}

// Issue #1304: a plugin list row ("Latest Netflix Shows") whose hourly refresh
// fails with an incomplete empty result (e.g. upstream HTTP 502 / invalid body
// via g.Incomplete()) or a transient empty response must keep serving its last
// good titles until a fresh non-empty result replaces them.
func TestPluginListRowKeepsLastGoodTitlesOnIncompleteOrEmptyRefresh(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	var clockMu sync.Mutex
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(nowFn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)

	s1 := seedTestShow(t, cat, 101, "Netflix Hit 1", now.AddDate(0, 0, -10))
	s2 := seedTestShow(t, cat, 102, "Netflix Hit 2", now.AddDate(0, 0, -9))
	s3 := seedTestShow(t, cat, 103, "Netflix Fresh 3", now.AddDate(0, 0, -2))

	svc, err := New(db, cat, nil, WithNow(nowFn))
	if err != nil {
		t.Fatal(err)
	}
	kind := &scriptedPluginListKind{
		id:     "plugin:streaming/netflix",
		label:  "Latest Netflix Shows",
		titles: []core.Title{s1, s2},
	}
	if err := svc.RegisterSourceKind(kind); err != nil {
		t.Fatal(err)
	}

	rowID := core.PluginListRowID("plugin:streaming/netflix", nil)
	sp := svc.pluginListSpec(kind, kind.ID(), nil)
	user := &core.User{ID: 1, IsOwner: true}

	// Ensure entry exists, then run initial read synchronously.
	c := svc.listRowCache()
	c.mu.Lock()
	c.entries[rowID] = &listRowEntry{usedAt: nowFn()}
	c.mu.Unlock()
	svc.readPluginList(context.Background(), rowID, sp)

	readKeys := func() []core.RatingKey {
		t.Helper()
		row, err := svc.LayoutRow(ctx, user, core.HubContext{Now: nowFn()}, rowID)
		if err != nil {
			t.Fatal(err)
		}
		if row == nil {
			return nil
		}
		out := make([]core.RatingKey, 0, len(row.Hub.Items))
		for _, it := range row.Hub.Items {
			out = append(out, it.Key)
		}
		return out
	}

	wantInitial := []core.RatingKey{s1.Key, s2.Key}
	if got := readKeys(); !slices.Equal(got, wantInitial) {
		t.Fatalf("initial plugin list keys = %v, want %v", got, wantInitial)
	}

	// 1. Expired refresh returns g.Incomplete() with 0 items (upstream 502):
	// must NOT overwrite [s1, s2] with [].
	advance(2 * time.Hour)
	kind.mu.Lock()
	kind.titles = nil
	kind.incomplete = true
	kind.mu.Unlock()
	svc.readPluginList(context.Background(), rowID, sp)

	if got := readKeys(); !slices.Equal(got, wantInitial) {
		t.Fatalf("incomplete empty refresh overwrote last good titles: got %v, want %v", got, wantInitial)
	}

	// 2. Expired refresh returns 0 items cleanly (transient empty feed):
	// must still preserve last good titles.
	advance(listRowRetry + time.Minute)
	kind.mu.Lock()
	kind.incomplete = false
	kind.titles = nil
	kind.mu.Unlock()
	svc.readPluginList(context.Background(), rowID, sp)

	if got := readKeys(); !slices.Equal(got, wantInitial) {
		t.Fatalf("empty refresh overwrote last good titles: got %v, want %v", got, wantInitial)
	}

	// 3. Recovery refresh with fresh titles replaces the preserved titles.
	advance(listRowRetry + time.Minute)
	kind.mu.Lock()
	kind.titles = []core.Title{s3, s1}
	kind.mu.Unlock()
	svc.readPluginList(context.Background(), rowID, sp)

	wantFresh := []core.RatingKey{s3.Key, s1.Key}
	if got := readKeys(); !slices.Equal(got, wantFresh) {
		t.Fatalf("recovered plugin list keys = %v, want %v", got, wantFresh)
	}
}

// Issue #1304: a background/stale-while-revalidate refresh of a saved hourly
// collection ("New Series") that encounters an incomplete upstream failure
// returning 0 items must retain the previous build instead of persisting 0
// members over it.
func TestCollectionBackgroundRefreshKeepsPreviousMembersOnIncompleteEmpty(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	var clockMu sync.Mutex
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(nowFn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)

	s1 := seedTestShow(t, cat, 201, "New Series 1", now.AddDate(0, 0, -5))
	s2 := seedTestShow(t, cat, 202, "New Series 2", now.AddDate(0, 0, -3))

	svc, err := New(db, cat, nil, WithNow(nowFn))
	if err != nil {
		t.Fatal(err)
	}
	kind := &scriptedPluginListKind{
		id:     "plugin:test/newseries",
		label:  "New Series Feed",
		titles: []core.Title{s1, s2},
	}
	if err := svc.RegisterSourceKind(kind); err != nil {
		t.Fatal(err)
	}

	created, err := svc.CreateSpecDeferred(ctx, core.CollectionSpec{
		Name:      "New Series",
		MediaType: MediaShow,
		Sources:   []core.CollectionSource{{Kind: kind.ID()}},
		Match:     MatchAll,
		Sort:      "source",
		Limit:     20,
		Refresh:   RefreshHourly,
	})
	if err != nil {
		t.Fatal(err)
	}
	if created, err = svc.Rebuild(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	if created.ItemCount != 2 {
		t.Fatalf("initial ItemCount = %d, want 2", created.ItemCount)
	}

	// Expire the hourly TTL and fail upstream with g.Incomplete() + 0 items.
	advance(2 * time.Hour)
	kind.mu.Lock()
	kind.titles = nil
	kind.incomplete = true
	kind.mu.Unlock()

	specRow, err := svc.rowByID(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.build(ctx, specRow); err == nil {
		t.Fatal("expected incomplete empty background refresh to return an error so previous members are kept")
	}

	user := &core.User{ID: 1, IsOwner: true}
	lr, err := svc.LayoutRow(ctx, user, core.HubContext{Now: nowFn()}, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if lr == nil || len(lr.Hub.Items) != 2 {
		t.Fatalf("LayoutRow after failed hourly refresh = %+v, want 2 preserved titles", lr)
	}
}

// #1566: Ether 0.4.0 read res.keys before checking evaluate's error, so a
// plugin list row whose read failed (an add-on error, or the read's deadline)
// dereferenced a nil result on a background goroutine and restarted the
// server. A failed read must keep the row's titles and only schedule a retry.
func TestPluginListRowFailedReadKeepsTitles(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(nowFn))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	show := seedTestShow(t, cat, 301, "Kept Show", now.AddDate(0, 0, -4))
	svc, err := New(db, cat, nil, WithNow(nowFn))
	if err != nil {
		t.Fatal(err)
	}
	kind := &scriptedPluginListKind{id: "plugin:test/failing", label: "Failing list", titles: []core.Title{show}}
	if err := svc.RegisterSourceKind(kind); err != nil {
		t.Fatal(err)
	}
	rowID := core.PluginListRowID(kind.ID(), nil)
	sp := svc.pluginListSpec(kind, kind.ID(), nil)
	c := svc.listRowCache()
	c.mu.Lock()
	c.entries[rowID] = &listRowEntry{usedAt: now}
	c.mu.Unlock()
	svc.readPluginList(ctx, rowID, sp)

	kind.mu.Lock()
	kind.err = errors.New("add-on rate-limited")
	kind.mu.Unlock()
	expired, cancel := context.WithCancel(ctx)
	cancel()
	for _, parent := range []context.Context{ctx, expired} {
		c.mu.Lock()
		c.entries[rowID].building = true
		c.mu.Unlock()
		svc.readPluginList(parent, rowID, sp)
		c.mu.Lock()
		e := *c.entries[rowID]
		c.mu.Unlock()
		if e.building || e.failedAt.IsZero() || !slices.Equal(e.keys, []core.RatingKey{show.Key}) {
			t.Fatalf("after a failed read: building=%v failedAt=%v keys=%v, want a scheduled retry keeping %v", e.building, e.failedAt, e.keys, show.Key)
		}
	}
}

type deadlinePluginListKind struct {
	scriptedPluginListKind
	deadline time.Time
}

func (k *deadlinePluginListKind) Gather(g *Gather) {
	k.deadline, _ = g.Ctx.Deadline()
	k.scriptedPluginListKind.Gather(g)
}

// An add-on read stops at AddonListReadTimeout and keeps what it read. The row
// refresh around it must outlast that limit, or it ends first and the partial
// read is lost as "context deadline exceeded" (#1566).
func TestPluginListRowOutlastsAddonRead(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	svc, err := New(db, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	kind := &deadlinePluginListKind{scriptedPluginListKind: scriptedPluginListKind{id: "plugin:addon.test/catalog-slow", label: "Slow list"}}
	if err := svc.RegisterSourceKind(kind); err != nil {
		t.Fatal(err)
	}
	rowID := core.PluginListRowID(kind.ID(), nil)
	c := svc.listRowCache()
	c.mu.Lock()
	c.entries[rowID] = &listRowEntry{building: true}
	c.mu.Unlock()
	before := time.Now()
	svc.readPluginList(ctx, rowID, svc.pluginListSpec(kind, kind.ID(), nil))
	// The deadline is set after before, so this holds however slow the machine is.
	if kind.deadline.IsZero() || kind.deadline.Sub(before) < AddonListReadTimeout+30*time.Second {
		t.Fatalf("row refresh deadline %s after start, want at least the add-on read limit plus time to keep it", kind.deadline.Sub(before))
	}
}
