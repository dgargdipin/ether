package catalog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The online fill stores what live writes would have stored: the same names,
// postings, counts and spellings, whatever clients change while it runs. And it
// does so wherever it is stopped, between two stages or in the middle of one,
// also in a library where an earlier beta had begun its own fill.
func TestStoredSearchFillMatchesLiveWrites(t *testing.T) {
	if store.DialectOf(newChunkTestCatalog(t).db) != store.SQLite {
		t.Skip("PostgreSQL fills in its own way")
	}
	// Every run starts from a copy of one library.
	library := filepath.Join(t.TempDir(), "library.db")
	storedFillLibrary(t, library)
	// Stop in every stage: after its first, its second and its last slice. How
	// many lie between depends on how fast the machine is. The fill of an
	// earlier beta matters most where a stage begins.
	stops := storedFillRun(t, library, "", false)
	t.Logf("a fill is stopped at %q", stops)
	for i, stop := range stops {
		origins := []bool{i%2 == 0}
		if strings.HasSuffix(stop, " first") {
			origins = []bool{false, true}
		}
		for _, begun := range origins {
			name := "stopped after " + stop
			if begun {
				name += ", begun by an earlier beta"
			}
			t.Run(name, func(t *testing.T) { storedFillRun(t, library, stop, begun) })
		}
	}
}

func storedFillMovie(id int, title string, released time.Time) core.Title {
	return core.Title{Key: core.MovieKey(int64(id)), Type: core.TypeMovie, Title: title, Released: released,
		Popularity: float64(id % 17), VoteCount: id * 3, CollectionID: int64(id % 9), CollectionName: fmt.Sprintf("Harbour %d Collection", id%9)}
}

// storedFillLibrary writes a library of 200 movies to path.
func storedFillLibrary(t *testing.T, path string) {
	t.Helper()
	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var titles []core.Title
	for id := 1; id <= 200; id++ {
		titles = append(titles, storedFillMovie(id, fmt.Sprintf("Quiet Harbour %d Señal", id), c.now().Add(-72*time.Hour)))
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		t.Fatal(err)
	}
}

// storedFillRun fills a copy of library, stopping at stop ("" for not at all),
// and returns the places where a fill can be stopped: a stage's name and which
// of its slices has just ended.
func storedFillRun(t *testing.T, library, stop string, begun bool) (stops []string) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	data, err := os.ReadFile(library)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ether.db"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	released := c.now().Add(-72 * time.Hour)
	movie := func(id int, title string) core.Title { return storedFillMovie(id, title, released) }
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatalf("%.60s: %v", statement, err)
		}
	}
	write := func(titles ...core.Title) {
		t.Helper()
		if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
			t.Fatal(err)
		}
	}
	// The library as an upgrade finds it: nothing stored, all owed. An
	// earlier beta may have stored a first part and moved the checkpoint.
	stored := int64(0)
	if begun {
		stored = int64(core.MovieKey(80))
	}
	exec(`DELETE FROM catalog_search_postings WHERE key>? OR substr(gram,1,2)='f:'`, stored)
	exec(`DELETE FROM catalog_search_lexemes WHERE key>? OR field=5`, stored)
	exec(`UPDATE catalog_search_lexicon_progress SET last_key=?,pending=1`, stored)
	// A file of the owner's that is named like one of ours stays.
	theirs := filepath.Join(dir, "ether.db.side-holiday-photos")
	if err := os.WriteFile(theirs, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(theirs, released, released); err != nil {
		t.Fatal(err)
	}

	stopped := errors.New("stopped")
	count, slice := 0, map[string]int{}
	c.fillSliceDone = func(stage string, last bool) error {
		count++
		slice[stage]++
		var here []string
		for _, place := range []struct {
			name string
			is   bool
		}{{"first", slice[stage] == 1}, {"last", last}, {"second", slice[stage] == 2}} {
			if place.is {
				here = append(here, stage+" "+place.name)
			}
		}
		if len(here) != 0 {
			stops = append(stops, here[0])
		}
		if stage != "finish" && stage != "clear" {
			// Clients rename, add and remove titles all the while.
			write(movie(count%50+1, fmt.Sprintf("Renamed in %s %d", stage, count)), movie(1000+count, fmt.Sprintf("Added in %s %d", stage, count)))
			exec(`DELETE FROM catalog_titles WHERE key=?`, core.MovieKey(int64(60+count)))
		}
		if slices.Contains(here, stop) {
			return stopped
		}
		return nil
	}
	online := func() error {
		fill := c.beginStoredFill(db)
		for {
			done, err := fill.Next(ctx)
			if err != nil && errors.Is(err, stopped) {
				// The process is gone: nobody ends the fill, and only the
				// system closes its files.
				fill.(*storedFill).Abandon()
				return err
			}
			if done || err != nil {
				return errors.Join(err, fill.Close())
			}
		}
	}
	err = online()
	if stop != "" {
		if !errors.Is(err, stopped) {
			t.Fatalf("the fill did not stop: %v", err)
		}
		stop = "" // The next run goes to its end, among the same writes.
		write(movie(50, "Renamed while stopped"))
		// A new process has its own list of the files it uses.
		store.ForgetActiveSideFiles()
		err = online()
	}
	if err != nil {
		t.Fatal(err)
	}
	// The chunks follow a fill.
	for cursor, done := "resumed", false; !done; {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if cursor, done, err = c.installSQLiteStoredLexiconChunk(ctx, tx, cursor); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "ether.db.side-*")); len(left) != 1 || left[0] != theirs {
		t.Errorf("side files: %v, want only the owner's", left)
	}
	var objects, pending int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE 'catalog\_search\_%\_fill' ESCAPE '\' OR name LIKE 'catalog\_search\_fill\_%' ESCAPE '\'
		OR name IN ('catalog_search_postings_live','store_side_files')),
		(SELECT pending FROM catalog_search_lexicon_progress)`).Scan(&objects, &pending); err != nil || objects != 0 || pending != 0 {
		t.Fatalf("left behind: %d objects of the fill, pending %d, %v", objects, pending, err)
	}
	var sound string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&sound); err != nil || sound != "ok" {
		t.Fatalf("integrity: %s %v", sound, err)
	}
	dump := func() map[string]string {
		t.Helper()
		out := map[string]string{"postings": postingRows(t, c, "catalog_search_postings")}
		for name, query := range map[string]string{
			"names":     `SELECT key||','||field||','||name||','||words AS r FROM catalog_search_lexemes ORDER BY key,field,name`,
			"frequency": `SELECT gram||','||documents||','||movies||','||shows||','||seasons||','||episodes||','||undated_movies||','||undated_shows AS r FROM catalog_search_frequency ORDER BY gram`,
			"spellings": `SELECT s.signature||','||s.word AS r FROM catalog_search_spellings s WHERE EXISTS(SELECT 1 FROM catalog_search_frequency f WHERE f.gram='v:'||s.word) ORDER BY s.signature,s.word`,
			"schema":    `SELECT name||','||sql AS r FROM sqlite_schema WHERE tbl_name IN ('catalog_search_postings','catalog_search_frequency','catalog_search_spellings') AND type<>'table' AND sql IS NOT NULL ORDER BY name`,
		} {
			var rows string
			if err := db.QueryRowContext(ctx, `SELECT COALESCE(group_concat(r,'|'),'') FROM (`+query+`)`).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			out[name] = rows
		}
		return out
	}
	got := dump()
	if len(got["postings"]) == 0 {
		t.Fatal("the fill stored nothing")
	}
	// Live writes of the same library, from nothing.
	exec(`DELETE FROM catalog_search_postings`)
	exec(`DELETE FROM catalog_search_spellings`)
	exec(`DELETE FROM catalog_search_lexemes`)
	exec(`INSERT INTO catalog_search_pending(kind,key) SELECT 'title',key FROM catalog_titles WHERE true ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key`)
	exec(`INSERT INTO catalog_search_pending(kind,key) SELECT 'franchise',collection_id FROM catalog_franchises WHERE true ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key`)
	want := dump()
	for name := range want {
		if got[name] != want[name] {
			t.Errorf("%s: the fill differs from live writes (%d and %d bytes)", name, len(got[name]), len(want[name]))
		}
	}
	return stops
}
