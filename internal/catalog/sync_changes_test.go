package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/tmdb"
)

type changesPageFunc func(time.Time, time.Time, int) (*tmdb.Paged[tmdb.ChangedID], error)

func (f changesPageFunc) Changes(_ context.Context, _ bool, start, end time.Time, page int) (*tmdb.Paged[tmdb.ChangedID], error) {
	return f(start, end, page)
}

func changesPage(page, total int, id int64) *tmdb.Paged[tmdb.ChangedID] {
	return &tmdb.Paged[tmdb.ChangedID]{Page: page, TotalPages: total, Results: []tmdb.ChangedID{{ID: id}}}
}

func TestChangeFeedRecoversRejectedContinuation(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	today := day.AddDate(0, 0, 1)
	dayKey, stateKey := changesKey(false), changesStateKey(false)
	if err := c.setMeta(ctx, dayKey, day.Format(time.DateOnly)); err != nil {
		t.Fatal(err)
	}
	// A 0.4.1 checkpoint after the closed day was replayed.
	if err := c.setMeta(ctx, stateKey, `{"deferred":[42,43],"next":{"Day":"2026-12-20T00:00:00Z","Page":1001,"TotalPages":1200,"Open":false}}`); err != nil {
		t.Fatal(err)
	}
	var calls []int
	src := changesPageFunc(func(start, end time.Time, page int) (*tmdb.Paged[tmdb.ChangedID], error) {
		calls = append(calls, page)
		switch {
		case start.Equal(day) && end.Equal(day) && page == 1:
			return changesPage(page, 1200, 1), nil
		case start.Equal(day) && end.Equal(day) && page == 1001:
			return nil, &tmdb.HTTPError{StatusCode: 400, TMDBCode: 22}
		case start.Equal(today) && end.Equal(today) && page == 1:
			return changesPage(page, 1, 44), nil
		}
		t.Fatalf("unexpected request %s..%s page %d", start, end, page)
		return nil, nil
	})
	refresh := func(_ context.Context, ids []int64) (refreshResult, error) {
		if !slices.Equal(ids, []int64{42, 43, 44}) {
			t.Fatalf("refresh IDs %v", ids)
		}
		return refreshResult{42: refreshProcessed, 44: refreshProcessed}, nil
	}
	if err := c.syncChangeFeed(ctx, src, false, today, dayKey, stateKey, refresh); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []int{1, 1001, 1}) || c.getMeta(ctx, dayKey) != "2026-12-21" {
		t.Fatalf("pages %v, checkpoint %s", calls, c.getMeta(ctx, dayKey))
	}
	var state changesState
	if err := json.Unmarshal([]byte(c.getMeta(ctx, stateKey)), &state); err != nil || state.Next != nil || !slices.Equal(state.Deferred, []int64{43}) {
		t.Fatalf("saved state %+v, err %v", state, err)
	}
}

func TestChangeFeedSplitsBeforePageLimit(t *testing.T) {
	c := newChunkTestCatalog(t)
	start := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 1)
	src := changesPageFunc(func(lo, hi time.Time, page int) (*tmdb.Paged[tmdb.ChangedID], error) {
		switch {
		case lo.Equal(start) && hi.Equal(end) && page == 1:
			return changesPage(page, 700, 9999), nil
		case lo.Equal(start) && hi.Equal(start) && page <= 500:
			return changesPage(page, 600, int64(page)), nil
		case lo.Equal(start) && hi.Equal(start) && page == 501:
			return nil, &tmdb.HTTPError{StatusCode: 400, TMDBCode: 22}
		case lo.Equal(end) && hi.Equal(end) && page <= 501:
			// Keep pages the endpoint actually serves beyond the documented limit.
			return changesPage(page, 501, int64(500+page)), nil
		}
		t.Fatalf("unexpected request %s..%s page %d", lo, hi, page)
		return nil, nil
	})
	ids, next, err := c.changedIDs(t.Context(), src, true, start, end, nil)
	if err != nil || next != nil || len(ids) != 1001 {
		t.Fatalf("got %d IDs, next %+v, err %v", len(ids), next, err)
	}
	for i, id := range ids {
		if id != int64(i+1) {
			t.Fatalf("ID %d at position %d", id, i)
		}
	}
}

func TestChangeFeedKeepsOtherPageFailuresRetryable(t *testing.T) {
	c := newChunkTestCatalog(t)
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		page int
		err  error
	}{
		{1, &tmdb.HTTPError{StatusCode: 400, TMDBCode: 22}},
		{500, &tmdb.HTTPError{StatusCode: 400, TMDBCode: 22}},
		{501, &tmdb.HTTPError{StatusCode: 400, TMDBCode: 23}},
		{501, &tmdb.HTTPError{StatusCode: 429}},
		{501, context.DeadlineExceeded},
	} {
		src := changesPageFunc(func(_, _ time.Time, page int) (*tmdb.Paged[tmdb.ChangedID], error) {
			if page == tc.page {
				return nil, tc.err
			}
			return changesPage(page, 600, int64(page)), nil
		})
		ids, next, err := c.changedIDs(t.Context(), src, false, day, day, nil)
		if !errors.Is(err, tc.err) || next != nil || len(ids) != 0 {
			t.Fatalf("page %d error %v returned %d IDs, next %+v, err %v", tc.page, tc.err, len(ids), next, err)
		}
	}
}
