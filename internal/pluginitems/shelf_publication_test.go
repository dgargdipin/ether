package pluginitems

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestShelfPublicationRestartsAndRechecksCandidates(t *testing.T) {
	for _, collection := range []bool{false, true} {
		name := "library"
		if collection {
			name = "collection"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			opts := store.Options{DataDir: t.TempDir()}
			if url, ok := store.NewTestPostgresTarget(t); ok {
				opts.URL = url
			}
			// The collection variant upgrades the 6087c6f033 schema. The only
			// added receipt is the empty publication table.
			var priorReceipts int
			if collection {
				priorCtx := store.WithMigrationCeiling(ctx, map[string]int{"plugin_shelf_publications": 0})
				prior, _, err := store.OpenWith(priorCtx, opts)
				if err != nil {
					t.Fatal(err)
				}
				if err := prior.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&priorReceipts); err != nil {
					prior.Close()
					t.Fatal(err)
				}
				if err := prior.Close(); err != nil {
					t.Fatal(err)
				}
			}
			db, _, err := store.OpenWith(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			g := openShelfGuard(t, db, shelfGuardDecl())
			if collection && (g.count(`SELECT COUNT(*) FROM schema_migrations`) != int64(priorReceipts)+1 ||
				g.count(`SELECT COUNT(*) FROM schema_migrations WHERE component='plugin_shelf_publications' AND version=1`) != 1) {
				t.Fatal("upgrade changed existing migration receipts")
			}
			g.add(40)
			viewer, other := g.viewer(), g.viewer()
			policy := libraryfilter.PluginTitlePolicy{RatingCap: "PG-13"}
			query := g.query(viewer, policy, "released:desc")
			if collection {
				g.collect(func(int) bool { return true })
				g.publishView(viewer, policy)
				query = g.viewQuery(viewer, policy, "released:desc")
			} else {
				g.publish(viewer, policy)
			}
			query.Limit = 6
			g.drain()
			read := func(scope string, q BrowseQuery, persist bool) ([]core.KindItem, bool) {
				t.Helper()
				pending := false
				readCtx := core.WithHomeWorkPending(ctx, func() { pending = true })
				pages, err := g.s.BrowseShelfPages(readCtx, scope, persist, false, []BrowseQuery{q})
				if err != nil || len(pages) != 1 {
					t.Fatalf("browse %s: %v %v", scope, pages, err)
				}
				if pending && (pages[0].NextCursor != "" || pages[0].TotalExact || pages[0].Retained != (len(pages[0].Items) > 0)) {
					t.Fatalf("pending %s carried an exact page or wrong retention state: %+v", scope, pages[0])
				}
				if !pending && len(pages[0].Items) == q.Limit && pages[0].NextCursor == "" {
					t.Fatalf("ready %s lost the catalogue cursor", scope)
				}
				return pages[0].Items, pending
			}
			keys := func(items []core.KindItem) []core.RatingKey {
				var out []core.RatingKey
				for _, item := range items {
					out = append(out, item.Key)
				}
				return out
			}
			assertRows := func(stage string, got []core.KindItem, pending, wantPending bool, wantKeys []core.RatingKey) {
				t.Helper()
				if pending != wantPending || !slices.Equal(keys(got), wantKeys) {
					t.Fatalf("%s: got (%v, %v), want (%v, %v)", stage, keys(got), pending, wantKeys, wantPending)
				}
			}
			complete, pending := read("tab-a", query, true)
			if pending || len(complete) != query.Limit {
				t.Fatalf("initial publication has %d rows, pending %t", len(complete), pending)
			}
			g.drain()
			retainedPages, err := g.s.BrowseShelfPages(ctx, "tab-a", false, true, []BrowseQuery{query})
			if err != nil || len(retainedPages) != 1 || retainedPages[0].Retained || len(retainedPages[0].Items) != 0 {
				t.Fatalf("ready policy returned a retained result: %v, err %v", retainedPages, err)
			}
			g.exec(`UPDATE plugin_shelf_library SET epoch=epoch+1 WHERE library_id=?`, shelfGuardLibrary)
			g.exec(`UPDATE plugin_shelf_policy SET since=(SELECT epoch FROM plugin_shelf_library WHERE library_id=?) WHERE library_id=?`, shelfGuardLibrary, shelfGuardLibrary)
			g.s.Close()
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, _, err = store.OpenWith(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			g = openShelfGuard(t, db, shelfGuardDecl())
			retainedPages, err = g.s.BrowseShelfPages(ctx, "tab-a", false, true, []BrowseQuery{query})
			if err != nil || len(retainedPages) != 1 || !retainedPages[0].Retained || retainedPages[0].NextCursor != "" ||
				!slices.Equal(keys(retainedPages[0].Items), keys(complete)) {
				t.Fatalf("retained-only catalogue read: %v, err %v", retainedPages, err)
			}
			got, pending := read("tab-a", query, true)
			assertRows("reopened", got, pending, true, keys(complete))
			got, pending = read("tab-b", query, false)
			assertRows("other tab", got, pending, true, nil)
			otherQuery := query
			otherQuery.ViewerID = other
			got, pending = read("tab-a", otherQuery, false)
			assertRows("other viewer", got, pending, true, nil)

			var survivors []core.RatingKey
			for _, item := range complete[1:] {
				survivors = append(survivors, item.Key)
			}
			// Keep the publication and admission rows untouched so the saved
			// candidate must pass the current unlisting predicate itself.
			g.exec(`UPDATE plugin_items SET item_flags=item_flags | ? WHERE item_ref=?`, itemFlagHidden, complete[0].Ref)
			unlistedQuery := query
			unlistedQuery.Policy, err = g.s.ApplyDiscoveryScope(ctx, query.LibraryID, query.Policy)
			if err != nil || !unlistedQuery.Policy.HasPluginDiscoveryScope() {
				t.Fatalf("live unlisting policy missing: %v", err)
			}
			got, pending = read("tab-a", unlistedQuery, false)
			assertRows("unlisted candidate", got, pending, true, survivors)
			g.exec(`UPDATE plugin_items SET item_flags=item_flags & ? WHERE item_ref=?`, ^itemFlagHidden, complete[0].Ref)

			// A catalogue write removes the item, without changing the viewer
			// epoch. Every saved candidate must pass the live scoped query.
			if collection {
				g.items = 40
				g.collect(func(n int) bool { return shelfGuardRef(n) != complete[0].Ref })
			} else if err := g.s.DeleteItems(ctx, shelfGuardPlugin, shelfGuardKind, []string{complete[0].Ref.External()}); err != nil {
				t.Fatal(err)
			}
			got, pending = read("tab-a", query, true)
			assertRows("removed candidate", got, pending, true, survivors)
			g.exec(`UPDATE auth_users SET max_content_rating='PG' WHERE id=?`, viewer)
			got, pending = read("tab-a", query, true)
			assertRows("authorization changed", got, pending, true, nil)

			epoch := core.HomeWorkEpoch()
			g.drain()
			if core.HomeWorkEpoch() == epoch {
				t.Fatal("completed admission did not wake pending pages")
			}
			fresh, pending := read("tab-a", query, true)
			if pending || len(fresh) != query.Limit || slices.Equal(keys(fresh), keys(complete)) {
				t.Fatalf("ready page: %v, pending %t", keys(fresh), pending)
			}
			g.drain()
			g.exec(`UPDATE plugin_shelf_library SET epoch=epoch+1 WHERE library_id=?`, shelfGuardLibrary)
			g.exec(`UPDATE plugin_shelf_policy SET since=(SELECT epoch FROM plugin_shelf_library WHERE library_id=?) WHERE library_id=?`, shelfGuardLibrary, shelfGuardLibrary)
			g.label([]int{1}, true)
			got, pending = read("tab-a", query, false)
			assertRows("owner label changed", got, pending, true, nil)
			g.drain()
			g.exec(`UPDATE plugin_shelf_publications SET expires=0`)
			if removed, err := g.s.PruneShelfPublications(ctx); err != nil || removed != 1 {
				t.Fatalf("expired publications pruned = %d, err = %v", removed, err)
			}
		})
	}
}

func TestShelfPublicationCoalescesAndRetriesOpaqueRevisions(t *testing.T) {
	g := newShelfGuard(t)
	viewer := g.viewer()
	policy := g.count(`SELECT generation FROM viewer_policy_generation WHERE id=1`)
	observed := time.Now().UnixMilli()
	queue := func(revision uint64, at int64, durableDigest string, n int) {
		t.Helper()
		g.s.queueShelfPublication("same-tab", viewer, policy, revision, at, durableDigest,
			[]BrowsePage{{Items: []core.KindItem{{Ref: shelfGuardRef(n), Key: core.PluginKey(int64(n))}}}})
	}
	read := func(want int) string {
		t.Helper()
		var digest, raw string
		if err := g.db.QueryRowContext(g.ctx, `SELECT digest,refs FROM plugin_shelf_publications WHERE scope='same-tab'`).Scan(&digest, &raw); err != nil {
			t.Fatal(err)
		}
		var refs [][]shelfPublishedItem
		if err := json.Unmarshal([]byte(raw), &refs); err != nil || len(refs) != 1 || len(refs[0]) != 1 || refs[0][0].Ref != shelfGuardRef(want) {
			t.Fatalf("publication = %s, want candidate %d (decode: %v)", raw, want, err)
		}
		return digest
	}
	g.exec(`UPDATE plugin_catalogue_revision SET revision=100 WHERE id=1`)
	queue(100, observed, "", 1)
	g.drain()
	firstDigest := read(1)

	// A newer catalogue state may have a numerically smaller revision.
	// A replacement queued before the writer runs must be the one committed.
	g.exec(`UPDATE plugin_catalogue_revision SET revision=10 WHERE id=1`)
	queue(10, observed+1, firstDigest, 2)
	g.exec(`UPDATE plugin_catalogue_revision SET revision=1 WHERE id=1`)
	queue(1, observed+2, firstDigest, 3)
	g.drain()
	latestDigest := read(3)

	// Work cancelled before its writer turn leaves no durable receipt for
	// the new result. A later complete read is eligible to publish it again.
	queue(1, observed+3, latestDigest, 4)
	cancelled, cancel := context.WithCancel(g.ctx)
	cancel()
	if err := store.DrainOnlineWork(cancelled, g.db); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled publication = %v", err)
	}
	read(3)
	queue(1, observed+4, latestDigest, 4)
	g.drain()
	read(4)
}
