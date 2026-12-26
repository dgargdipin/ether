package plex

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestDetachedShelfRowsKeepTheirAuthorization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		previous := &frontend.User{ID: ownerUser.ID + 1, MaxContentRating: "R", AllowedLibraries: []frontend.LibraryID{9}}
		current := *previous
		current.MaxContentRating = "PG"
		started, release := make(chan struct{}), make(chan struct{})
		var currentReads atomic.Int32
		items := kindClipItems()
		items[0].Title, items[0].ContentRating = "Allowed Clip", "PG"
		items[1].Title, items[1].ContentRating = "Restricted Clip", "R"
		exp := &revisionedPluginShelfExperience{
			revision: "same-catalogue",
			pluginShelfTestExperience: &pluginShelfTestExperience{
				kindVideoHubExperience: &kindVideoHubExperience{Experience: frontend.NoopExperience()},
				read: func(ctx context.Context, viewer *frontend.Viewer, _ frontend.Device, _, _ string) ([]frontend.Row, error) {
					visible := items[:1]
					if viewer.MaxContentRating == previous.MaxContentRating {
						close(started)
						select {
						case <-release:
							visible = items
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					} else {
						currentReads.Add(1)
					}
					return []frontend.Row{{ID: "plugin:9:shelf:featured", Items: visible}}, nil
				},
			},
		}
		srv := newTestServer(testServerDeps{Experience: exp})
		defer srv.Close()
		read := func(ctx context.Context, viewer *frontend.User) frontend.PluginShelfRows {
			t.Helper()
			rows, _, err := srv.readPluginShelfRows(ctx, &Request{User: viewer, Platform: "tvOS"}, Section{ID: 9}, exp, nil)
			if err != nil {
				t.Fatal(err)
			}
			return rows
		}
		formerCtx := context.WithValue(t.Context(), homePluginReadKey{}, &atomic.Bool{})
		if rows := read(formerCtx, previous); len(rows.Rows) != 0 {
			t.Fatalf("the first Home should defer unfinished shelves: %+v", rows)
		}
		<-started

		assertCurrent := func(rows frontend.PluginShelfRows) {
			t.Helper()
			if len(rows.Rows) != 1 || len(rows.Rows[0].Items) != 1 || rows.Rows[0].Items[0].Title != "Allowed Clip" {
				t.Fatalf("new permissions used rows from the old read: %+v", rows)
			}
		}
		assertCurrent(read(t.Context(), &current))
		if currentReads.Load() != 1 {
			t.Fatal("changed permissions joined the old worker")
		}
		close(release)
		synctest.Wait()
		srv.pluginShelfReadsMu.Lock()
		landed := len(srv.pluginShelfLanded)
		srv.pluginShelfReadsMu.Unlock()
		if landed != 1 {
			t.Fatalf("the old worker did not publish its landed result: %d", landed)
		}
		currentCtx := frontend.WithHomeResponseBudget(t.Context(), time.Second)
		currentCtx = context.WithValue(currentCtx, homePluginReadKey{}, &atomic.Bool{})
		assertCurrent(read(currentCtx, &current))
	})
}
