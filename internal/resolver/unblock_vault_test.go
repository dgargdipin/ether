package resolver

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Only the owner's Unblock tells the vault to forget a rejected verdict:
// pinning, which shares the rest of unblocking, never does. An Unblock
// forgets the verdict even when the release has no blocklist entry, and is
// not found only when there was nothing to forget.
func TestUnblockForgetsTheRejectedVerdictOnlyOnTheOwnersWord(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		blocked  bool
		vault    int // rejected records the vault forgot
		hookErr  error
		wantErr  error
		wantHook int
	}{
		{name: "blocked and refused", blocked: true, vault: 1, wantHook: 1},
		{name: "blocked, not refused", blocked: true, wantHook: 1},
		{name: "no entry, refused", vault: 1, wantHook: 1},
		{name: "no entry, nothing refused", wantErr: core.ErrNotFound, wantHook: 1},
		{name: "the vault fails", blocked: true, hookErr: errors.New("db down"), wantErr: errors.New("db down"), wantHook: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			hook := func(_ context.Context, id string) (int, error) {
				calls = append(calls, id)
				return tc.vault, tc.hookErr
			}
			svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, openTestDB(t), testCfg(), Options{ForgetRejected: hook})
			if _, err := svc.SearchReleases(ctx, matrixTitle(), SearchOptions{}); err != nil {
				t.Fatal(err)
			}
			if tc.blocked {
				if _, err := svc.Block(ctx, BlockRequest{ReleaseID: "hd", TitleKey: matrixTitle().Key}, "bad"); err != nil {
					t.Fatal(err)
				}
			}
			e, err := svc.Unblock(ctx, "hd")
			switch {
			case tc.wantErr == nil && err != nil, tc.wantErr != nil && (err == nil || err.Error() != tc.wantErr.Error()):
				t.Fatalf("unblock: %v, want %v", err, tc.wantErr)
			case err == nil && e.ReleaseID != "hd":
				t.Fatalf("entry %+v", e)
			}
			if len(calls) != tc.wantHook || len(calls) > 0 && calls[0] != "hd" {
				t.Fatalf("vault asked to forget %q, want %d call(s) for hd", calls, tc.wantHook)
			}
		})
	}
	t.Run("pinning", func(t *testing.T) {
		var calls int
		svc := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, openTestDB(t), testCfg(), Options{ForgetRejected: func(context.Context, string) (int, error) {
			calls++
			return 1, nil
		}})
		if _, err := svc.SearchReleases(ctx, matrixTitle(), SearchOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Block(ctx, BlockRequest{ReleaseID: "hd", TitleKey: matrixTitle().Key}, "bad"); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Pin(ctx, matrixTitle().Key, "", movieReleases()[1], ""); err != nil {
			t.Fatal(err)
		}
		if calls != 0 {
			t.Fatalf("pinning asked the vault to forget %d time(s)", calls)
		}
	})
}
