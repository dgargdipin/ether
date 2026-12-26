package debrid

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// skipNamesService wires Real-Debrid first and TorBox second, with the
// owner's Real-Debrid name list.
func skipNamesService(t *testing.T, rd *realDebrid, tb *fakeProvider, cachedOnly bool, names []string, now *time.Time) *Service {
	t.Helper()
	cfg := config.Debrid{CachedOnly: cachedOnly, RemoveUncached: true, RealDebridSkipAddNames: names, Providers: []config.DebridProvider{
		{ID: "rd", Name: "Real-Debrid", Kind: "realdebrid", APIKey: testKey, Priority: 0, Enabled: true},
		{ID: "tb", Name: "TorBox", Kind: "torbox", APIKey: "k", Priority: 1, Enabled: true}}}
	return NewService(cfg, Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return *now },
		NewProvider: func(c config.DebridProvider, _ ProviderOptions) (Provider, error) {
			if c.ID == "tb" {
				return tb, nil
			}
			return rd, nil
		}})
}

func skipServedBy(t *testing.T, b []byte, err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	p, derr := DecodePayload(b)
	if derr != nil {
		t.Fatal(derr)
	}
	return p.Provider
}

// A release whose name contains an entry of the list is not added to
// Real-Debrid: it goes to the next account, Real-Debrid is not asked, and
// nothing is remembered about the hash there.
func TestRealDebridSkipAddNamesFailsOver(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := hashN(41)
	f, rd := newRefusingRD(t)
	tb := newFakeProvider("torbox", newMediaServer(t, 1<<10), movieFiles(1<<30))
	tb.cached[h] = true
	svc := skipNamesService(t, rd, tb, true, []string{"  web-dl "}, &now)

	rel := core.Release{ID: "r1", Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: h}
	b, err := svc.Acquire(t.Context(), rel)
	if got := skipServedBy(t, b, err); got != "tb" {
		t.Fatalf("served by %q, want tb", got)
	}
	if n := f.addCount(h); n != 0 {
		t.Fatalf("Real-Debrid asked to add %d times", n)
	}
	if got := rd.pace.answer(t.Context(), answerKey{hash: h}, time.Now()); got.verdict != "" {
		t.Fatalf("skipped add recorded verdict %q", got.verdict)
	}
	if st := svc.Stats()[0]; st.Blocked != 0 || st.Failures != 0 {
		t.Fatalf("Real-Debrid stats %+v", st)
	}
}

// With only Real-Debrid configured, a skipped release reads as not cached,
// the same answer a remembered decline gives.
func TestRealDebridSkipAddNamesSameReasonAsRememberedDecline(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	hSkip, hDeclined := hashN(42), hashN(43)
	f, rd := newRefusingRD(t, hDeclined)
	cfg := config.Debrid{CachedOnly: true, RealDebridSkipAddNames: []string{"webrip"}, Providers: []config.DebridProvider{
		{ID: "rd", Name: "Real-Debrid", Kind: "realdebrid", APIKey: testKey, Enabled: true}}}
	svc := NewService(cfg, Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return now },
		NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return rd, nil }})

	declined := core.Release{ID: "d", Name: "Show.S01E01.1080p.WEB.H265-GRP", Protocol: core.ProtocolTorrent, InfoHash: hDeclined}
	if _, err := svc.Acquire(t.Context(), declined); !errors.Is(err, core.ErrNotCached) || !errors.Is(err, ErrBlocked) {
		t.Fatalf("first decline: %v", err)
	}
	declined.ID = "d2"
	_, remembered := svc.Acquire(t.Context(), declined) // answered from the remembered verdict
	if f.addCount(hDeclined) != 1 {
		t.Fatalf("remembered decline asked again: %d adds", f.addCount(hDeclined))
	}
	skipped := core.Release{ID: "s", Name: "Show.S01E02.1080p.webrip.x264-GRP", Protocol: core.ProtocolTorrent, InfoHash: hSkip}
	_, err := svc.Acquire(t.Context(), skipped)
	if f.addCount(hSkip) != 0 {
		t.Fatalf("skipped release added %d times", f.addCount(hSkip))
	}
	for _, target := range []error{core.ErrNotCached, ErrBlocked, ErrBlockedHash} {
		if errors.Is(err, target) != errors.Is(remembered, target) {
			t.Fatalf("errors.Is(%v): skipped %v, remembered %v", target, err, remembered)
		}
	}
	// The history shows the list as the reason, not a provider block.
	if msg := err.Error(); !strings.Contains(msg, "skipped by your Real-Debrid name list") || strings.Contains(msg, "blocked by the provider") {
		t.Fatalf("skip reason %q", msg)
	}
}

// The history line names the account once, whether the skip came from a
// play or a download request.
func TestRealDebridSkipAddNamesHistoryNamesAccountOnce(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	hSkip := hashN(44)
	_, rd := newRefusingRD(t)
	cfg := config.Debrid{RealDebridSkipAddNames: []string{"webrip"}, Providers: []config.DebridProvider{
		{ID: "rd", Name: "Real-Debrid", Kind: "realdebrid", APIKey: testKey, Enabled: true}}}
	svc := NewService(cfg, Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return now },
		NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return rd, nil }})
	rel := core.Release{ID: "s", Name: "Show.S01E02.1080p.webrip.x264-GRP", Protocol: core.ProtocolTorrent, InfoHash: hSkip}
	_, queued := svc.QueueDownload(t.Context(), rel)
	cfg.CachedOnly = true
	svc.UpdateConfig(cfg)
	rel.ID = "s2"
	_, played := svc.Acquire(t.Context(), rel)
	for name, err := range map[string]error{"QueueDownload": queued, "Acquire": played} {
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		msg := err.Error()
		if !strings.Contains(msg, "Real-Debrid: skipped by your Real-Debrid name list") || strings.Count(msg, "Real-Debrid: ") != 1 {
			t.Errorf("%s history %q", name, msg)
		}
	}
}

// Names that contain no entry, and an empty list, add as before.
func TestRealDebridSkipAddNamesNoMatchAddsAsBefore(t *testing.T) {
	for name, names := range map[string][]string{
		"empty":     nil,
		"no match":  {"WEBRip", "BluRay.x264"},
		"separator": {"WEB.DL"}, // matched as written: WEB-DL does not contain WEB.DL
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Unix(1_800_000_000, 0)
			h := hashN(44)
			f, rd := newRefusingRD(t)
			tb := newFakeProvider("torbox", newMediaServer(t, 1<<10), movieFiles(1<<30))
			tb.cached[h] = true
			svc := skipNamesService(t, rd, tb, true, names, &now)
			rel := core.Release{ID: "r1", Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: h}
			b, err := svc.Acquire(t.Context(), rel)
			if got := skipServedBy(t, b, err); got != "rd" {
				t.Fatalf("served by %q, want rd", got)
			}
			if n := f.addCount(h); n != 1 {
				t.Fatalf("Real-Debrid adds %d, want 1", n)
			}
		})
	}
}

// An entry with capitals matches only as written, so a name in another
// capitalization is still added to Real-Debrid.
func TestRealDebridSkipAddNamesExactCaseEntryAddsOtherCase(t *testing.T) {
	for _, relName := range []string{"Movie.2024.1080p.web-dl-GRP", "Movie.2024.1080p.WEB.h264-GRP"} {
		t.Run(relName, func(t *testing.T) {
			now := time.Unix(1_800_000_000, 0)
			h := hashN(50)
			f, rd := newRefusingRD(t)
			tb := newFakeProvider("torbox", newMediaServer(t, 1<<10), movieFiles(1<<30))
			tb.cached[h] = true
			svc := skipNamesService(t, rd, tb, true, []string{"WEB-DL", "WEB.H264"}, &now)
			rel := core.Release{ID: "r1", Name: relName, Protocol: core.ProtocolTorrent, InfoHash: h}
			b, err := svc.Acquire(t.Context(), rel)
			if got := skipServedBy(t, b, err); got != "rd" {
				t.Fatalf("served by %q, want rd", got)
			}
			if n := f.addCount(h); n != 1 {
				t.Fatalf("Real-Debrid adds %d, want 1", n)
			}
		})
	}
}

// A torrent already on the account still plays from Real-Debrid after its
// name is added to the list: the list applies to adds only.
func TestRealDebridSkipAddNamesKeepsTorrentOnAccount(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := hashN(45)
	f, rd := newRefusingRD(t)
	tb := newFakeProvider("torbox", newMediaServer(t, 1<<10), movieFiles(1<<30))
	tb.cached[h] = true
	svc := skipNamesService(t, rd, tb, true, nil, &now)
	rel := core.Release{ID: "r1", Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: h}
	b, err := svc.Acquire(t.Context(), rel)
	if got := skipServedBy(t, b, err); got != "rd" {
		t.Fatalf("first play served by %q, want rd", got)
	}

	cfg := svc.Config()
	cfg.RealDebridSkipAddNames = []string{"WEB-DL"}
	svc.UpdateConfig(cfg)
	now = now.Add(time.Minute)
	rel.ID = "r2" // no stored payload: the account is asked again
	b, err = svc.Acquire(t.Context(), rel)
	if got := skipServedBy(t, b, err); got != "rd" {
		t.Fatalf("torrent on the account served by %q, want rd", got)
	}
	if n := f.addCount(h); n != 1 {
		t.Fatalf("Real-Debrid adds %d, want the first one only", n)
	}
	if tb.adds != 0 {
		t.Fatalf("TorBox adds %d", tb.adds)
	}
}

// A skipped add is not a decline: the next real decline on the account is
// still the first of a streak, so it records its verdict and starts a short wait.
func TestRealDebridSkipAddNamesDoesNotAdvanceDeclineStreak(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	hSkip, hDeclined, hNext := hashN(46), hashN(47), hashN(48)
	f, rd := newRefusingRD(t, hSkip, hDeclined)
	tb := newFakeProvider("torbox", newMediaServer(t, 1<<10), movieFiles(1<<30))
	tb.cached[hSkip], tb.cached[hDeclined], tb.cached[hNext] = true, true, true
	svc := skipNamesService(t, rd, tb, true, []string{"web-dl"}, &now)
	rd.pace.configureRDAdds(time.Millisecond, []time.Duration{time.Hour})
	clock := newRDTestClock(rd.pace)

	play := func(id, name, hash, want string) {
		t.Helper()
		b, err := svc.Acquire(t.Context(), core.Release{ID: id, Name: name, Protocol: core.ProtocolTorrent, InfoHash: hash})
		if got := skipServedBy(t, b, err); got != want {
			t.Fatalf("%s served by %q, want %q", id, got, want)
		}
	}
	play("skipped", "Movie.2024.1080p.WEB-DL-GRP", hSkip, "tb")
	play("declined", "Movie.2024.1080p.BluRay.x265-GRP", hDeclined, "tb")
	clock.set(clock.now().Add(time.Hour))
	play("next", "Other.2024.1080p.BluRay.x265-GRP", hNext, "rd")
	if f.addCount(hSkip) != 0 || f.addCount(hDeclined) != 1 || f.addCount(hNext) != 1 {
		t.Fatalf("Real-Debrid adds skip=%d declined=%d next=%d", f.addCount(hSkip), f.addCount(hDeclined), f.addCount(hNext))
	}
	if got := rd.pace.answer(t.Context(), answerKey{hash: hDeclined}, time.Now()); got.verdict != answerBlockedHash {
		t.Fatalf("first real decline verdict = %q, want %q", got.verdict, answerBlockedHash)
	}
}

// An uncached download request (cached-only off) skips Real-Debrid for a
// listed name too, and goes to the next account.
func TestRealDebridSkipAddNamesQueueDownload(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := hashN(49)
	f, rd := newRefusingRD(t)
	tb := newFakeProvider("torbox", newMediaServer(t, 1<<10), movieFiles(1<<30))
	svc := skipNamesService(t, rd, tb, false, []string{"WEB-DL"}, &now)
	rel := core.Release{ID: "r1", Name: "Movie.2024.1080p.WEB-DL-GRP", Protocol: core.ProtocolTorrent, InfoHash: h}
	_, err := svc.QueueDownload(t.Context(), rel)
	if !errors.Is(err, core.ErrDownloadQueued) {
		t.Fatalf("QueueDownload: %v", err)
	}
	if n := f.addCount(h); n != 0 {
		t.Fatalf("Real-Debrid adds %d", n)
	}
	if tb.adds != 1 {
		t.Fatalf("TorBox adds %d, want 1", tb.adds)
	}
}

// The list is enforced at the add request itself: however acquireOn found
// the account (nothing remembered, a remembered torrent that is gone, or a
// reconciliation record that expires before Real-Debrid reads it again),
// a listed name never sends POST /torrents/addMagnet and stores no verdict.
func TestRealDebridSkipAddNamesHoldsAtAddRequest(t *testing.T) {
	for _, scenario := range []string{"cold", "stale", "expiring-reconciliation"} {
		t.Run(scenario, func(t *testing.T) {
			start := time.Now()
			tick := 0
			opts := fastOpts("https://example.invalid")
			opts.Now = func() time.Time {
				tick++
				return start.Add(time.Duration(tick) * time.Millisecond)
			}
			var requests []string
			opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				status, body := 400, "{}"
				switch r.URL.Path {
				case "/torrents":
					status, body = 200, "[]"
				case "/torrents/info/stale":
					status = 404
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
			})}
			rd := newRealDebrid(testKey, opts)
			svc := refusalService(t, rd, nil, true, &start)
			cfg := svc.Config()
			cfg.RealDebridSkipAddNames = []string{"match"}
			svc.UpdateConfig(cfg)
			ctx := t.Context()
			base := Payload{InfoHash: testHash, Release: "movie.MATCH", Magnet: bareMagnet(testHash)}
			switch scenario {
			case "expiring-reconciliation":
				rd.pace.writeAnswer(ctx, answerKey{hash: testHash}, learnedAnswer{verdict: answerReconcile, expires: start.Add(2 * time.Millisecond)}, start)
			case "stale":
				base.TorrentID = "stale"
			}
			_, err := svc.acquireOn(ctx, svc.active()[0], base, func(files []File) (File, error) { return ChooseFile(files, nil) }, false, false)
			if !errors.Is(err, errAddNameSkipped) || !errors.Is(err, ErrBlockedHash) || !errors.Is(err, core.ErrNotCached) {
				t.Fatalf("err = %v, want a name skip", err)
			}
			if slices.Contains(requests, "POST /torrents/addMagnet") {
				t.Fatalf("listed name sent an add: %v", requests)
			}
			if got := rd.pace.answer(ctx, answerKey{hash: testHash}, start.Add(time.Second)); got.verdict == answerBlockedHash {
				t.Fatal("name skip stored a blocked verdict")
			}
		})
	}
}

// A torrent another node already added is reused even when its name is on
// the list: the list stops only a new add.
func TestRealDebridSkipAddNamesReusesClusterTorrent(t *testing.T) {
	for _, names := range [][]string{{"movie"}, nil} {
		f, rd := newRefusingRD(t)
		cfg := config.Debrid{CachedOnly: true, RealDebridSkipAddNames: names, Providers: []config.DebridProvider{
			{ID: "rd", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true}}}
		svc := NewService(cfg, Options{DB: sharedDB(t), NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return rd, nil }})
		svc.SetCluster(clusterbus.NewHub().Node("reader"))
		t.Cleanup(func() { svc.SetCluster(nil) })
		svc.setKnown(t.Context(), "rd", testHash, "T"+testHash, true)
		b, err := svc.Acquire(t.Context(), core.Release{ID: "r", Name: "Movie.2024", InfoHash: testHash, Protocol: core.ProtocolTorrent})
		if got := skipServedBy(t, b, err); got != "rd" {
			t.Fatalf("list %v: served by %q, want rd", names, got)
		}
		if n := f.addCount(testHash); n != 0 {
			t.Fatalf("list %v: %d adds, want the shared torrent reused", names, n)
		}
	}
}
