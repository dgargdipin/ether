package resolver

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const memoFormats = `[
{"name":"Atmos","trash_scores":{"default":500},"specifications":[{"implementation":"ReleaseTitleSpecification","fields":{"value":"atmos"}}]},
{"name":"Grp","specifications":[{"implementation":"ReleaseGroupSpecification","fields":{"value":"^GRP"}}]},
{"name":"Ed","specifications":[{"implementation":"EditionSpecification","fields":{"value":"director"}}]},
{"name":"1080","specifications":[{"implementation":"ResolutionSpecification","fields":{"value":1080}}]},
{"name":"Web","specifications":[{"implementation":"SourceSpecification","fields":{"value":7}}]},
{"name":"Big","specifications":[{"implementation":"SizeSpecification","fields":{"min":10,"max":0}}]},
{"name":"Orig","specifications":[{"implementation":"LanguageSpecification","fields":{"value":-2}}]},
{"name":"Jpn","specifications":[{"implementation":"LanguageSpecification","fields":{"value":8}}]},
{"name":"SonarrTitle","app":"sonarr","specifications":[{"implementation":"ReleaseTitleSpecification","fields":{"value":"-GRP[0-9]$"}}]},
{"name":"RadarrTitle","app":"radarr","specifications":[{"implementation":"ReleaseTitleSpecification","fields":{"value":"A\\.Movie"}}]}
]`

func memoReleases() []core.Release {
	var out []core.Release
	srcs := []core.Source{core.SourceWEBDL, core.SourceBluRay, core.SourceRemux, core.SourceHDTV}
	langs := [][]string{nil, {"english"}, {"japanese"}, {"english", "japanese"}}
	for i := 0; i < 300; i++ {
		r := core.Release{Name: fmt.Sprintf("Some.Movie.2020.%d.1080p.Atmos-GRP%d.mkv", i%7, i%3), Size: int64(i%5) << 33}
		if i%4 == 0 {
			r.Name = fmt.Sprintf("Some Movie %d WEB", i)
		}
		r.Info.Title = "Some Movie"
		r.Info.Group = fmt.Sprintf("GRP%d", i%3)
		r.Info.Edition = []string{"", "Directors Cut"}[i%2]
		r.Info.Height = []int{720, 1080, 2160}[i%3]
		r.Info.Source = srcs[i%len(srcs)]
		r.Info.Languages = langs[i%len(langs)]
		out = append(out, r)
	}
	return out
}

func memoScorer(t testing.TB) *FormatScorer {
	defs, err := ImportCustomFormats([]byte(memoFormats))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewFormatScorer(defs)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// reference scores without the memo.
func (s *FormatScorer) scoreUncached(r core.Release, scores map[string]int, original string) (int, []FormatMatch, error) {
	matched, _, err := s.matchFormats(r, original)
	if err != nil {
		return 0, nil, err
	}
	total, matches := s.applyScores(matched, scores)
	return total, matches, nil
}

func TestFormatMemoMatchesUncached(t *testing.T) {
	s := memoScorer(t)
	profiles := []map[string]int{nil, {"Atmos": 500, "Grp": -20}, {"Web": 7, "Orig": 3, "Jpn": 9, "Big": 100}}
	for pass := 0; pass < 2; pass++ { // second pass is served from the memo
		for _, r := range memoReleases() {
			for _, original := range []string{"", "japanese", "english"} {
				for _, sc := range profiles {
					gt, gm, ge := s.scoreFormats(r, sc, original)
					wt, wm, we := s.scoreUncached(r, sc, original)
					if gt != wt || !reflect.DeepEqual(gm, wm) || (ge == nil) != (we == nil) {
						t.Fatalf("%q original %q: memo %d %v, direct %d %v", r.Name, original, gt, gm, wt, wm)
					}
				}
			}
		}
	}
	if len(s.memo.m) == 0 {
		t.Fatal("memo unused")
	}
}

func TestFormatMemoKeyDistinguishesInputs(t *testing.T) {
	base := core.Release{Name: "n", Size: 5}
	base.Info.Languages = []string{"a"}
	seen := map[string]string{formatMemoKey(base, ""): "base"}
	vary := map[string]func(r *core.Release) string{
		"name":    func(r *core.Release) string { r.Name = "m"; return "" },
		"title":   func(r *core.Release) string { r.Info.Title = "t"; return "" },
		"group":   func(r *core.Release) string { r.Info.Group = "g"; return "" },
		"edition": func(r *core.Release) string { r.Info.Edition = "e"; return "" },
		"height":  func(r *core.Release) string { r.Info.Height = 1; return "" },
		"source":  func(r *core.Release) string { r.Info.Source = core.SourceWEBDL; return "" },
		"native":  func(r *core.Release) string { r.Info.NativeSource = core.NativeSourceTelesync; return "" },
		"proper":  func(r *core.Release) string { r.Info.Proper = true; return "" },
		"repack":  func(r *core.Release) string { r.Info.Repack = true; return "" },
		"size":    func(r *core.Release) string { r.Size = 6; return "" },
		"langs":   func(r *core.Release) string { r.Info.Languages = []string{"a", "b"}; return "" },
		"lang2":   func(r *core.Release) string { r.Info.Languages = []string{"ab"}; return "" },
	}
	for n, f := range vary {
		r := base
		f(&r)
		k := formatMemoKey(r, "")
		if p, dup := seen[k]; dup {
			t.Fatalf("%s collides with %s", n, p)
		}
		seen[k] = n
	}
	if _, dup := seen[formatMemoKey(base, "x")]; dup {
		t.Fatal("original not in key")
	}
}

func TestFormatMemoAppliesRevisionPerProfile(t *testing.T) {
	scorer, err := NewFormatScorer([]core.CustomFormat{
		{ID: "scoped", Name: "Scoped revision", App: AppRadarr, Specifications: []core.FormatSpecification{{
			Implementation: "ReleaseTitleSpecification",
			Fields: map[string]json.RawMessage{
				"value": json.RawMessage(`"^A\\.Movie\\.2020\\.REPACK\\.1080p\\.Atmos$"`),
			},
		}}},
		{ID: "broad", Name: "Repack or Atmos", App: AppRadarr, Specifications: []core.FormatSpecification{{
			Implementation: "ReleaseTitleSpecification",
			Fields:         map[string]json.RawMessage{"value": json.RawMessage(`"repack|atmos"`)},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The scoped rule is missed by the representative titles used at compile
	// time, while the broad rule matches this release even without REPACK.
	if scorer.formats[0].revision || !scorer.formats[1].revision {
		t.Fatal("expected the compile-time heuristics to differ from the release-specific checks")
	}
	r := core.Release{
		Name: "Some.Movie.2020.REPACK.1080p.Atmos.mkv",
		Info: core.ReleaseInfo{Title: "Some Movie"},
	}
	for _, tt := range []struct {
		name           string
		proper, repack bool
		scores         map[string]int
		wantRevision   bool
	}{
		{name: "unflagged", scores: map[string]int{"scoped": 5, "broad": 7}},
		{name: "warm repack without scoped score", repack: true, scores: map[string]int{"broad": 7}},
		{name: "scored repack", repack: true, scores: map[string]int{"scoped": -5, "broad": 7}, wantRevision: true},
		{name: "zero-scored repack", repack: true, scores: map[string]int{"scoped": 0, "broad": 7}},
		{name: "scored proper", proper: true, scores: map[string]int{"scoped": 5, "broad": 7}, wantRevision: true},
		{name: "cached unflagged", scores: map[string]int{"scoped": 5, "broad": 7}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r.Info.Proper, r.Info.Repack = tt.proper, tt.repack
			total, matches, err := scorer.ScoreForProfile(r, tt.scores, nil)
			wantTotal := tt.scores["scoped"] + tt.scores["broad"]
			if err != nil || total != wantTotal || len(matches) != 2 {
				t.Fatalf("score %d, matches %+v, error %v; want score %d and two matches", total, matches, err, wantTotal)
			}
			if matches[0].ID != "scoped" || matches[0].revision != tt.wantRevision ||
				matches[1].ID != "broad" || matches[1].revision {
				t.Fatalf("matches %+v; want scoped revision %v and broad revision false", matches, tt.wantRevision)
			}
		})
	}
}

func TestFormatMemoDistinguishesNativeSources(t *testing.T) {
	for _, tt := range []struct {
		app    string
		source core.Source
		native core.NativeSource
	}{
		{app: AppRadarr, source: core.SourceCam, native: core.NativeSourceTelesync},
		{app: AppSonarr, source: core.SourceHDTV, native: core.NativeSourceRawTV},
	} {
		t.Run(tt.app, func(t *testing.T) {
			scorer, err := NewFormatScorer([]core.CustomFormat{{
				ID: "native", Name: "Native source", App: tt.app,
				Specifications: []core.FormatSpecification{{
					Implementation: "SourceSpecification",
					Fields:         map[string]json.RawMessage{"value": json.RawMessage("2")},
				}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			r := core.Release{Name: "Some.Movie", Info: core.ReleaseInfo{Source: tt.source}}
			scores := map[string]int{"native": 5}
			for _, native := range []core.NativeSource{"", tt.native, "", tt.native} {
				r.Info.NativeSource = native
				wantScore, wantMatches := 0, 0
				if native == tt.native {
					wantScore, wantMatches = 5, 1
				}
				score, matches, err := scorer.ScoreForProfile(r, scores, nil)
				if err != nil || score != wantScore || len(matches) != wantMatches {
					t.Fatalf("native source %q: score %d, matches %+v, error %v; want score %d and %d matches",
						native, score, matches, err, wantScore, wantMatches)
				}
			}
		})
	}
}

func TestFormatMemoInvalidatedByNewScorer(t *testing.T) {
	r := core.Release{Name: "Movie.Atmos"}
	s1, _ := NewFormatScorer([]core.CustomFormat{{ID: "a", Name: "a", Specifications: []core.FormatSpecification{{Implementation: "ReleaseTitleSpecification", Fields: map[string]json.RawMessage{"value": json.RawMessage(`"atmos"`)}}}}})
	if sc, _, _ := s1.scoreFormats(r, map[string]int{"a": 5}, ""); sc != 5 {
		t.Fatalf("score %d", sc)
	}
	s2, _ := NewFormatScorer([]core.CustomFormat{{ID: "a", Name: "a", Specifications: []core.FormatSpecification{{Implementation: "ReleaseTitleSpecification", Fields: map[string]json.RawMessage{"value": json.RawMessage(`"dts"`)}}}}})
	if sc, m, _ := s2.scoreFormats(r, map[string]int{"a": 5}, ""); sc != 0 || len(m) != 0 {
		t.Fatalf("stale memo after config change: %d %v", sc, m)
	}
}

func TestFormatMemoBoundedAndErrorsNotCached(t *testing.T) {
	var m formatMemo
	for i := 0; i < maxFormatMemo*2+5; i++ {
		m.put(fmt.Sprint(i), nil)
		if len(m.m) > maxFormatMemo {
			t.Fatal("memo exceeds bound")
		}
	}
	if len(m.m) != 5 {
		t.Fatalf("memo has %d entries after its second clear, want 5", len(m.m))
	}
	// regexp2 pads deadlines by a clock tick and only checks the deadline
	// when it finds a possible match. Use an already expired deadline and
	// a matching title so the error path does not depend on machine speed.
	s := memoScorer(t)
	re := s.formats[0].specs[0].re
	timeout := re.MatchTimeout
	re.MatchTimeout = -time.Second
	release := core.Release{Name: "Movie.Atmos"}
	scores := map[string]int{s.formats[0].def.ID: 500}
	if _, _, err := s.scoreFormats(release, scores, ""); !errors.Is(err, errFormatTimeout) {
		t.Fatalf("expired match deadline returned %v, want %v", err, errFormatTimeout)
	}
	if len(s.memo.m) != 0 {
		t.Fatal("error result cached")
	}
	re.MatchTimeout = timeout
	if score, _, err := s.scoreFormats(release, scores, ""); err != nil || score != 500 {
		t.Fatalf("retry after timeout scored %d, err %v, want 500", score, err)
	}
}

func TestFormatMemoConcurrent(t *testing.T) {
	s := memoScorer(t)
	rels := memoReleases()
	sc := map[string]int{"Atmos": 500}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, r := range rels {
				gt, gm, e1 := s.scoreFormats(r, sc, "english")
				wt, wm, e2 := s.scoreUncached(r, sc, "english")
				if e1 != nil || e2 != nil {
					continue // regex time budget exceeded under -race load
				}
				if gt != wt || !reflect.DeepEqual(gm, wm) {
					t.Errorf("mismatch %q", r.Name)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func benchScore(b *testing.B, cached bool) {
	s := memoScorer(b)
	var rels []core.Release
	for len(rels) < 1400 {
		rels = append(rels, memoReleases()...)
	}
	for i := range rels {
		rels[i].Name = fmt.Sprintf("%s.%d", rels[i].Name, i)
	}
	rels = rels[:1400]
	sc := map[string]int{"Atmos": 500}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, r := range rels {
			if cached {
				s.scoreFormats(r, sc, "english")
			} else {
				s.scoreUncached(r, sc, "english")
			}
		}
	}
}

func BenchmarkScore1400Uncached(b *testing.B) { benchScore(b, false) }
func BenchmarkScore1400Memoized(b *testing.B) { benchScore(b, true) }
