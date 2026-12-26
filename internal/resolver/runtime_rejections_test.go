package resolver

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestClearConsensusRuntimeRejections(t *testing.T) {
	ctx := t.Context()
	db := openTestDB(t)
	svc := New(nil, fakeHealth{}, db, testCfg(), Options{})
	defer svc.Close()
	key, other := core.EpisodeKey(1, 2, 11), core.EpisodeKey(1, 2, 12)
	legacy := core.Release{ID: "legacy", RuntimeRejection: "Runtime 42 min doesn’t match the expected 84 min"}
	measured := core.Release{ID: "measured", RuntimeRejection: legacy.RuntimeRejection, RuntimeRejectionDuration: 42 * time.Minute}
	shorter := core.Release{ID: "shorter", RuntimeRejection: "Runtime 30 min doesn’t match the expected 84 min", RuntimeRejectionDuration: 30 * time.Minute}
	manual := core.Release{ID: "manual"}
	allowed := core.Release{ID: "allowed", RuntimeRejection: legacy.RuntimeRejection}
	for _, release := range []core.Release{legacy, measured, shorter, manual, allowed} {
		if err := svc.RejectRelease(ctx, key, release); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.RejectRelease(ctx, other, legacy); err != nil {
		t.Fatal(err)
	}
	if err := svc.allowRuntimeRelease(ctx, key, allowed.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.ClearConsensusRuntimeRejections(ctx, key, func(actual time.Duration) bool {
		return actual == 42*time.Minute
	}); err != nil {
		t.Fatal(err)
	}
	for _, release := range []core.Release{legacy, measured} {
		if svc.TitleReleaseRejected(ctx, key, release) {
			t.Fatalf("%q still rejected in memory", release.ID)
		}
	}
	svc.loadRejectionsFor(ctx, key)
	for _, release := range []core.Release{legacy, measured} {
		if svc.TitleReleaseRejected(ctx, key, release) {
			t.Fatalf("%q still rejected on disk", release.ID)
		}
	}
	if !svc.TitleReleaseRejected(ctx, key, shorter) || !svc.TitleReleaseRejected(ctx, key, manual) ||
		!svc.TitleReleaseRejected(ctx, other, legacy) || !svc.RuntimeReleaseAllowed(ctx, key, allowed.ID) {
		t.Fatal("clearing consensus changed a different verdict or owner action")
	}
}
