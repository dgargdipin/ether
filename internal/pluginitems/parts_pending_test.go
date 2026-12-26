package pluginitems

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

type stubCaller struct {
	fn func(context.Context, string, plugins.Request) (plugins.Response, error)
}

func (c stubCaller) Call(ctx context.Context, pluginID string, req plugins.Request) (plugins.Response, error) {
	return c.fn(ctx, pluginID, req)
}

func TestPartResolutionsCacheInvalidateAndDelete(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestService(t, Options{})

	decl := sampleBookDecl()
	if _, err := s.UpsertKind(ctx, "community.books", 10, decl, false); err != nil {
		t.Fatalf("UpsertKind: %v", err)
	}
	if _, err := s.UpsertItems(ctx, "community.books", "book", []core.KindItem{
		{ID: "series-1", Level: "series", Title: "Series"},
		{ID: "book-1", Level: "book", ParentID: "series-1", Title: "Multi Volume", Playable: true},
		{ID: "book-2", Level: "book", ParentID: "series-1", Title: "Delete Me", Playable: true},
	}); err != nil {
		t.Fatalf("UpsertItems: %v", err)
	}

	ref1 := core.NewItemRef("community.books", "book", "book-1")
	ref2 := core.NewItemRef("community.books", "book", "book-2")
	p0, p1 := 0, 1

	if err := s.SavePartResolution(ctx, ref1, &p0, core.PlayableSource{ID: "s0", Pattern: "range", URL: "https://ex/0"}); err != nil {
		t.Fatalf("SavePartResolution(0): %v", err)
	}
	if err := s.SavePartResolution(ctx, ref1, &p1, core.PlayableSource{ID: "s1", Pattern: "range", URL: "https://ex/1"}); err != nil {
		t.Fatalf("SavePartResolution(1): %v", err)
	}

	got0, ok, err := s.GetPartResolution(ctx, ref1, &p0)
	if err != nil || !ok || got0.ID != "s0" {
		t.Fatalf("GetPartResolution(0) = %+v, ok=%v, err=%v", got0, ok, err)
	}
	got1, ok, err := s.GetPartResolution(ctx, ref1, &p1)
	if err != nil || !ok || got1.ID != "s1" {
		t.Fatalf("GetPartResolution(1) = %+v, ok=%v, err=%v", got1, ok, err)
	}

	// Targeted InvalidatePartResolution clears only part 0.
	if err := s.InvalidatePartResolution(ctx, ref1, &p0); err != nil {
		t.Fatalf("InvalidatePartResolution(0): %v", err)
	}
	if _, ok, err := s.GetPartResolution(ctx, ref1, &p0); err != nil || ok {
		t.Fatalf("expected part 0 invalidated, got ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.GetPartResolution(ctx, ref1, &p1); err != nil || !ok {
		t.Fatalf("expected part 1 preserved, got ok=%v err=%v", ok, err)
	}

	// Whole-item InvalidateResolution clears all #part:* rows too.
	if err := s.InvalidateResolution(ctx, ref1); err != nil {
		t.Fatalf("InvalidateResolution: %v", err)
	}
	if _, ok, err := s.GetPartResolution(ctx, ref1, &p1); err != nil || ok {
		t.Fatalf("expected part 1 cleared by InvalidateResolution, got ok=%v err=%v", ok, err)
	}

	// Deleting an item removes its #part:* resolutions.
	if err := s.SavePartResolution(ctx, ref2, &p0, core.PlayableSource{ID: "d0", Pattern: "range", URL: "https://ex/d0"}); err != nil {
		t.Fatalf("SavePartResolution(ref2, 0): %v", err)
	}
	if err := s.KindDelete(ctx, "community.books", "book", []string{"book-2"}); err != nil {
		t.Fatalf("KindDelete(book-2): %v", err)
	}
	if _, ok, err := s.GetPartResolution(ctx, ref2, &p0); err != nil || ok {
		t.Fatalf("expected deleted item's part resolution purged, got ok=%v err=%v", ok, err)
	}
}

func TestPartCandidatesCachePreservesWinnerAndExpires(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	s, _ := openTestService(t, Options{Now: func() time.Time { return now }})

	decl := sampleBookDecl()
	if _, err := s.UpsertKind(ctx, "community.books", 10, decl, false); err != nil {
		t.Fatalf("UpsertKind: %v", err)
	}
	if _, err := s.UpsertItems(ctx, "community.books", "book", []core.KindItem{
		{ID: "series-1", Level: "series", Title: "Series"},
		{ID: "book-1", Level: "book", ParentID: "series-1", Title: "Cached Versions", Playable: true},
	}); err != nil {
		t.Fatalf("UpsertItems: %v", err)
	}
	ref := core.NewItemRef("community.books", "book", "book-1")
	cands := []core.PlayableSource{
		{ID: "4k", Label: "4K", Pattern: "range", URL: "https://ex/4k.mkv", ExpiresAt: now.Add(5 * time.Minute).Unix()},
		{ID: "1080p", Label: "1080p", Pattern: "range", URL: "https://ex/1080.mkv", ExpiresAt: now.Add(10 * time.Minute).Unix()},
	}

	// Saving candidates alone must NOT look like a winning source in GetPartResolution.
	if err := s.SavePartCandidates(ctx, ref, nil, cands, nil); err != nil {
		t.Fatalf("SavePartCandidates: %v", err)
	}
	if _, ok, err := s.GetPartResolution(ctx, ref, nil); err != nil || ok {
		t.Fatalf("candidates-only row leaked into GetPartResolution: ok=%v err=%v", ok, err)
	}
	got, ok, err := s.GetPartCandidates(ctx, ref, nil)
	if err != nil || !ok || len(got) != 2 || got[0].ID != "4k" || got[1].ID != "1080p" {
		t.Fatalf("GetPartCandidates = (%+v, %v, %v), want 2 candidates", got, ok, err)
	}

	// Saving the winning source preserves the cached candidates list.
	if err := s.SavePartResolution(ctx, ref, nil, cands[0]); err != nil {
		t.Fatalf("SavePartResolution: %v", err)
	}
	win, ok, err := s.GetPartResolution(ctx, ref, nil)
	if err != nil || !ok || win.ID != "4k" {
		t.Fatalf("GetPartResolution = (%+v, %v, %v), want 4k", win, ok, err)
	}
	got, ok, err = s.GetPartCandidates(ctx, ref, nil)
	if err != nil || !ok || len(got) != 2 {
		t.Fatalf("SavePartResolution wiped candidates: (%+v, %v, %v)", got, ok, err)
	}

	// Negative resolution clears candidates and surfaces ErrNotAvailable.
	if err := s.SaveNegativePartResolution(ctx, ref, nil); err != nil {
		t.Fatalf("SaveNegativePartResolution: %v", err)
	}
	if _, ok, err := s.GetPartCandidates(ctx, ref, nil); !ok || !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("negative GetPartCandidates = (ok=%v, err=%v), want (true, ErrNotAvailable)", ok, err)
	}

	// Re-saving candidates clears negative state and respects min(ExpiresAt) expiry.
	if err := s.SavePartCandidates(ctx, ref, nil, cands, nil); err != nil {
		t.Fatalf("re-SavePartCandidates: %v", err)
	}
	now = now.Add(6 * time.Minute)
	if _, ok, err := s.GetPartCandidates(ctx, ref, nil); err != nil || ok {
		t.Fatalf("expired GetPartCandidates = (ok=%v, err=%v), want miss", ok, err)
	}
}

func TestMatchItemPendingReturnsErrPreparingWithoutSavingEmptyMatches(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestService(t, Options{})

	ref := core.NewItemRef("community.books", "book", "book-1")
	item := core.KindItem{Ref: ref, ID: "book-1", Level: "book", Title: "Dune"}

	caller := stubCaller{fn: func(_ context.Context, _ string, _ plugins.Request) (plugins.Response, error) {
		return plugins.Response{
			Status: http.StatusAccepted,
			Body:   json.RawMessage(`{"pending":true,"retryInMs":6000}`),
		}, nil
	}}

	scores, err := s.MatchItem(ctx, caller, "community.matcher", "book", item, []core.SourceCandidate{{Title: "Dune.epub"}}, nil, 0.85)
	if !errors.Is(err, core.ErrPreparing) {
		t.Fatalf("MatchItem pending err = %v, want core.ErrPreparing (scores=%v)", err, scores)
	}
	if got := core.PreparingRetrySeconds(err, 5); got != 6 {
		t.Fatalf("PreparingRetrySeconds = %d, want 6", got)
	}
	saved, err := s.ListMatches(ctx, ref)
	if err != nil || len(saved) != 0 {
		t.Fatalf("expected 0 saved matches while pending, got %+v (err=%v)", saved, err)
	}
}

func TestSavePartCandidatesClearsWinnerTheListOmits(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	s, _ := openTestService(t, Options{Now: func() time.Time { return now }})
	if _, err := s.UpsertKind(ctx, "community.books", 10, sampleBookDecl(), false); err != nil {
		t.Fatalf("UpsertKind: %v", err)
	}
	ref := core.NewItemRef("community.books", "book", "book-1")
	a := core.PlayableSource{ID: "a", Pattern: "range", URL: "https://ex/a.mkv"}
	b := core.PlayableSource{ID: "b", Pattern: "range", URL: "https://ex/b.mkv"}
	c := core.PlayableSource{ID: "c", Pattern: "range", URL: "https://ex/c.mkv"}
	winner := func() (string, bool) {
		w, ok, err := s.GetPartResolution(ctx, ref, nil)
		if err != nil {
			t.Fatalf("GetPartResolution: %v", err)
		}
		return w.ID, ok
	}

	// Winner present in the new list: kept.
	if err := s.SavePartResolution(ctx, ref, nil, a); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePartCandidates(ctx, ref, nil, []core.PlayableSource{b, a}, nil); err != nil {
		t.Fatal(err)
	}
	if id, ok := winner(); !ok || id != "a" {
		t.Fatalf("winner = (%q, %v), want kept a", id, ok)
	}
	// Winner omitted: cleared, candidates saved.
	if err := s.SavePartCandidates(ctx, ref, nil, []core.PlayableSource{b, c}, nil); err != nil {
		t.Fatal(err)
	}
	if id, ok := winner(); ok {
		t.Fatalf("omitted winner %q survived", id)
	}
	if got, ok, err := s.GetPartCandidates(ctx, ref, nil); err != nil || !ok || len(got) != 2 {
		t.Fatalf("candidates = (%+v, %v, %v)", got, ok, err)
	}
	// Matcher (release id) keeps a winner whose id changed.
	if err := s.SavePartResolution(ctx, ref, nil, a); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePartCandidates(ctx, ref, nil, []core.PlayableSource{c}, func(saved, cand core.PlayableSource) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if id, ok := winner(); !ok || id != "a" {
		t.Fatalf("matcher: winner = (%q, %v), want kept a", id, ok)
	}
	// Negative row: unchanged behaviour (stays cleared, becomes positive candidates only).
	if err := s.SaveNegativePartResolution(ctx, ref, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePartCandidates(ctx, ref, nil, []core.PlayableSource{b}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := winner(); ok {
		t.Fatal("negative row produced a winner")
	}
}

func TestSavePartCandidatesClearsWinnerWhenStereoPolicyChanges(t *testing.T) {
	ctx := t.Context()
	s, _ := openTestService(t, Options{})
	ref := core.NewItemRef("community.books", "book", "book-1")
	for _, useSameID := range []bool{true, false} {
		old := core.PlayableSource{ID: "old", Pattern: "range", ResolveAllowStereo: true}
		if err := s.SavePartResolution(ctx, ref, nil, old); err != nil {
			t.Fatal(err)
		}
		next := old
		if !useSameID {
			next.ID = "new"
		}
		next.ResolveAllowStereo = false
		if err := s.SavePartCandidates(ctx, ref, nil, []core.PlayableSource{next}, func(_, _ core.PlayableSource) bool { return !useSameID }); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.GetPartResolution(ctx, ref, nil); ok || err != nil {
			t.Fatalf("revoked winner survived, sameID=%t: present=%t err=%v", useSameID, ok, err)
		}
	}
}

// A winner saved before the plugin listed subtitle files (or by a build that
// did not keep them) takes the fresh answer's list when it is still offered.
func TestSavePartCandidatesRenewsWinnerSubtitles(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	s, _ := openTestService(t, Options{Now: func() time.Time { return now }})
	if _, err := s.UpsertKind(ctx, "community.books", 10, sampleBookDecl(), false); err != nil {
		t.Fatalf("UpsertKind: %v", err)
	}
	ref := core.NewItemRef("community.books", "book", "book-1")
	saved := core.PlayableSource{ID: "a", Pattern: "range", URL: "https://ex/a.mkv", Size: 42}
	if err := s.SavePartResolution(ctx, ref, nil, saved); err != nil {
		t.Fatal(err)
	}
	fresh := saved
	fresh.Size = 0
	fresh.Subtitles = []core.SourceSubtitle{{URL: "https://ex/a.en.srt", Language: "en", Label: "English"}}
	if err := s.SavePartCandidates(ctx, ref, nil, []core.PlayableSource{fresh}, nil); err != nil {
		t.Fatal(err)
	}
	w, ok, err := s.GetPartResolution(ctx, ref, nil)
	if err != nil || !ok || w.ID != "a" || w.Size != 42 || len(w.Subtitles) != 1 || w.Subtitles[0] != fresh.Subtitles[0] {
		t.Fatalf("winner = (%+v, %v, %v), want a with its size and the fresh subtitles", w, ok, err)
	}
	// A fresh answer without subtitle files clears them.
	if err := s.SavePartCandidates(ctx, ref, nil, []core.PlayableSource{saved}, nil); err != nil {
		t.Fatal(err)
	}
	if w, ok, err := s.GetPartResolution(ctx, ref, nil); err != nil || !ok || w.ID != "a" || w.Subtitles != nil {
		t.Fatalf("winner = (%+v, %v, %v), want a without subtitles", w, ok, err)
	}
}

func TestSavePartCandidatesKeepsWinnerSavedAfterTheRead(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s, _ := openTestService(t, Options{Now: func() time.Time { return now }})
	if _, err := s.UpsertKind(t.Context(), "community.books", 10, sampleBookDecl(), false); err != nil {
		t.Fatalf("UpsertKind: %v", err)
	}
	ref := core.NewItemRef("community.books", "book", "book-1")
	old := core.PlayableSource{ID: "old", Pattern: "range", URL: "https://ex/old.mkv"}
	fresh := core.PlayableSource{ID: "fresh", Pattern: "range", URL: "https://ex/fresh.mkv"}
	other := core.PlayableSource{ID: "other", Pattern: "range", URL: "https://ex/other.mkv"}
	for _, tc := range []struct {
		name   string
		winner core.PlayableSource
	}{
		{name: "different source", winner: fresh},
		{name: "same source saved again", winner: old},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := s.SavePartResolution(ctx, ref, nil, old); err != nil {
				t.Fatal(err)
			}
			match := func(_, _ core.PlayableSource) bool {
				if err := s.SavePartResolution(ctx, ref, nil, tc.winner); err != nil {
					t.Error(err)
				}
				return false
			}
			if err := s.SavePartCandidates(ctx, ref, nil, []core.PlayableSource{other}, match); err != nil {
				t.Fatal(err)
			}
			if w, ok, err := s.GetPartResolution(ctx, ref, nil); err != nil || !ok || w.ID != tc.winner.ID {
				t.Fatalf("winner = (%+v, %v, %v), want %q saved after the read", w, ok, err, tc.winner.ID)
			}
			if got, ok, err := s.GetPartCandidates(ctx, ref, nil); err != nil || !ok || len(got) != 1 || got[0].ID != "other" {
				t.Fatalf("candidates not updated: %+v %v %v", got, ok, err)
			}
		})
	}
}
