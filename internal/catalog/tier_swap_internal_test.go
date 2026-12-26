package catalog

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Every query pins an index through c.indexedBy, which resolves the name of a
// retired one and leaves out one that an upgrade has still to build.
func TestQueriesPinIndexesThroughIndexedBy(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	direct := regexp.MustCompile(`(?m)^[^/]*INDEXED BY ([a-z0-9_]+)`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range direct.FindAllStringSubmatch(string(src), -1) {
			t.Errorf("%s pins %s with a literal INDEXED BY; use c.indexedBy", f, m[1])
		}
	}
}

// While the tier migration copies, a repair leaves the indexes of catalog_titles
// alone (index_rules.go). One that somebody else builds is on the table that the
// copy replaces, and queries may name it at once. They find it afterwards.
func TestTierExchangeKeepsAnIndexBuiltMeanwhile(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("PostgreSQL removes titles where they are")
	}
	show := core.Title{Key: core.ShowKey(1), Type: core.TypeShow, Title: "Show", Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	episode := core.Title{Key: core.EpisodeKey(1, 1, 1), Type: core.TypeEpisode, ShowKey: show.Key, Season: 1, Episode: 1, Title: "One", Released: show.Released}
	if err := c.upsertMany(ctx, []core.Title{show, episode}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `DROP INDEX `+titleChildrenIndex); err != nil {
		t.Fatal(err)
	}
	c, err := New(c.db, nil, c.config(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	touched := newTierTouched()
	touched.add(show.Key)
	p := TierMigration{}
	if err := c.tierCopy(ctx, touched, &p); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RepairMissingIndexes(ctx, c.db, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.DrainOnlineWork(ctx, c.db); err != nil {
		t.Fatal(err)
	}
	if c.indexedBy(titleChildrenIndex) != "" {
		t.Fatal("a repair built an index on the table that is about to go")
	}
	if _, err := c.db.ExecContext(ctx, titleIndexDDL); err != nil {
		t.Fatal(err)
	}
	if err := c.LoadTitleIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	if c.indexedBy(titleChildrenIndex) == "" {
		t.Fatal("queries do not name the index that is there")
	}
	if err := c.swapTiers(ctx, touched, &p); err != nil {
		t.Fatal(err)
	}
	if n, err := c.CountStoredEpisodes(ctx, core.Filter{EpisodeShowKey: show.Key}); err != nil || n != 1 {
		t.Fatalf("the show has %d episodes after the exchange, %v", n, err)
	}
	// A new rating reaches the episodes through the same index.
	show.ContentRating = "TV-14"
	if err := c.upsertMany(ctx, []core.Title{show}, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	var ranks int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT content_rating_rank) FROM catalog_titles WHERE content_rating_rank<>0`).Scan(&ranks); err != nil || ranks != 1 {
		t.Fatalf("the show and its episode have %d ratings, %v", ranks, err)
	}
	var left int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE '%tierold%' OR name LIKE '%tierkeep%' OR name LIKE '%titles_keep%' OR name LIKE '%fts_keep%'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("the exchange left %d objects behind, %v", left, err)
	}
}
