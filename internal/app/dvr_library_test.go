package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

func TestDVRLibraryRegisterOnceDoesNotHoldLockAcrossRegister(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	l := &dvrLibrary{}
	l.register = func(context.Context) error {
		calls.Add(1)
		close(started)
		<-release
		return nil
	}

	first := make(chan error, 1)
	go func() { first <- l.registerOnce(t.Context()) }()
	<-started
	// Probe while the registration is blocked and before another caller can
	// briefly acquire the mutex to check the in-flight registration.
	if l.mu.TryLock() {
		l.mu.Unlock()
	} else {
		t.Error("dvrLibrary.mu was held across register()")
	}

	second := make(chan error, 1)
	go func() { second <- l.registerOnce(t.Context()) }()
	close(release)
	for i, result := range []chan error{first, second} {
		if err := <-result; err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}

	if calls.Load() != 1 {
		t.Fatalf("register calls = %d, want 1", calls.Load())
	}
}

func TestDVRLibraryItems(t *testing.T) {
	at := time.Date(2026, 11, 27, 21, 0, 0, 0, time.Local)
	recs := []dvr.Recording{
		{ID: "a", Status: dvr.JobCompleted, Path: "/r/a.ts", DurationMS: 60000, Programme: dvr.Programme{Title: "Show", EpisodeTitle: "Pilot", Season: 1, Episode: 1, Start: at, Rating: "TV-G"}},
		{ID: "b", Status: dvr.JobPartial, Path: "/r/b.ts", Programme: dvr.Programme{Title: "show!", Season: 1, Episode: 2, Start: at}},
		{ID: "c", Status: dvr.JobCompleted, Path: "/r/c.ts", Programme: dvr.Programme{Title: "News", Start: at}},
		{ID: "d", Status: dvr.JobCompleted, Path: "/r/d.ts", SizeBytes: 9, DurationMS: 60000, Programme: dvr.Programme{Title: "Film", MediaType: "movie", Start: at, Rating: "G"}},
		{ID: "e", Status: dvr.JobRecording, Path: "/r/e.ts", Programme: dvr.Programme{Title: "Live", Start: at}},
		{ID: "f", Status: dvr.JobCompleted, Path: "/r/f.ts", Programme: dvr.Programme{Title: "Ghosts", ShowGUID: "ghosts-uk", Season: 1, Episode: 1, Start: at}},
		{ID: "g", Status: dvr.JobCompleted, Path: "/r/g.ts", Programme: dvr.Programme{Title: "Ghosts", ShowGUID: "ghosts-us", Season: 1, Episode: 1, Start: at}},
	}
	tv, movies := dvrLibraryItems(recs)
	if len(movies) != 1 || movies[0].ID != "rec-d" || movies[0].Level != "movie" || !movies[0].Playable {
		t.Fatalf("movies = %+v", movies)
	}
	if rating := pluginitems.ItemContentRating(movies[0].Fields); rating != "G" {
		t.Fatalf("movie rating = %q, want G", rating)
	}
	levels := map[string]int{}
	ids := map[string]bool{}
	for i, it := range tv {
		levels[it.Level]++
		ids[it.ID] = true
		if it.ParentID != "" && !ids[it.ParentID] {
			t.Fatalf("item %d (%s) comes before its parent %s", i, it.ID, it.ParentID)
		}
	}
	// "Show" and "show!" share a title-based group. The two Ghosts do not.
	if levels["show"] != 4 || levels["season"] != 4 || levels["episode"] != 5 || ids["rec-e"] {
		t.Fatalf("tv = %+v", tv)
	}
	// A recording's length is its runtime in every app; unknown stays empty.
	kinds := dvrKinds()
	for _, it := range tv {
		if it.ID == "rec-a" {
			if got := pluginitems.Project(it, kinds[0], kinds[0].Present).Runtime; got != time.Minute {
				t.Fatalf("rec-a runtime = %v, want 1m", got)
			}
			if rating := pluginitems.ItemContentRating(it.Fields); rating != "TV-G" {
				t.Fatalf("rec-a rating = %q, want TV-G", rating)
			}
		}
		if it.ID == "rec-b" && it.Fields != nil {
			t.Fatalf("rec-b without a length has fields %v", it.Fields)
		}
	}
	srcs, err := dvrResolve(t.Context(), tv[len(tv)-1])
	if err == nil || len(srcs) != 0 {
		t.Fatalf("a missing file resolved: %+v", srcs)
	}
}

func TestPlexPlayQueueForDVRRecording(t *testing.T) {
	a := setupTestAppOwnerWith(t, Options{fixtureDisablePluginWriteChunkBudget: true})
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "recording.ts")
	if err := os.WriteFile(path, []byte("recording"), 0o600); err != nil {
		t.Fatal(err)
	}
	kind := dvrKinds()[0]
	rt := a.pluginsRT
	if _, err := rt.kindCatalog.RegisterHostKind(ctx, adapters.HostKind{
		PluginID: dvrLibraryPlugin, Kind: kind, Root: func() string { return root }, Resolve: dvrResolve,
	}); err != nil {
		t.Fatal(err)
	}
	tv, _ := dvrLibraryItems([]dvr.Recording{{
		ID: "queue", Status: dvr.JobCompleted, Path: path, SizeBytes: 9, DurationMS: 60000,
		Programme: dvr.Programme{Title: "Show", EpisodeTitle: "Recorded episode", Season: 1, Episode: 1, Start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
	}})
	if _, err := rt.pluginitems.UpsertItems(ctx, dvrLibraryPlugin, kind.Key, tv); err != nil {
		t.Fatal(err)
	}
	item, _, err := rt.pluginitems.GetByExternal(ctx, dvrLibraryPlugin, kind.Key, "rec-queue")
	if err != nil {
		t.Fatal(err)
	}
	metadata := "/library/metadata/" + item.Key.String()
	query := url.Values{"type": {"video"}, "uri": {"server://" + a.cfg.Read().Server.MachineIdentifier + "/com.plexapp.plugins.library" + metadata}}
	req := httptest.NewRequest(http.MethodPost, "/playQueues?"+query.Encode(), nil)
	req.Header.Set("X-Plex-Token", "test-owner")
	req.Header.Set("X-Plex-Client-Identifier", "dvr-queue")
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("play queue returned %d: %s", rec.Code, rec.Body)
	}
	var response struct {
		MediaContainer model.MediaContainer
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	items := response.MediaContainer.Metadata
	if len(items) != 1 || len(items[0].Media) != 1 || len(items[0].Media[0].Part) != 1 {
		t.Fatalf("expected one recording with one Media/Part: %s", rec.Body)
	}
	media := items[0].Media[0]
	if media.ID != int64(item.Key) || media.Part[0].ID != int64(item.Key) || media.Part[0].Key == "" {
		t.Fatalf("expected the recording's Media and playable Part: %s", rec.Body)
	}
}
