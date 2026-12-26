package personalize

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type publishedPostPlayCatalog struct {
	postplayCaptureCatalog
	recommendations []core.Title
	collection      []core.Title
	matchesErr      error
}

func (c *publishedPostPlayCatalog) DetailMatches(context.Context, *core.User, core.RatingKey) ([]core.Title, []core.Title, error) {
	return c.candidates, c.recommendations, c.matchesErr
}

func (c *publishedPostPlayCatalog) ReleasedDetailCollection(context.Context, *core.User, int64) ([]core.Title, error) {
	return c.collection, nil
}

func TestPostPlayUsesPublishedTitleConnectionsBeforePersonalPicks(t *testing.T) {
	src := core.Title{Key: core.MovieKey(9000), Type: core.TypeMovie, CollectionID: 7,
		Released: testNow.AddDate(-6, 0, 0), Genres: []string{"Action"}}
	next := core.Title{Key: core.MovieKey(9001), Type: core.TypeMovie, Released: testNow.AddDate(-4, 0, 0)}
	later := core.Title{Key: core.MovieKey(9002), Type: core.TypeMovie, Released: testNow.AddDate(-2, 0, 0)}
	similar := core.Title{Key: core.MovieKey(9003), Type: core.TypeMovie}
	recommended := core.Title{Key: core.MovieKey(9004), Type: core.TypeMovie}
	personal := core.Title{Key: core.MovieKey(9005), Type: core.TypeMovie, Genres: []string{"Action"}}
	cat := &publishedPostPlayCatalog{
		postplayCaptureCatalog: postplayCaptureCatalog{source: src, candidates: []core.Title{similar}},
		recommendations:        []core.Title{similar, recommended},
		collection:             []core.Title{later, next},
	}
	e := &Engine{catalog: cat}
	model := &userModel{rows: []*candRow{{kind: KindBecause, items: []candItem{{t: personal}}}}}
	ctx, incomplete := core.WithDetailRowSnapshot(t.Context())
	picks, err := e.rankPostPlay(ctx, &core.User{}, src.Key, src.Key, hubContext(testNow, core.DeviceTV), 12, nil, model)
	if err != nil {
		t.Fatal(err)
	}
	var got []core.RatingKey
	for _, pick := range picks {
		got = append(got, pick.Title.Key)
	}
	want := []core.RatingKey{next.Key, later.Key, similar.Key, recommended.Key, personal.Key}
	if !slices.Equal(got, want) {
		t.Fatalf("picks %v, want %v", got, want)
	}
	if incomplete() || len(cat.similarInputs) != 0 {
		t.Fatalf("complete snapshot called legacy Similar or reported incomplete")
	}

	cat.matchesErr = errors.New("stored similar list unavailable")
	cat.candidates = nil
	e.log = slog.Default()
	ctx, incomplete = core.WithDetailRowSnapshot(t.Context())
	picks, err = e.rankPostPlay(ctx, &core.User{}, src.Key, src.Key, hubContext(testNow, core.DeviceTV), 12, nil, model)
	if err != nil || !incomplete() || len(cat.similarInputs) != 0 {
		t.Fatalf("partial snapshot picks=%v incomplete=%v legacy reads=%v err=%v", picks, incomplete(), cat.similarInputs, err)
	}
}

func TestPostPlayRelevanceBeforeTasteAndRuntime(t *testing.T) {
	for _, tc := range []struct {
		name          string
		kind, other   core.MediaType
		key, otherKey func(int64) core.RatingKey
	}{
		{"after a film", core.TypeMovie, core.TypeShow, core.MovieKey, core.ShowKey},
		{"after a show", core.TypeShow, core.TypeMovie, core.ShowKey, core.MovieKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := core.Title{Key: tc.key(9000), Type: tc.kind, Year: 2006, Genres: []string{"Action"}, Keywords: []string{"spy"}}
			similar := core.Title{Key: tc.key(9001), Type: tc.kind, Runtime: 5 * time.Hour}
			related := core.Title{Key: tc.otherKey(9002), Type: tc.other, Keywords: []string{"spy"}, Runtime: 20 * time.Minute}
			fallback := core.Title{Key: tc.key(9003), Type: tc.kind, Year: src.Year, Genres: []string{"Comedy"}, Runtime: 20 * time.Minute}
			unrelated := core.Title{Key: tc.otherKey(9004), Type: tc.other, Year: src.Year, Genres: []string{"Comedy"}, Runtime: 20 * time.Minute}
			e := &Engine{catalog: &postplayCaptureCatalog{source: src, candidates: []core.Title{similar}}}
			model := &userModel{rows: []*candRow{
				{kind: KindBecause, items: []candItem{{t: unrelated}, {t: fallback}, {t: related}}},
			}}
			now := time.Date(2026, 10, 14, 23, 10, 0, 0, time.UTC)
			picks, err := e.rankPostPlay(t.Context(), &core.User{}, src.Key, src.Key, hubContext(now, core.DeviceTV), 12, nil, model)
			if err != nil {
				t.Fatal(err)
			}
			want := []core.RatingKey{similar.Key, related.Key, fallback.Key}
			var got []core.RatingKey
			for _, p := range picks {
				got = append(got, p.Title.Key)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("picks %v, want %v", got, want)
			}
			if picks[0].Score >= picks[2].Score || picks[2].Similarity != 0 {
				t.Fatalf("expected the higher-scoring fallback to stay last with zero similarity, got %+v", picks)
			}
		})
	}
}

func TestTitleSimilarity(t *testing.T) {
	a := &core.Title{Genres: []string{"Science Fiction", "Drama"}, Keywords: []string{"space", "robot"},
		Year: 2014, CollectionID: 9, Directors: []core.Person{{TMDB: 1}}, Cast: []core.Person{{TMDB: 2}}}
	same := &core.Title{Genres: []string{"Science Fiction", "Drama"}, Keywords: []string{"space", "robot"},
		Year: 2016, CollectionID: 9, Directors: []core.Person{{TMDB: 1}}, Cast: []core.Person{{TMDB: 2}}}
	far := &core.Title{Genres: []string{"Comedy"}, Keywords: []string{"wedding"}, Year: 1985,
		Directors: []core.Person{{TMDB: 8}}, Cast: []core.Person{{TMDB: 9}}}
	if got := titleSimilarity(a, same); got < 0.9 {
		t.Errorf("similarity(near-identical) = %v, want >0.9", got)
	}
	if got := titleSimilarity(a, far); got != 0 {
		t.Errorf("similarity(disjoint) = %v, want 0", got)
	}
	// Franchise alone is a real but bounded signal.
	fr := &core.Title{Genres: []string{"Comedy"}, Year: 1985, CollectionID: 9}
	if got := titleSimilarity(a, fr); got != 0.15 {
		t.Errorf("similarity(franchise only) = %v, want 0.15", got)
	}
}

func TestRuntimeFitByHour(t *testing.T) {
	long := &core.Title{Type: core.TypeMovie, Runtime: 180 * time.Minute}
	short := &core.Title{Type: core.TypeShow, Runtime: 25 * time.Minute}
	evening := hubContext(time.Date(2026, 10, 14, 19, 0, 0, 0, time.UTC), core.DeviceTV)
	late := hubContext(time.Date(2026, 10, 14, 23, 40, 0, 0, time.UTC), core.DeviceTV)
	ts := buildTaste(tasteInput{now: testNow, loc: time.UTC})
	bEve := ts.stopBudgetMinutes(evening, evening.Now)
	bLate := ts.stopBudgetMinutes(late, late.Now)
	if bLate >= bEve {
		t.Errorf("budgets: evening %v late %v, want late smaller", bEve, bLate)
	}
	if runtimeFit(long, bLate, late) >= runtimeFit(long, bEve, evening) {
		t.Error("a 3h film should fit worse late at night")
	}
	if runtimeFit(short, bLate, late) <= runtimeFit(long, bLate, late) {
		t.Error("late at night a short episode must beat a long film")
	}
	if runtimeFit(short, bEve, evening) != 1 {
		t.Error("short title inside the evening budget should fit perfectly")
	}
	if runtimeFit(&core.Title{}, bEve, evening) != 0.7 {
		t.Error("unknown runtime should be neutral")
	}
}

// The hook queue: franchise-next first with its reason, watched titles
// excluded, cached per session. These tests rank through BuildPostPlay:
// PostPlay is the same build under a client budget a cold rank can outlast.
func TestPostPlayRanking(t *testing.T) {
	h := newHarness(t, nil)
	u := core.User{ID: 41, Username: "scifi"}
	h.users.users = []core.User{u}
	// Strong sci-fi/Vera Villeneuve taste, including saga part 1 (0,4).
	for _, j := range []int{14, 15, 16, 17} {
		h.finish(u.ID, movieKey(0, j), testNow.AddDate(0, 0, -j))
	}
	h.finish(u.ID, movieKey(0, 4), testNow.Add(-2*time.Hour))
	h.rebuild(u)
	ctx := context.Background()
	hc := hubContext(testNow, core.DeviceTV)

	picks, err := h.e.BuildPostPlay(ctx, &u, movieKey(0, 4), hc, 12)
	if err != nil {
		t.Fatal(err)
	}
	if len(picks) == 0 {
		t.Fatal("no picks")
	}
	// Franchise-next leads, explained, with a forced-high similarity.
	if picks[0].Title.Key != movieKey(0, 5) {
		t.Fatalf("#1 = %s, want saga part 2 %d", picks[0].Title.Title, movieKey(0, 5))
	}
	if picks[0].Reason != "Next in Star Saga Collection" || picks[0].Similarity < 0.95 {
		t.Errorf("#1 reason/sim = %q/%v", picks[0].Reason, picks[0].Similarity)
	}
	// Within each relevance tier the queue stays sorted by score. The tier
	// order itself is covered by TestPostPlayRelevanceBeforeTasteAndRuntime.
	linked, err := h.cat.Similar(ctx, movieKey(0, 4), 40)
	if err != nil {
		t.Fatal(err)
	}
	tier := func(p core.PostPlayPick) int {
		switch {
		case p.Title.Key == movieKey(0, 5):
			return 5
		case p.Title.CollectionID == sagaCollection:
			return 4
		case slices.ContainsFunc(linked, func(t core.Title) bool { return t.Key == p.Title.Key }):
			return 3
		case p.Similarity > 0 && p.Title.Type == core.TypeMovie:
			return 2
		case p.Similarity > 0:
			return 1
		}
		return 0
	}
	for i := 1; i < len(picks); i++ {
		prev, cur := tier(picks[i-1]), tier(picks[i])
		if cur > prev {
			t.Fatalf("pick %d (tier %d) follows a lower tier %d", i, cur, prev)
		}
		if cur == prev && picks[i].Score > picks[i-1].Score {
			t.Fatalf("picks not sorted within tier %d: %v before %v", cur, picks[i-1].Score, picks[i].Score)
		}
	}
	// Nothing already watched, nothing but sci-fi at the head.
	for _, p := range picks {
		for _, j := range []int{4, 14, 15, 16, 17} {
			if p.Title.Key == movieKey(0, j) {
				t.Errorf("watched title %d in picks", j)
			}
		}
	}
	// Deterministic and session-cached: a second call serves the same
	// ranking without another Similar round-trip.
	simCalls := h.cat.callCount("similar")
	again, err := h.e.BuildPostPlay(ctx, &u, movieKey(0, 4), hc, 12)
	if err != nil || len(again) != len(picks) || again[0].Title.Key != picks[0].Title.Key {
		t.Fatalf("cached ranking differs: %v", err)
	}
	if got := h.cat.callCount("similar"); got != simCalls {
		t.Errorf("similar calls %d -> %d; ranking was not cached", simCalls, got)
	}
}

// Content restrictions hold in the queue.
func TestPostPlayRestrictions(t *testing.T) {
	h := newHarness(t, nil)
	u := core.User{ID: 42, Username: "kid", MaxContentRating: "PG"}
	h.users.users = []core.User{u}
	h.finish(u.ID, movieKey(5, 20), testNow.Add(-time.Hour)) // a Family film
	h.rebuild(u)
	picks, err := h.e.BuildPostPlay(context.Background(), &u, movieKey(5, 20), hubContext(testNow, core.DeviceTV), 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range picks {
		if p.Title.ContentRating == "R" || p.Title.ContentRating == "TV-MA" {
			t.Errorf("restricted title %s (%s) in picks", p.Title.Title, p.Title.ContentRating)
		}
	}
}

// A viewer with no taste model still gets a sane, quality-led queue.
func TestPostPlayColdViewer(t *testing.T) {
	h := newHarness(t, nil)
	u := core.User{ID: 43, Username: "new"}
	h.users.users = []core.User{u}
	h.rebuild(u)
	picks, err := h.e.BuildPostPlay(context.Background(), &u, movieKey(1, 30), hubContext(testNow, core.DeviceTV), 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(picks) == 0 {
		t.Fatal("cold viewer got no picks")
	}
	for _, p := range picks {
		if p.Score <= 0 || p.RuntimeFit <= 0 {
			t.Errorf("degenerate pick %+v", p)
		}
	}
}
