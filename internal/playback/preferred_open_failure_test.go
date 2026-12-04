package playback

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

type openFailureNote struct {
	release, reason string
	rejected        bool
}

// openFailurePins is preferenceResolver whose resolutions of the selected
// release say that the resolve selected the owner's preference, as the real
// resolver does, plus a record of what playback reported and rejected.
type openFailurePins struct {
	*preferenceResolver
	selected string
	noteMu   sync.Mutex
	notes    []openFailureNote
	rejects  []string
}

func (r *openFailurePins) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	res, err := r.preferenceResolver.Resolve(ctx, req)
	if err == nil && res.Release.ID == r.selected {
		res.PreferenceUsed = r.selected
	}
	return res, err
}

func (r *openFailurePins) NotePreferredOpenFailure(_ context.Context, _ core.ResolveRequest, release, reason string, rejected bool) {
	r.noteMu.Lock()
	r.notes = append(r.notes, openFailureNote{release, reason, rejected})
	r.noteMu.Unlock()
}

func (r *openFailurePins) RejectRelease(_ context.Context, _ core.RatingKey, rel core.Release) error {
	r.noteMu.Lock()
	r.rejects = append(r.rejects, rel.ID)
	r.noteMu.Unlock()
	return nil
}

// LocalReleaseBlocked is the resolver's in-memory blocklist, which markBad
// fills.
func (r *openFailurePins) LocalReleaseBlocked(id string) bool {
	return r.Resolver.(*fakeResolver).isBad(id)
}

func (r *openFailurePins) noted() []openFailureNote {
	r.noteMu.Lock()
	defer r.noteMu.Unlock()
	return append([]openFailureNote(nil), r.notes...)
}

func (r *openFailurePins) rejected() []string {
	r.noteMu.Lock()
	defer r.noteMu.Unlock()
	return append([]string(nil), r.rejects...)
}

// selectPreference makes A the owner's preference, selected by the resolve.
func selectPreference(h *harness) *openFailurePins {
	pins := &openFailurePins{preferenceResolver: &preferenceResolver{Resolver: h.resolver}, selected: "A"}
	pins.set("", "A", true)
	h.m.deps.Resolver = pins
	return pins
}

// transientOpenError is a provider outage carrying a credential in its text.
var transientOpenError = fmt.Errorf("debrid unrestrict https://debrid.invalid/link?apikey=SECRET123: %w", core.ErrSourceUnavailable)

func openFailureHarness(t *testing.T, openErr error) (*harness, *openFailurePins) {
	t.Helper()
	a := mkv("A", 4<<20, time.Minute)
	a.OpenErr = openErr
	h := newHarness(t, []*fakeRelease{a, mkv("B", 6<<20, time.Minute)}, []string{"A", "B"})
	return h, selectPreference(h)
}

func playsB(t *testing.T, h *harness, client string) {
	t.Helper()
	ps, err := h.m.Prepare(t.Context(), owner, movieKey, defaultCaps(client))
	if err != nil || h.m.lookup(ps.ID).current().releaseID() != "B" {
		t.Fatalf("session did not fall back to B: %+v %v", ps, err)
	}
}

func onlyNote(t *testing.T, pins *openFailurePins, rejected bool) openFailureNote {
	t.Helper()
	notes := pins.noted()
	if len(notes) != 1 || notes[0].release != "A" || notes[0].rejected != rejected || notes[0].reason == "" {
		t.Fatalf("reported %+v, want one report for A (rejected %v)", notes, rejected)
	}
	return notes[0]
}

// A validated preference that fails to open falls back as before and is
// reported as unavailable, with the owner-safe text. A transient failure is
// not a verdict on the release: it is not marked bad.
func TestPreferredOpenFailureNotesPin(t *testing.T) {
	h, pins := openFailureHarness(t, transientOpenError)
	playsB(t, h, "prefer")
	note := onlyNote(t, pins, false)
	if strings.Contains(note.reason, "SECRET123") || !strings.Contains(note.reason, "Release.A") {
		t.Fatalf("reported reason is not the owner-safe cause: %q", note.reason)
	}
	if h.resolver.isBad("A") {
		t.Fatal("a transient open failure marked the preference bad")
	}
}

// Content that is not this title (a pack without the requested episode)
// and a runtime that does not match the title are rejections.
func TestPreferredOpenRejectionNotesPin(t *testing.T) {
	t.Run("wrong content", func(t *testing.T) {
		h, pins := openFailureHarness(t, fmt.Errorf("open A: %w", core.ErrWrongContent))
		playsB(t, h, "wrong")
		onlyNote(t, pins, true)
	})
	t.Run("runtime", func(t *testing.T) {
		h := newHarness(t, []*fakeRelease{mkv("B", 6<<20, time.Minute), mkv("A", 4<<20, 40*time.Minute)}, []string{"A", "B"})
		pins := selectPreference(h)
		playsB(t, h, "reject")
		if note := onlyNote(t, pins, true); !strings.Contains(note.reason, "runtime") {
			t.Fatalf("reason %q", note.reason)
		}
		if h.resolver.isBad("A") {
			t.Fatal("a title rejection blocklisted the preference")
		}
	})
}

// deferredHarness offers the preference A, whose runtime mismatch is held
// back, and B, which matches the title.
func deferredHarness(t *testing.T, b *fakeRelease) (*harness, *openFailurePins) {
	t.Helper()
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, 85*time.Minute), b}, []string{"A", "B"})
	h.catalog.titles[movieKey] = &core.Title{Key: movieKey, Type: core.TypeMovie, Title: "Runner", Year: 2026, Runtime: 98 * time.Minute}
	h.m.deps.Catalog = &namesakeCatalog{fakeCatalog: h.catalog, namesakes: map[core.RatingKey]bool{movieKey: true}}
	return h, selectPreference(h)
}

// consensusHarness offers the preference A, whose runtime disagrees with
// every other candidate, and the given alternates, which agree with each
// other on a runtime the catalogue has wrong.
func consensusHarness(t *testing.T, alternates ...string) (*harness, *openFailurePins) {
	t.Helper()
	actual := 97*time.Minute + 56*time.Second
	rels := []*fakeRelease{mkv("A", 100_000, 60*time.Minute)}
	for _, id := range alternates {
		rels = append(rels, mkv(id, 100_000, actual))
	}
	h := newHarness(t, rels, append([]string{"A"}, alternates...))
	h.catalog.titles[movieKey] = &core.Title{Key: movieKey, Type: core.TypeMovie, Title: "The Runner", Year: 2026, Runtime: 86 * time.Minute}
	h.m.deps.Catalog = &namesakeCatalog{fakeCatalog: h.catalog, namesakes: map[core.RatingKey]bool{movieKey: true}}
	return h, selectPreference(h)
}

// A runtime mismatch of the preference held back while other candidates
// were probed is reported as rejected, once, when the rejection becomes
// final: the next release matches the title (the pending commit), or the
// alternates outvote the catalogue runtime (two votes: the held fallback
// adopted after the last candidate; three: consensus reached while probing).
func TestPreferredDeferredRejectionNotesPin(t *testing.T) {
	t.Run("pending commit", func(t *testing.T) {
		h, pins := deferredHarness(t, mkv("B", 100_000, 98*time.Minute))
		playsB(t, h, "deferred")
		onlyNote(t, pins, true)
	})
	for _, tc := range []struct {
		name       string
		alternates []string
	}{
		{"two votes", []string{"B", "C"}},
		{"three votes", []string{"B", "C", "D"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, pins := consensusHarness(t, tc.alternates...)
			ps, err := h.m.Prepare(t.Context(), owner, movieKey, defaultCaps("consensus"))
			if err != nil {
				t.Fatal(err)
			}
			if id := h.m.lookup(ps.ID).current().releaseID(); id == "A" {
				t.Fatalf("session played the disagreeing preference")
			}
			onlyNote(t, pins, true)
		})
	}
}

// cancellingRejects cancels the open while the runtime rejection is stored,
// as a viewer leaving at that moment does.
type cancellingRejects struct {
	*openFailurePins
	cancel context.CancelFunc
}

func (r cancellingRejects) RejectRelease(context.Context, core.RatingKey, core.Release) error {
	r.cancel()
	return nil
}

func openSession(t *testing.T, h *harness, client string) (*session, core.QualityProfile) {
	t.Helper()
	caps := defaultCaps(client)
	id := identity{userID: owner.ID, clientID: caps.ClientID, key: movieKey, surface: h.m.playbackSurface(string(caps.Protocol))}
	profile := h.m.selectProfile(caps, owner, movieKey)
	s := newSession(randomID(16), id, owner, caps, h.catalog.titles[movieKey], profileKey(profile), h.m.now())
	t.Cleanup(s.sources.seal)
	t.Cleanup(s.stopCancel)
	return s, profile
}

// Control: a held-back rejection of the preference is reported only while
// its open is live: not when the open was cancelled while the rejection was
// stored (the pending commit and both consensus paths), and not once the
// prepare deadline passed.
func TestPreferredRejectionNeedsLiveOpen(t *testing.T) {
	cancelled := func(t *testing.T, h *harness, pins *openFailurePins) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		h.m.deps.Resolver = cancellingRejects{openFailurePins: pins, cancel: cancel}
		s, profile := openSession(t, h, "cancel")
		if g, err := h.m.openInitial(ctx, s, profile); err == nil && g != nil {
			h.m.dropGeneration(g)
		}
		if ctx.Err() == nil {
			t.Fatal("fixture: the open was not cancelled")
		}
		if notes := pins.noted(); len(notes) != 0 {
			t.Fatalf("reported after the open was cancelled: %+v", notes)
		}
	}
	t.Run("cancelled during the pending commit", func(t *testing.T) {
		h, pins := deferredHarness(t, mkv("B", 100_000, 98*time.Minute))
		cancelled(t, h, pins)
	})
	t.Run("cancelled during two-vote consensus", func(t *testing.T) {
		h, pins := consensusHarness(t, "B", "C")
		cancelled(t, h, pins)
	})
	t.Run("cancelled during three-vote consensus", func(t *testing.T) {
		h, pins := consensusHarness(t, "B", "C", "D")
		cancelled(t, h, pins)
	})
	t.Run("prepare deadline passed", func(t *testing.T) {
		b := mkv("B", 100_000, 98*time.Minute)
		b.ReadDelay = time.Second
		h, pins := deferredHarness(t, b)
		s, profile := openSession(t, h, "deadline")
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		if g, err := h.m.openInitial(ctx, s, profile); err == nil && g != nil {
			h.m.dropGeneration(g)
		}
		if ctx.Err() == nil {
			t.Fatal("fixture: the open finished before its deadline")
		}
		if notes := pins.noted(); len(notes) != 0 {
			t.Fatalf("reported after the prepare deadline: %+v", notes)
		}
	})
}

// Control: a warm-up (here the play-intent metadata probe, which walks the
// candidates) that reaches the three-vote consensus rejecting the
// preference reports nothing; only a Play does.
func TestPrewarmReportsNoPreferredRejection(t *testing.T) {
	h, pins := consensusHarness(t, "B", "C", "D")
	caps := defaultCaps("warm")
	if err := h.m.ProbePlayMetadata(t.Context(), owner, movieKey, caps); err != nil {
		t.Fatal(err)
	}
	waitWarm(t, h, owner.ID, caps.ClientID, movieKey)
	updated := h.m.deps.Catalog.(*namesakeCatalog).updated[movieKey]
	if got := pins.rejected(); len(got) != 1 || got[0] != "A" || updated == 0 {
		t.Fatalf("fixture: the warm-up did not reject the preference by consensus: %v (runtime %v)", got, updated)
	}
	if notes := pins.noted(); len(notes) != 0 {
		t.Fatalf("warm-up reported: %+v", notes)
	}
}

// noteForwardingPins is realPinResolver whose resolutions of the selected
// release say that the resolve selected the preference, forwarding open
// failures to the real pin store.
type noteForwardingPins struct {
	realPinResolver
	selected string
}

func (r noteForwardingPins) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	res, err := r.fakeResolver.Resolve(ctx, req)
	if err == nil && res.Release.ID == r.selected {
		res.PreferenceUsed = r.selected
	}
	return res, err
}

func (r noteForwardingPins) NotePreferredOpenFailure(ctx context.Context, req core.ResolveRequest, release, reason string, rejected bool) {
	if n, ok := any(r.pins).(interface {
		NotePreferredOpenFailure(context.Context, core.ResolveRequest, string, string, bool)
	}); ok {
		n.NotePreferredOpenFailure(ctx, req, release, reason, rejected)
	}
}

// End to end with the real pin store: after the selected preference fails
// to open, the pin no longer reads as playing, on this node or a peer.
func TestPreferredOpenFailureReachesPin(t *testing.T) {
	a := mkv("A", 4<<20, time.Minute)
	a.OpenErr = transientOpenError
	h := newHarness(t, []*fakeRelease{a, mkv("B", 6<<20, time.Minute)}, []string{"A", "B"})
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := resolver.New(nil, nil, db, config.Defaults(t.TempDir()), resolver.Options{})
	t.Cleanup(func() { svc.Close() })
	if _, err := svc.PinWithFallback(context.Background(), movieKey, "", core.Release{ID: "A", Name: "Release.A"}, "", true); err != nil {
		t.Fatal(err)
	}
	h.m.deps.Resolver = noteForwardingPins{realPinResolver{fakeResolver: h.resolver, pins: svc}, "A"}
	playsB(t, h, "prefer")
	eventually(t, "the open failure is stored", func() bool {
		var status string
		return db.QueryRow(`SELECT last_status FROM resolver_pins WHERE rating_key=?`, int64(movieKey)).Scan(&status) == nil && status == string(resolver.PinUnavailable)
	})
	peer := resolver.New(nil, nil, db, config.Defaults(t.TempDir()), resolver.Options{})
	t.Cleanup(func() { peer.Close() })
	for name, s := range map[string]*resolver.Service{"node": svc, "peer": peer} {
		p, _ := s.PinFor(movieKey)
		if p.LastStatus != resolver.PinUnavailable || p.LastReason == "" || strings.Contains(p.LastReason, "SECRET123") {
			t.Fatalf("%s pin after the preference failed to open: status %q reason %q", name, p.LastStatus, p.LastReason)
		}
	}
}

// A preference the resolve selected after a viewer's own choice failed to
// open is reported, although the viewer choice hides it from
// PreferredRelease; the viewer's release is not.
func TestPreferredOpenFailureBehindViewerChoice(t *testing.T) {
	v := mkv("V", 5<<20, time.Minute)
	v.OpenErr = transientOpenError
	a := mkv("A", 4<<20, time.Minute)
	a.OpenErr = transientOpenError
	h := newHarness(t, []*fakeRelease{v, a, mkv("B", 6<<20, time.Minute)}, []string{"V", "A", "B"})
	svc := newRealPins(t, h, movieKey, "A")
	if err := svc.RecordViewerChoice(context.Background(), owner.ID, h.catalog.titles[movieKey], "", core.Release{ID: "V", Name: "Release.V"}, nil); err != nil {
		t.Fatal(err)
	}
	h.m.deps.Resolver = noteForwardingPins{realPinResolver{fakeResolver: h.resolver, pins: svc}, "A"}
	if id, _ := h.m.preferredRelease(&session{title: h.catalog.titles[movieKey], caps: defaultCaps("viewer"), user: *owner}); id != "" {
		t.Fatalf("fixture: the viewer choice does not hide the preference: %q", id)
	}
	playsB(t, h, "viewer")
	if p, _ := svc.PinFor(movieKey); p.LastStatus != resolver.PinUnavailable || !strings.Contains(p.LastReason, "Release.A") {
		t.Fatalf("pin after the preference failed to open behind a viewer choice: %+v", p)
	}
}

// Control: a ranked resolution of a release the owner made the preference
// while it opened is not reported; the resolve did not select it as the
// preference.
func TestPinnedMidOpenNotReported(t *testing.T) {
	h, pins := openFailureHarness(t, transientOpenError)
	pins.selected = ""
	playsB(t, h, "ranked")
	if id, _ := h.m.preferredRelease(&session{title: h.catalog.titles[movieKey], caps: defaultCaps("ranked"), user: *owner}); id != "A" {
		t.Fatalf("fixture: A is not the preference: %q", id)
	}
	if notes := pins.noted(); len(notes) != 0 {
		t.Fatalf("ranked release reported: %+v", notes)
	}
}

// Control: strict pins (the real pin store ignores the report), exact
// picks, permanent failures (already marked bad, which blocklists the pin)
// and offline originals that do not fit the device report nothing.
func TestPreferredOpenFailureControls(t *testing.T) {
	t.Run("strict pin", func(t *testing.T) {
		a := mkv("A", 4<<20, time.Minute)
		a.OpenErr = transientOpenError
		h := newHarness(t, []*fakeRelease{a, mkv("B", 6<<20, time.Minute)}, []string{"A", "B"})
		svc := newRealPins(t, h, movieKey, "A")
		if _, err := svc.Pin(context.Background(), movieKey, "", core.Release{ID: "A", Name: "Release.A"}, ""); err != nil {
			t.Fatal(err)
		}
		h.m.deps.Resolver = noteForwardingPins{realPinResolver{fakeResolver: h.resolver, pins: svc}, "A"}
		_, _ = h.m.Prepare(t.Context(), owner, movieKey, defaultCaps("strict"))
		if p, _ := svc.PinFor(movieKey); p.Fallback || p.LastStatus != "" {
			t.Fatalf("strict pin changed: %+v", p)
		}
	})
	t.Run("exact pick", func(t *testing.T) {
		h, pins := openFailureHarness(t, transientOpenError)
		if _, err := h.m.PrepareSurface(t.Context(), owner, movieKey, defaultCaps("exact"), "A", true); err == nil {
			t.Fatal("exact pick of an unreadable release played")
		}
		if notes := pins.noted(); len(notes) != 0 {
			t.Fatalf("exact pick reported: %+v", notes)
		}
	})
	t.Run("permanent failure", func(t *testing.T) {
		h, pins := openFailureHarness(t, core.ErrArticleMissing)
		playsB(t, h, "permanent")
		if notes := pins.noted(); len(notes) != 0 {
			t.Fatalf("permanent failure reported: %+v", notes)
		}
		if !h.resolver.isBad("A") {
			t.Fatal("permanent open failure no longer marks the release bad")
		}
	})
	t.Run("offline original", func(t *testing.T) {
		h, pins := openFailureHarness(t, nil)
		s, profile := openSession(t, h, "offline")
		s.offlineOriginal = func(info core.MediaInfo) bool { return info.Size != 4<<20 }
		g, err := h.m.openInitial(t.Context(), s, profile)
		if err != nil || g == nil || g.releaseID() != "B" {
			t.Fatalf("offline original: %v", err)
		}
		h.m.dropGeneration(g)
		if notes := pins.noted(); len(notes) != 0 {
			t.Fatalf("offline original reported: %+v", notes)
		}
	})
}

// Control: outcomes that say nothing about the preferred release report
// nothing: a cancellation wrapped inside a live request, a runtime check
// still waiting for other candidates, a probe without verified track facts,
// a rejection markBad already blocklisted, and an open on a closing session.
func TestPreferredOpenFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"wrapped cancellation", fmt.Errorf("read segment: %w", context.Canceled)},
		{"runtime check deferred", fmt.Errorf("probe A: %w", errRuntimeMismatchDeferred)},
		{"probe without verified tracks", fmt.Errorf("probe A: %w", frontend.ErrTrackSourceUnavailable)},
		{"rejected and marked bad", core.ErrReleaseRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, pins := openFailureHarness(t, tc.err)
			playsB(t, h, "classify")
			if notes := pins.noted(); len(notes) != 0 {
				t.Fatalf("reported %+v", notes)
			}
		})
	}
	t.Run("closing session", func(t *testing.T) {
		h, pins := openFailureHarness(t, transientOpenError)
		s, profile := openSession(t, h, "closing")
		s.closed = true
		if g, err := h.m.openInitial(t.Context(), s, profile); err == nil && g != nil {
			h.m.dropGeneration(g)
		}
		if notes := pins.noted(); len(notes) != 0 {
			t.Fatalf("closing session reported: %+v", notes)
		}
	})
}

// A detail-page probe (the Roku chapter probe) and a background analysis
// (live-TV act breaks) prepare without anyone pressing Play: neither an
// open failure nor a held-back rejection of the preference is reported.
func TestPreferredOpenFailureNotPlay(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  func(context.Context) context.Context
	}{
		{"detail", func(ctx context.Context) context.Context {
			return core.WithIndexerPurpose(ctx, core.IndexerPurposeDetail)
		}},
		{"background analysis", core.WithBackgroundAnalysis},
	} {
		t.Run(tc.name+"/open failure", func(t *testing.T) {
			h, pins := openFailureHarness(t, transientOpenError)
			if _, err := h.m.Prepare(tc.ctx(t.Context()), owner, movieKey, defaultCaps("probe")); err != nil {
				t.Fatal(err)
			}
			if notes := pins.noted(); len(notes) != 0 {
				t.Fatalf("reported %+v", notes)
			}
		})
		t.Run(tc.name+"/deferred rejection", func(t *testing.T) {
			h, pins := deferredHarness(t, mkv("B", 100_000, 98*time.Minute))
			if _, err := h.m.Prepare(tc.ctx(t.Context()), owner, movieKey, defaultCaps("probe")); err != nil {
				t.Fatal(err)
			}
			if rejects := pins.rejected(); len(rejects) != 1 || rejects[0] != "A" {
				t.Fatalf("runtime rejection not stored: %v", rejects)
			}
			if notes := pins.noted(); len(notes) != 0 {
				t.Fatalf("reported %+v", notes)
			}
		})
	}
}

// An Auto start that reuses the stored resume source of the preferred release
// reports its open failure on the pin, as a fresh resolve that selected it
// does.
func TestPreferredResumeOpenFailureNotesPin(t *testing.T) {
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	dir := t.TempDir()
	shared := func(h *harness, o *Options) {
		h.db = db
		h.dataDir = dir
		o.DataDir = dir
	}
	// The source is above the request's bitrate: the preference keeps it
	// without a fresh resolve.
	caps := defaultCaps("resume")
	caps.MaxBitrateKbps = 100
	h1 := newHarness(t, []*fakeRelease{mkv("A", 4<<20, time.Minute), mkv("B", 6<<20, time.Minute)}, []string{"A"}, shared)
	ps, err := h1.m.Prepare(context.Background(), owner, movieKey, caps)
	if err != nil || ps.Resolution.Release.ID != "A" {
		t.Fatalf("seed Prepare: %+v %v", ps, err)
	}
	h1.m.waitResumeSaves()
	h1.m.Stop(ps.ID)
	if err := h1.m.Close(); err != nil {
		t.Fatal(err)
	}

	a := mkv("A", 4<<20, time.Minute)
	a.OpenErr = transientOpenError
	h := newHarness(t, []*fakeRelease{a, mkv("B", 6<<20, time.Minute)}, []string{"A", "B"}, shared)
	pins := selectPreference(h)
	ps, err = h.m.Prepare(t.Context(), owner, movieKey, caps)
	if err != nil || h.m.lookup(ps.ID).current().releaseID() != "B" {
		t.Fatalf("session did not fall back to B: %+v %v", ps, err)
	}
	h.resolver.mu.Lock()
	n := len(h.resolver.prefers)
	h.resolver.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d resolves, want only the fallback after the stored source", n)
	}
	onlyNote(t, pins, false)
}
