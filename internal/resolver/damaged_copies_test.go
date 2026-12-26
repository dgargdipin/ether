package resolver

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// copyHealth is a news server whose copies answer after a set time. A copy
// without an entry is fine and answers at once.
type copyHealth struct {
	mu      sync.Mutex
	copies  map[string]copyState
	checked []string
	active  int
	most    int
	late    int // most checks at once after the first 14 of a press
}

type copyState struct {
	after  time.Duration
	hidden bool // its files have to be identified first
	err    error
}

func (h *copyHealth) Check(ctx context.Context, nzb []byte) (bool, error) {
	id := strings.TrimPrefix(string(nzb), "nzb:")
	h.mu.Lock()
	state := h.copies[id]
	h.checked = append(h.checked, id)
	h.active++
	h.most = max(h.most, h.active)
	if len(h.checked) > core.SharedPlayDownloads {
		h.late = max(h.late, h.active)
	}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.active--
		h.mu.Unlock()
	}()
	// The real check runs its steps in contexts of their own.
	step, cancel := context.WithCancel(ctx)
	defer cancel()
	select {
	case <-time.After(state.after):
		return state.err == nil, state.err
	case <-step.Done():
		if state.hidden {
			return false, fmt.Errorf("%w: %w", core.ErrSourceLayoutUnknown, step.Err())
		}
		return false, step.Err()
	}
}

// press starts one Play and reports what the news server had to do for it.
func (h *copyHealth) press(t *testing.T, s *Service, language bool) (res *core.Resolution, checked []string, most int, took time.Duration, err error) {
	t.Helper()
	h.mu.Lock()
	h.checked, h.most, h.late = nil, 0, 0
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(core.WithExplicitPlay(t.Context()), 18*time.Second)
	defer cancel()
	if language {
		ctx, _ = core.WithAudioSearch(ctx, nil)
	}
	start := time.Now()
	res, err = s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	took = time.Since(start)
	synctest.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()
	return res, h.checked, h.most, took, err
}

// A check that reaches its own limit is not a viewer who left. Play goes on
// to the best copy that nothing speaks against.
func TestPlayGoesOnAfterHiddenCopiesReachTheirTimeLimit(t *testing.T) {
	for _, language := range []bool{false, true} {
		t.Run(fmt.Sprintf("language=%v", language), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := &copyHealth{copies: map[string]copyState{
					"source00": {after: time.Minute, hidden: true},
					"source01": {after: time.Minute, hidden: true},
					"source02": {after: time.Minute},
				}}
				s := New(&fakeIndexer{releases: continuationReleases(3)}, h, nil, testCfg(), Options{HealthTTL: -1})
				defer s.Close()
				res, _, _, _, err := h.press(t, s, language)
				if err != nil {
					t.Fatalf("Play stopped although a copy could be opened: %v", err)
				}
				assertUnverifiedPlay(t, s, res, "source02")
			})
		})
	}
}

// manyCopies lists n copies of one title, best first. They are either one
// upload posted again and again, or 13 uploads posted ten times each.
func manyCopies(n int, reposts bool) []core.Release {
	releases := continuationReleases(n)
	for i := range releases {
		id := fmt.Sprintf("copy%03d", i)
		releases[i].ID, releases[i].GUID = id, id
		releases[i].NZBURL = "https://indexer.invalid/" + id
		if !reposts {
			for range i / 10 {
				releases[i].Size = releases[i].Size * 7 / 8
			}
		}
	}
	return releases
}

func damagedCopies(n int, state func(i int) copyState) map[string]copyState {
	copies := make(map[string]copyState, n)
	for i := range n {
		copies[fmt.Sprintf("copy%03d", i)] = state(i)
	}
	return copies
}

func played(res *core.Resolution) string {
	if res == nil {
		return "nothing"
	}
	return res.Release.ID
}

func eachWayToPlay(t *testing.T, run func(t *testing.T, reposts, language bool)) {
	for _, reposts := range []bool{false, true} {
		for _, language := range []bool{false, true} {
			t.Run(fmt.Sprintf("reposts=%v,language=%v", reposts, language), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { run(t, reposts, language) })
			})
		}
	}
}

// With a preferred audio language, as nearly every Play has one, copies wait
// in line. Once the first one has failed, the next ones run three at a time,
// whether they are the same upload or not. After 14 downloads they wait for
// each other again.
func TestDamagedCopiesShareThreePlaces(t *testing.T) {
	for _, c := range []struct {
		bad  int
		each time.Duration
	}{{12, 1500 * time.Millisecond}, {20, 300 * time.Millisecond}} {
		for _, reposts := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d bad copies, reposts=%v", c.bad, reposts), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := &copyHealth{copies: damagedCopies(c.bad, func(int) copyState {
						return copyState{after: c.each, err: core.ErrArticleMissing}
					})}
					s := New(&fakeIndexer{releases: manyCopies(130, reposts)}, h, nil, testCfg(), Options{HealthTTL: -1})
					defer s.Close()
					res, checked, most, took, err := h.press(t, s, true)
					t.Logf("%s after %s with %d checks, %d at once", played(res), took, len(checked), most)
					if err != nil || res.Release.ID < fmt.Sprintf("copy%03d", c.bad) || took > 10*time.Second {
						t.Fatalf("Play = %s, %v after %s; want a fine copy sooner", played(res), err, took)
					}
					if most != 3 || h.late > 1 {
						t.Fatalf("%d checks at once, %d after %d downloads; want 3 and 1", most, h.late, core.SharedPlayDownloads)
					}
				})
			})
		}
	}
}

// Damaged copies of a second upload share the places too while only a lower
// quality is left behind them.
func TestSecondUploadSharesPlacesAheadOfLowerQuality(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		releases := manyCopies(40, true)
		releases[0].Size *= 2 // an upload of its own
		for i := 25; i < len(releases); i++ {
			releases[i].Name = "The.Signal.1999.720p.WEB-DL.H.264.AAC-GRP"
			releases[i].Size /= 3
		}
		h := &copyHealth{copies: damagedCopies(12, func(int) copyState {
			return copyState{after: 2 * time.Second, err: core.ErrArticleMissing}
		})}
		s := New(&fakeIndexer{releases: releases}, h, nil, testCfg(), Options{HealthTTL: -1})
		defer s.Close()
		res, _, most, took, err := h.press(t, s, true)
		if err != nil || res.Release.ID < "copy012" || res.Release.ID >= "copy025" || most != 3 {
			t.Fatalf("Play = %s, %v after %s with %d checks at once; want a fine copy of the better quality", played(res), err, took, most)
		}
	})
}

// A title whose first copy is fine costs one check, or as many as the wait
// for a slow answer started before.
func TestFineCopiesCostNoMoreChecks(t *testing.T) {
	eachWayToPlay(t, func(t *testing.T, reposts, language bool) {
		for _, after := range []time.Duration{100 * time.Millisecond, 900 * time.Millisecond} {
			h := &copyHealth{copies: damagedCopies(130, func(int) copyState { return copyState{after: after} })}
			s := New(&fakeIndexer{releases: manyCopies(130, reposts)}, h, nil, testCfg(), Options{HealthTTL: -1})
			res, checked, most, took, err := h.press(t, s, language)
			s.Close()
			want := 1
			if after > coldPlayGrabDelay && !language {
				want = 3
			}
			if err != nil || res.Release.ID != "copy000" || len(checked) != want || most != want || took != after {
				t.Fatalf("answer after %s: Play = %s, %v after %s with checks %v; want copy000 with %d", after, played(res), err, took, checked, want)
			}
		}
	})
}

// Only copies on the news servers share the places. Torrents and add-on links
// still open one after another when the viewer prefers an audio language.
func TestTorrentsStayInLineAfterDamagedCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		releases := manyCopies(6, true)
		h := &copyHealth{copies: damagedCopies(6, func(int) copyState {
			return copyState{after: time.Second, err: core.ErrNotCached}
		})}
		h.copies["copy000"] = copyState{after: time.Second, err: core.ErrArticleMissing}
		for i := 1; i < len(releases); i++ {
			releases[i].Protocol, releases[i].InfoHash = core.ProtocolTorrent, fmt.Sprintf("%040x", i)
			releases[i].Size += int64(i) << 32
		}
		releases[0].Size += 1 << 40
		s := New(&fakeIndexer{releases: releases}, h, nil, testCfg(), Options{HealthTTL: -1})
		defer s.Close()
		if _, checked, most, _, _ := h.press(t, s, true); most != 1 || len(checked) < 2 {
			t.Fatalf("%d checks at once in %v, want one after another", most, checked)
		}
	})
}

// A copy that is only slow keeps its quality: the copies of a lower quality
// wait until the better ones are settled, also once a copy has failed.
func TestSlowCopyStaysAheadOfLowerQuality(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		releases := manyCopies(12, true)
		for i := 4; i < len(releases); i++ {
			releases[i].Name = "The.Signal.1999.720p.WEB-DL.H.264.AAC-GRP"
			releases[i].Size /= 3
		}
		releases[0].Size *= 2 // an upload of its own
		h := &copyHealth{copies: damagedCopies(4, func(int) copyState { return copyState{err: core.ErrArticleMissing} })}
		h.copies["copy001"] = copyState{after: 9 * time.Second}
		s := New(&fakeIndexer{releases: releases}, h, nil, testCfg(), Options{HealthTTL: -1})
		defer s.Close()
		for press := range 3 {
			res, checked, _, _, err := h.press(t, s, true)
			if err != nil || res.Release.ID != "copy001" {
				t.Fatalf("press %d: Play = %s, %v with checks %v; want the slow copy", press+1, played(res), err, checked)
			}
			time.Sleep(time.Second)
		}
	})
}
