package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/store"
)

type metadataNoFeeds struct{ availability.Feeds }

func (metadataNoFeeds) FeedSources() []core.ReleaseFeed { return nil }

func TestMetadataVisibilityStatementCeiling(t *testing.T) {
	for _, count := range []int{8, 64} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			now := func() time.Time { return time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC) }
			cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(now))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cat.Close)
			memoryTitles := make(storedArtwork, count)
			titles := make([]core.Title, 0, count)
			for i := range count {
				title := core.Title{
					Key: core.ShowKey(int64(i + 1)), Type: core.TypeShow,
					IDs: core.IDs{TMDB: int64(i + 1)}, Title: fmt.Sprintf("Series %d", i+1),
					Released: now().AddDate(0, 0, -30), LeafCount: 1,
				}
				// The last show has neither an aired episode nor a settled summary.
				if i == count-1 {
					title.LeafCount = 0
				}
				memoryTitles[title.Key] = title
				titles = append(titles, title)
			}
			if err := cat.UpsertDetailedTitles(ctx, titles); err != nil {
				t.Fatal(err)
			}
			evidence, err := availability.New(availability.Deps{
				DB: db, Catalog: cat, Now: now, Feeds: metadataNoFeeds{},
				Validator: struct{ availability.Validator }{},
				Config: func() config.Config {
					return config.Config{Availability: config.Availability{ShowMode: config.ModePlayable}}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(evidence.Close)

			var encoded bytes.Buffer
			if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 8, 6))); err != nil {
				t.Fatal(err)
			}
			source := Source{Catalog: memoryTitles, Now: now, Generated: stubGeneratedPoster{data: encoded.Bytes()}}
			// Generate grants before installing the evidence filter so the test
			// also exercises a grant whose title the worker must reject.
			viewer := &core.User{ID: 7, AllowedLibraries: []core.LibraryID{2}}
			batchCtx, stats := store.WithQueryStats(ctx)
			batchCtx, cancel := context.WithCancel(batchCtx)
			q := &MetadataQueue{
				ctx: batchCtx, db: db, jobs: make(chan artworkMetadataJob, 128),
				cache: map[string]artworkMetadata{}, pending: map[string]*artworkMetadataCompletion{},
				retry:  lru.New(lru.Options[string, artworkMetadataRetry]{MaxEntries: metadataCacheMax}),
				active: func(context.Context, int64) (*core.User, error) { return viewer, nil },
			}
			keys := make([]string, 0, count)
			for _, title := range titles {
				req := frontend.ArtworkRequest{Viewer: viewer, Item: title.Key}
				imgs, _, err := source.List(frontend.WithArtworkKinds(ctx, map[string]bool{frontend.ImagePoster: true}), req)
				if err != nil || len(imgs) != 1 {
					cancel()
					t.Fatalf("list %v: %+v, %v", title.Key, imgs, err)
				}
				key := artworkMetadataKey(req, imgs[0])
				q.pending[key] = &artworkMetadataCompletion{done: make(chan struct{})}
				q.jobs <- artworkMetadataJob{key: key, request: req, image: imgs[0]}
				keys = append(keys, key)
			}
			blocked := titles[count-2]
			blocked.Adult = true
			memoryTitles[blocked.Key] = blocked
			source.Visibility = frontend.Visibility{
				SectionFor:      func(core.MediaType) (int, bool) { return 2, true },
				FilterAvailable: evidence.FilterDiscovery,
			}
			q.read = source.Read
			q.BatchVisibility(source)
			ready := make(chan artworkMetadataJob)
			writes := make(chan artworkMetadataResult, cap(q.jobs))
			q.workers.Add(4)
			go q.prepareJobs(ready)
			go q.run(ready, writes)
			go q.run(ready, writes)
			go q.runWrites(writes)
			t.Cleanup(func() { cancel(); q.Wait() })

			wait, stop := context.WithTimeout(ctx, 10*time.Second)
			defer stop()
			if err := q.WaitIdle(wait); err != nil {
				t.Fatal(err)
			}
			var queries int64
			for _, stmt := range stats.Statements() {
				if strings.Contains(stmt.SQL, "/* published discovery shows */") {
					queries += stmt.Count
				}
			}
			if queries == 0 || queries > 3 {
				t.Fatalf("published show discovery used %d statements for %d images, want 1–3", queries, count)
			}
			for i, key := range keys {
				md, err := q.load(ctx, key)
				if i >= count-2 {
					if !errors.Is(err, sql.ErrNoRows) {
						t.Fatalf("withheld artwork produced metadata %+v, error %v", md, err)
					}
				} else if err != nil || !md.complete() {
					t.Fatalf("visible artwork %d has incomplete metadata %+v, error %v", i, md, err)
				}
			}
		})
	}
}
