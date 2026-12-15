package playback

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

func TestFutureTitleNeverReachesResolver(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"})
	title := h.catalog.titles[movieKey]
	title.Released = h.clock.Now().Add(24 * time.Hour)
	_, err := h.m.Prepare(context.Background(), owner, movieKey, defaultCaps("future"))
	if !errors.Is(err, core.ErrUnreleased) {
		t.Fatalf("prepare: %v", err)
	}
	var unreleased *core.UnreleasedError
	if !errors.As(err, &unreleased) || unreleased.Title != title.Title || !unreleased.Date.Equal(title.Released) {
		t.Fatalf("prepare did not preserve release details: %+v", unreleased)
	}
	// The error also carries the date when a frontend has no catalogue title.
	var failure events.PlaybackSessionFailedPayload
	failure.SetPlaybackFailureReason(err, nil)
	if failure.TitleName != title.Title || failure.ReleaseDate != title.Released.Format("2006-01-02") {
		t.Fatalf("notification did not preserve release details: %+v", failure)
	}

	h.resolver.mu.Lock()
	calls := h.resolver.calls
	h.resolver.mu.Unlock()
	if calls != 0 {
		t.Fatalf("resolver called %d times", calls)
	}
	if h.m.Prewarm(context.Background(), owner, movieKey, defaultCaps("future-warm"), core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		h.m.mu.Lock()
		e := h.m.warm[identity{userID: owner.ID, clientID: "future-warm", key: movieKey}]
		h.m.mu.Unlock()
		if e != nil {
			<-e.done
		}
	}
	h.resolver.mu.Lock()
	calls = h.resolver.calls
	h.resolver.mu.Unlock()
	if calls != 0 {
		t.Fatalf("warm reached resolver %d times", calls)
	}
}

func TestAwaitingDigitalReleaseAfterResolverFailure(t *testing.T) {
	for _, tc := range []struct {
		name            string
		err             error
		wantReleaseDate bool
	}{
		{name: "no acceptable sources", err: core.ErrNotAvailable, wantReleaseDate: true},
		{name: "pinned source", err: &core.PinnedReleaseError{Release: "selected", Reason: "missing", Cause: core.ErrNotAvailable}},
		{name: "selected version", err: core.ErrVersionUnavailable},
		{name: "stereo version required", err: core.ErrStereoRequiresVersion},
		{name: "required audio language", err: &core.RequiredAudioLanguageError{Language: "French"}},
		{name: "transcoding off", err: core.ErrVideoTranscodingDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil, nil)
			title := h.catalog.titles[movieKey]
			title.HomeReleaseChecked = true
			title.HomeReleased = h.clock.Now().Add(24 * time.Hour)
			h.m.deps.AwaitingDigitalRelease = func(context.Context, core.Title) bool { return true }
			resolveErr := fmt.Errorf("%q: %w", title.Title, tc.err)
			h.m.deps.Resolver = &playProbeFuncResolver{Resolver: h.resolver, fn: func(context.Context, core.ResolveRequest) (*core.Resolution, error) {
				return nil, resolveErr
			}}
			_, err := h.m.Prepare(t.Context(), owner, movieKey, defaultCaps("digital"))
			if !errors.Is(err, tc.err) {
				t.Fatalf("prepare error = %v, want %v", err, tc.err)
			}
			var unreleased *core.UnreleasedError
			if errors.As(err, &unreleased) != tc.wantReleaseDate ||
				(tc.wantReleaseDate && (!unreleased.ExpectedDigital || unreleased.Title != title.Title || !unreleased.Date.Equal(title.HomeReleased))) {
				t.Fatalf("prepare release details = %+v, error = %v", unreleased, err)
			}
		})
	}
}
