package resolver

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

type preferredOpenFailureNoter interface {
	NotePreferredOpenFailure(context.Context, core.ResolveRequest, string, string, bool)
}

func openFailureNoter(t *testing.T, svc *Service) preferredOpenFailureNoter {
	t.Helper()
	n, ok := any(svc).(preferredOpenFailureNoter)
	if !ok {
		t.Fatal("resolver does not record a preferred release that failed to open")
	}
	return n
}

func storedPinStatus(t *testing.T, db *sql.DB) (status, reason string, fallback bool) {
	t.Helper()
	if err := db.QueryRow(`SELECT last_status, last_reason, fallback FROM resolver_pins WHERE rating_key=?`, int64(matrixTitle().Key)).Scan(&status, &reason, &fallback); err != nil {
		t.Fatal(err)
	}
	return status, reason, fallback
}

// holdBookkeeping queues a request bookkeeping job that keeps the worker
// busy until the returned function is called.
func holdBookkeeping(t *testing.T, svc *Service) func() {
	t.Helper()
	hold := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	svc.persistBookkeeping(context.WithValue(context.Background(), requestBookkeepingKey{}, true), func(context.Context) { <-hold })
	return release
}

// A preference that passed validation but failed to open for playback no
// longer reads as playing: the pin records the failure and its reason, in
// the console, in the database and after a restart. A transient failure is
// not a verdict on the release: no failure memory, no blocklist, no event.
func TestPreferredOpenFailureUpdatesPin(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	bus, rec := events.NewTestBus(t)
	svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, db, testCfg(), Options{Events: bus})
	defer svc.Close()
	preferRelease(t, svc, "sd720", true)
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	if res, err := svc.Resolve(ctx, req); err != nil || res.Release.ID != "sd720" {
		t.Fatalf("preference did not play: %+v %v", res, err)
	}
	if p, _ := svc.PinFor(matrixTitle().Key); p.LastStatus != PinHealthy {
		t.Fatalf("fixture: preference not shown as playing: %+v", p)
	}
	const reason = "open Signal.1999.720p: debrid service temporarily unavailable"
	openFailureNoter(t, svc).NotePreferredOpenFailure(ctx, req, "sd720", reason, false)
	if p, _ := svc.PinFor(matrixTitle().Key); p.LastStatus != PinUnavailable || p.LastReason != reason || !p.Fallback {
		t.Fatalf("pin after open failure: %+v", p)
	}
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	if status, stored, _ := storedPinStatus(t, db); status != string(PinUnavailable) || stored != reason {
		t.Fatalf("stored pin status %q %q", status, stored)
	}
	restarted := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, db, testCfg(), Options{})
	defer restarted.Close()
	if rp, _ := restarted.PinFor(matrixTitle().Key); rp.LastStatus != PinUnavailable || rp.LastReason != reason {
		t.Fatalf("restarted pin after open failure: %+v", rp)
	}
	if id, eligible := svc.PreferredRelease(req); id != "sd720" || !eligible {
		t.Fatalf("transient open failure changed eligibility: %q %v", id, eligible)
	}
	if blocked, err := svc.ReleaseBlocked(ctx, "sd720"); err != nil || blocked {
		t.Fatalf("transient open failure blocklisted the preference: %v %v", blocked, err)
	}
	if _, err := svc.Unpin(ctx, matrixTitle().Key); err != nil {
		t.Fatal(err)
	}
	rec.WaitFor(t, events.EventResolverPinRemoved, time.Second)
	if got := len(rec.OfType(events.EventResolverPinUnhealthy)) + len(rec.OfType(events.EventResolverPinRejected)); got != 0 {
		t.Fatalf("open failure published %d pin events", got)
	}
}

// A preference playback rejected for this title is recorded as rejected and
// publishes the client-attributed rejection event once, as a resolve-time
// rejection does.
func TestPreferredOpenRejectionUpdatesPin(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	bus, rec := events.NewTestBus(t)
	svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, db, testCfg(), Options{Events: bus})
	defer svc.Close()
	preferRelease(t, svc, "sd720", true)
	const reason = "probe Signal.1999.720p: release rejected: runtime doesn't match this title"
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	openFailureNoter(t, svc).NotePreferredOpenFailure(ctx, req, "sd720", reason, true)
	if p, _ := svc.PinFor(matrixTitle().Key); p.LastStatus != PinRejected || p.LastReason != reason {
		t.Fatalf("pin after the open rejection: %+v", p)
	}
	ev := rec.WaitFor(t, events.EventResolverPinRejected, time.Second)
	payload, err := events.DecodePayload[events.ResolverPinRejectedPayload](ev)
	if err != nil {
		t.Fatal(err)
	}
	if payload.ReleaseID != "sd720" || payload.Client != "Plex Web" || payload.Reason != reason {
		t.Fatalf("rejection event: %+v", payload)
	}
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	if status, stored, _ := storedPinStatus(t, db); status != string(PinRejected) || stored != reason {
		t.Fatalf("stored pin status %q %q", status, stored)
	}
	if _, err := svc.Unpin(ctx, matrixTitle().Key); err != nil {
		t.Fatal(err)
	}
	rec.WaitFor(t, events.EventResolverPinRemoved, time.Second)
	if got := len(rec.OfType(events.EventResolverPinRejected)); got != 1 {
		t.Fatalf("published %d rejection events, want 1", got)
	}
}

// Only a pin that is still a preference for the reported release changes: a
// strict pin, a preference for another release and a title without a pin
// get no write and no event. Afterwards a report for the preference does
// both (so the controls are not silent for another reason).
func TestPreferredOpenFailureGuards(t *testing.T) {
	ctx := context.Background()
	const reason = "open: wrong content"
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	key := matrixTitle().Key
	for _, tc := range []struct {
		name    string
		pin     string
		strict  bool
		pinned  bool
		release string
	}{
		{name: "strict pin", pin: "sd720", strict: true, pinned: true, release: "sd720"},
		{name: "other release", pin: "hd", pinned: true, release: "sd720"},
		{name: "no pin", release: "sd720"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openTestDB(t)
			bus, rec := events.NewTestBus(t)
			svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, db, testCfg(), Options{Events: bus})
			defer svc.Close()
			if tc.pinned {
				preferRelease(t, svc, tc.pin, !tc.strict)
			}
			noter := openFailureNoter(t, svc)
			noter.NotePreferredOpenFailure(ctx, req, tc.release, reason, true)
			if err := svc.flushBookkeeping(ctx); err != nil {
				t.Fatal(err)
			}
			p, ok := svc.PinFor(key)
			if ok != tc.pinned || p.LastStatus != "" {
				t.Fatalf("pin changed: %v %+v", ok, p)
			}
			if tc.pinned {
				if status, _, _ := storedPinStatus(t, db); status != "" {
					t.Fatalf("stored pin status %q", status)
				}
			}
			preferRelease(t, svc, "sd720", true)
			noter.NotePreferredOpenFailure(ctx, req, "sd720", reason, true)
			rec.WaitFor(t, events.EventResolverPinRejected, time.Second)
			if got := len(rec.OfType(events.EventResolverPinRejected)); got != 1 {
				t.Fatalf("published %d rejection events, want only the preference's", got)
			}
		})
	}
}

// The order of the two writes for one Play: resolve stores the preference
// as healthy, playback then reports that it failed to open. Both go through
// the request bookkeeping worker in that order, so the failure is what stays
// stored, also when the healthy write had not run yet when playback reported.
func TestPreferredOpenFailureAfterHealthyResolve(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	preferRelease(t, svc, "sd720", true)
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	release := holdBookkeeping(t, svc)
	defer release() // before Close, which waits for the worker
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	if res, err := svc.Resolve(ctx, req); err != nil || res.Release.ID != "sd720" {
		t.Fatalf("preference did not play: %+v %v", res, err)
	}
	const reason = "open Signal.1999.720p: debrid service temporarily unavailable"
	openFailureNoter(t, svc).NotePreferredOpenFailure(ctx, req, "sd720", reason, false)
	release()
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	if status, stored, _ := storedPinStatus(t, db); status != string(PinUnavailable) || stored != reason {
		t.Fatalf("stored pin status %q %q, want the open failure", status, stored)
	}
	if p, _ := svc.PinFor(matrixTitle().Key); p.LastStatus != PinUnavailable {
		t.Fatalf("node pin: %+v", p)
	}
	restarted := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, db, testCfg(), Options{})
	defer restarted.Close()
	if rp, _ := restarted.PinFor(matrixTitle().Key); rp.LastStatus != PinUnavailable || rp.LastReason != reason {
		t.Fatalf("restarted pin: %+v", rp)
	}
}

// A report still queued when the owner makes the same release a strict pin
// is not stored on the strict pin.
func TestPreferredOpenFailureSkipsPinMadeStrict(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	rel := preferRelease(t, svc, "sd720", true).Release
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	release := holdBookkeeping(t, svc)
	defer release() // before Close, which waits for the worker
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	openFailureNoter(t, svc).NotePreferredOpenFailure(ctx, req, "sd720", "open: provider timeout", false)
	if p, _ := svc.PinFor(matrixTitle().Key); p.LastStatus != PinUnavailable {
		t.Fatalf("fixture: report not applied to the preference: %+v", p)
	}
	if _, err := svc.Pin(ctx, matrixTitle().Key, "", rel, ""); err != nil {
		t.Fatal(err)
	}
	release()
	if err := svc.flushBookkeeping(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _, fallback := storedPinStatus(t, db); status != "" || fallback {
		t.Fatalf("strict pin stored status %q (fallback %v)", status, fallback)
	}
}

// The resolution says when the resolve selected the owner's preference: also
// behind a viewer's choice that failed (playback excludes it), never for a
// ranked pick or a strict pin.
func TestResolveMarksSelectedPreference(t *testing.T) {
	ctx := context.Background()
	viewer := &core.User{ID: 7, Username: "carol"}
	for _, tc := range []struct {
		name, pin, want, used string
		strict, viewerHD      bool
		exclude               []string
	}{
		{name: "preference", pin: "sd720", want: "sd720", used: "sd720"},
		{name: "behind a failed viewer choice", pin: "sd720", viewerHD: true, exclude: []string{"hd"}, want: "sd720", used: "sd720"},
		{name: "viewer choice", pin: "sd720", viewerHD: true, want: "hd"},
		{name: "ranked", want: "hd"},
		{name: "strict pin", pin: "sd720", strict: true, want: "sd720"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, openTestDB(t), testCfg(), Options{})
			defer svc.Close()
			if tc.pin != "" {
				preferRelease(t, svc, tc.pin, !tc.strict)
			}
			if tc.viewerHD {
				hd, _ := svc.LookupRelease("hd")
				if err := svc.RecordViewerChoice(ctx, viewer.ID, matrixTitle(), "", hd, nil); err != nil {
					t.Fatal(err)
				}
			}
			res, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: viewer, Exclude: tc.exclude})
			if err != nil || res.Release.ID != tc.want {
				t.Fatalf("resolved %+v %v, want %s", res, err, tc.want)
			}
			if res.PreferenceUsed != tc.used {
				t.Fatalf("PreferenceUsed %q, want %q", res.PreferenceUsed, tc.used)
			}
		})
	}
}

// A manual check after an open failure reports the check's own outcome, as
// before.
func TestManualCheckAfterPreferredOpenFailure(t *testing.T) {
	ctx := context.Background()
	releases := movieReleases()
	for i := range releases {
		releases[i].NZBURL = "https://indexer.example/get/" + releases[i].ID
		releases[i].Protocol, releases[i].Poster = core.ProtocolUsenet, "poster@example.invalid"
	}
	svc := New(&fakeIndexer{releases: releases}, &switchHealth{unhealthy: map[string]bool{}}, openTestDB(t), testCfg(), Options{})
	defer svc.Close()
	preferRelease(t, svc, "sd720", true)
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	openFailureNoter(t, svc).NotePreferredOpenFailure(ctx, req, "sd720", "open: provider timeout", false)
	if hr, err := svc.CheckRelease(ctx, "sd720", matrixTitle().Key); err != nil || !hr.Healthy {
		t.Fatalf("check: %+v %v", hr, err)
	}
	if p, _ := svc.PinFor(matrixTitle().Key); p.LastStatus != PinHealthy || p.LastReason != "" {
		t.Fatalf("pin after a passing check: %+v", p)
	}
}
