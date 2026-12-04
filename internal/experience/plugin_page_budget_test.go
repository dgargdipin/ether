package experience

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// virtualLibrary is a plugin library of size rows that exist only as numbers,
// so the budget tests can walk hundreds of thousands of rows cheaply. Its
// cursor is the offset. It counts what a request reads: keys passed by
// SkipBrowse and full rows returned by Browse.
type virtualLibrary struct {
	*levelFake
	size    int
	rev     uint64
	decline bool // SkipBrowse answers ok=false (a sort the key skip leaves to Browse)
	// onBrowse, when set, runs before each Browse and may fail it.
	onBrowse func() error

	skipped   int
	skipCalls int
	loaded    int
}

func (v *virtualLibrary) Browse(_ context.Context, _ core.Library, _ frontend.ItemQuery, cursor string, limit int) (PluginBrowsePage, error) {
	if v.onBrowse != nil {
		if err := v.onBrowse(); err != nil {
			return PluginBrowsePage{}, err
		}
	}
	start, _ := strconv.Atoi(cursor)
	end := min(start+limit, v.size)
	items := make([]core.Title, 0, end-start)
	for i := start; i < end; i++ {
		items = append(items, core.Title{Key: core.RatingKey(1_000_000 + i), Type: core.TypeSeason, KindLevel: "album", Title: strconv.Itoa(i)})
	}
	v.loaded += len(items)
	page := PluginBrowsePage{Items: items, Total: v.size, TotalExact: true}
	if end < v.size {
		page.NextCursor = strconv.Itoa(end)
	}
	return page, nil
}

func (v *virtualLibrary) SkipBrowse(_ context.Context, _ core.Library, _ frontend.ItemQuery, cursor string, n int) (string, int, bool, error) {
	v.skipCalls++
	if v.decline {
		return "", 0, false, nil
	}
	start, _ := strconv.Atoi(cursor)
	end := min(start+n, v.size)
	v.skipped += end - start
	if end >= v.size {
		return "", end - start, true, nil
	}
	return strconv.Itoa(end), end - start, true, nil
}

func (v *virtualLibrary) CatalogRevision(context.Context) (uint64, bool) { return v.rev, true }

func newVirtualService(t *testing.T, v *virtualLibrary) *Service {
	t.Helper()
	v.levelFake = newLevelFake()
	s := newGateService(t, v.levelFake)
	s.d.PluginLibraries = v
	return s
}

func readDeepPage(s *Service, offset int) (core.Page, error) {
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	q := frontend.ItemQuery{Level: "album", Limit: 20, Offset: offset}
	return s.readPluginLibraryItems(context.Background(), &core.User{ID: 5}, lib, q, nil)
}

// A frontend that does not retry a spent budget keeps the unbounded walk:
// the page arrives in one request, as before budgets existed.
func TestDeepPageUnboundedWithoutRetryingFrontend(t *testing.T) {
	const offset = 12_000
	v := &virtualLibrary{size: 30_000, rev: 1, decline: true}
	s := newVirtualService(t, v)
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	page, err := s.readPluginLibraryItems(context.Background(), &core.User{ID: 5}, lib, frontend.ItemQuery{Level: "album", Limit: 20, Offset: offset}, nil)
	if err != nil {
		t.Fatalf("err = %v, want the page in one request", err)
	}
	wantDeepPage(t, page, offset)
}

func wantDeepPage(t *testing.T, page core.Page, offset int) {
	t.Helper()
	if len(page.Items) != 20 || page.Items[0].Title != strconv.Itoa(offset) || page.Items[19].Title != strconv.Itoa(offset+19) {
		t.Fatalf("page at %d = %d items starting %q, want 20 starting %d", offset, len(page.Items), firstTitle(page), offset)
	}
}

func firstTitle(p core.Page) string {
	if len(p.Items) == 0 {
		return ""
	}
	return p.Items[0].Title
}

// The deepest measured page, 21,600, is reached by key alone in one request.
func TestDeepPageKeyOnlySkipFinishesInOneRequest(t *testing.T) {
	v := &virtualLibrary{size: 30_000, rev: 1}
	s := newVirtualService(t, v)
	page, err := readDeepPage(s, 21_600)
	if err != nil {
		t.Fatalf("skip to 21,600: %v", err)
	}
	wantDeepPage(t, page, 21_600)
	if v.skipped != 21_600 || v.loaded != 20 {
		t.Fatalf("skipped %d by key and loaded %d in full, want 21600 and 20", v.skipped, v.loaded)
	}
}

// An offset beyond the former scan budget must land at the exact page
// in the first HTTP request, even with an empty checkpoint cache.
func TestDeepPagePastFormerBudgetReturnsExactPage(t *testing.T) {
	const offset = 270_000
	v := &virtualLibrary{size: 290_000, rev: 1}
	s := newVirtualService(t, v)
	page, err := readDeepPage(s, offset)
	if err != nil {
		t.Fatal(err)
	}
	wantDeepPage(t, page, offset)
	if v.skipped != offset || v.skipCalls != 1 || v.loaded != 20 {
		t.Fatalf("skipped %d keys in %d calls and loaded %d full rows, want %d keys in one call and 20 full rows", v.skipped, v.skipCalls, v.loaded, offset)
	}
}

func TestDeepPageContextCancelStillReturnsContextError(t *testing.T) {
	v := &virtualLibrary{size: 30_000, rev: 1, decline: true}
	s := newVirtualService(t, v)
	ctx, cancel := context.WithCancel(context.Background())
	v.onBrowse = func() error {
		cancel()
		return ctx.Err()
	}
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	_, err := s.readPluginLibraryItems(ctx, &core.User{ID: 5}, lib, frontend.ItemQuery{Level: "album", Limit: 20, Offset: 12_000}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
