package app

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/mediux"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/catalogue"
	"github.com/braedonsaunders/ether/internal/plugins/studio"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRouteScalingSweep(t *testing.T) {
	path := os.Getenv("ETHER_ROUTE_SWEEP_REPORT")
	shard := readRouteSweepShard(t)
	if mergeDir := os.Getenv("ETHER_ROUTE_SWEEP_MERGE"); mergeDir != "" {
		small, large := mergeRouteSweepShards(t, mergeDir, shard)
		reportRouteSweep(t, path, small, large)
		return
	}
	mode := os.Getenv(PerfGateEnv)
	if *perfGateFlag != "" {
		mode = *perfGateFlag
	}
	if mode == "" || mode == "matrix" {
		t.Skip("use -perf-gate=quick, -perf-gate=large, or -perf-gate=xlarge")
	}
	if shard.total > 1 && path == "" {
		t.Fatal("ETHER_ROUTE_SWEEP_REPORT is required for a sharded sweep")
	}
	// Each read runs again on the planning clone with its own arguments to
	// measure the rows it read (routeSweepPlans.readSteps).
	store.CaptureStatementArgs(true)
	defer store.CaptureStatementArgs(false)
	if (os.Getenv(routeSweepSQLiteFixturesEnv) == "") != (os.Getenv(routeSweepSQLiteFixtureDigestEnv) == "") {
		t.Fatalf("%s and %s must be set together for a SQLite artifact replay", routeSweepSQLiteFixturesEnv, routeSweepSQLiteFixtureDigestEnv)
	}
	if os.Getenv(routeSweepSQLiteFixturesEnv) != "" && (os.Getenv(PerfGatePGEnv) != "" || os.Getenv(routeSweepPGFixtureDigestEnv) != "") {
		t.Fatal("SQLite route sweep artifacts require the SQLite backend")
	}
	small, large := routeSweepScales(mode)
	var partial *os.File
	if path != "" {
		var err error
		partial, err = os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer partial.Close()
		fmt.Fprintln(partial, "| Scale | Surface | Client | Request | Scenario | Cache | Statements | Writes | Write transactions | SQL rows | Est. scan rows | Est. SQLite sort rows | Read steps | DB time | Status | Issue |")
		fmt.Fprintln(partial, "|---|---|---|---|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|")
	}
	workerCount := routeSweepWorkerCount(t, shard)
	var reportMu sync.Mutex
	// A SQLite reset may copy the entire catalogue. Keep concurrent resets
	// from competing with the new app's deadline-bound playback store open.
	// Serving and measuring requests still run concurrently.
	var sqliteSetup chan struct{}
	postgres := os.Getenv(PerfGatePGEnv) != ""
	if !postgres {
		sqliteSetup = make(chan struct{}, 1)
	}
	var planned [2]string
	replay := func(t *testing.T, name string, scale perfharness.Scale, startReplay func(), planDigest *string) perfharness.SweepResults {
		var results perfharness.SweepResults
		var plan func(perfharness.SweepKey)
		if shard.partition == routeSweepPGSplitPartition {
			keys := make(map[perfharness.SweepKey]struct{})
			plan = func(key perfharness.SweepKey) { keys[key] = struct{}{} }
			defer func() { *planDigest = routeSweepKeyDigest(maps.Keys(keys)) }()
		}
		progress := func(key perfharness.SweepKey, sample perfharness.SweepSample) {
			if partial == nil {
				return
			}
			reportMu.Lock()
			defer reportMu.Unlock()
			rec := sample.Trace
			note := strings.ReplaceAll(strings.Join(strings.Fields(sample.Issue+" "+sample.Skip+" "+perfharness.RedactSweepReportText(sample.WarmRepeatIssue)), " "), "|", "\\|")
			if _, err := fmt.Fprintf(partial, "| %s | %s | %s | %s %s | %s | %s | %d | %d | %d | %d | %d | %d | %d | %s | %d | %s |\n",
				name, key.Surface, key.Client, key.Method, strings.ReplaceAll(key.Pattern, "|", "\\|"),
				strings.ReplaceAll(sample.Shape, "|", "\\|"), key.Phase,
				rec.Queries, rec.Writes, rec.WriteTransactions, rec.Rows, sample.Work.ScanRows, sample.Work.SortRows, sample.Work.ReadSteps, rec.DBTime, sample.Status, note); err != nil {
				t.Error(err)
			}
		}
		runPerfScale(t, "route_"+name, scale, false, func(ctx context.Context, initial *App, opts Options, viewers []perfharness.Viewer, _ string) {
			results = replayScalingRoutes(t, ctx, initial, opts, viewers, scale, workerCount, shard, sqliteSetup, startReplay, plan, progress)
		})
		return results
	}
	var s, l perfharness.SweepResults
	scalesOK := runRouteSweepScales(t, postgres, func(t *testing.T, name string, startReplay func()) {
		if name == "large" {
			l = replay(t, name, large, startReplay, &planned[1])
			return
		}
		s = replay(t, name, small, startReplay, &planned[0])
	})
	if s == nil || l == nil {
		return // A scale already reported its setup failure. Keep the partial report.
	}
	if shard.total > 1 && scalesOK {
		writeRouteSweepShard(t, path, shard, s, l, planned)
	}
	reportRouteSweep(t, path, s, l)
}

func runRouteSweepScales(t *testing.T, postgres bool, replay func(*testing.T, string, func())) bool {
	t.Helper()
	order := []string{"small", "large"}
	if postgres {
		order[0], order[1] = order[1], order[0]
	}
	return t.Run("scales", func(t *testing.T) {
		for _, name := range order {
			t.Run(name, func(t *testing.T) {
				if postgres && name == "large" {
					// Hold the small scale until the large template and its
					// replicas are ready. The large FILE_COPY otherwise
					// competes with small-scale replay and its own resets.
					replay(t, name, t.Parallel)
					return
				}
				t.Parallel()
				replay(t, name, nil)
			})
		}
	})
}

// routeSweepHousehold is the number of users, owner included, at both sweep
// sizes.
const routeSweepHousehold = 30

func routeSweepScales(mode string) (perfharness.Scale, perfharness.Scale) {
	target := perfharness.LargeScale
	switch {
	case mode == "xlarge":
		target = perfharness.XLargeScale
	case mode == "quick" || testing.Short():
		target = perfharness.SmallScale
	}
	small := target.Divide(10)
	// The captured clients page as deep as 24,000 movies and 6,000
	// episodes. Keep those windows populated even in the quick fixture.
	small.Movies = max(small.Movies, 25_000)
	episodesPerShow := small.SeasonsPerShow * small.EpisodesPerSeason
	openedShows := (6_100 + episodesPerShow - 1) / episodesPerShow
	small.Shows = max(small.Shows, openedShows)
	// The household is configuration, not library: the same users (and
	// their grants and settings) at both sizes, so a read of a users or
	// grants table cannot look like growth. Activity still grows with the
	// sweep factor (sweepViewerShare). Thirty users keep a per-viewer loop
	// above the per-item limit (perfharness.SweepLoopLimit).
	small.Viewers, small.SweepFactor = routeSweepHousehold-1, 1
	small.HistoryPerViewer /= 10
	small.InProgressPerViewer /= 10
	if target.EpisodeShows > 0 {
		small.EpisodeShows = max(target.EpisodeShows/10, openedShows)
	}
	large := small
	large.Movies *= 10
	large.Shows *= 10
	large.EpisodeShows *= 10
	large.PluginItems *= 10
	large.SweepFactor = 10
	return small, large
}

func reportRouteSweep(t *testing.T, path string, small, large perfharness.SweepResults) {
	t.Helper()
	var report bytes.Buffer
	var failures, diagnostics []perfharness.SweepFailure
	if os.Getenv(perfCIReleaseGateEnv) == "1" {
		failures, diagnostics = perfharness.CompareRouteSweepForCI(&report, small, large)
	} else {
		failures = perfharness.CompareRouteSweep(&report, small, large)
	}
	t.Log("\n" + report.String())
	if path != "" {
		if err := finishRouteSweepReport(path, report.Bytes()); err != nil {
			t.Error(err)
		}
		for _, evidence := range []struct {
			suffix string
			rows   []perfharness.SweepFailure
		}{{".failures.json", failures}, {".diagnostics.json", diagnostics}} {
			if evidence.rows == nil {
				continue
			}
			data, err := json.MarshalIndent(evidence.rows, "", "  ")
			if err == nil {
				err = finishRouteSweepReport(path+evidence.suffix, append(data, '\n'))
			}
			if err != nil {
				t.Errorf("writing route sweep %s: %v", evidence.suffix, err)
			}
		}
	}
	if len(failures) != 0 {
		t.Errorf("%d route/cache pairs failed the scaling sweep", len(failures))
	}
}

// Leave the streamed samples intact until the final report is fully written.
func finishRouteSweepReport(path string, report []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".route-sweep-*.txt")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(report)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}

func seedRouteSweep(ctx context.Context, db *sql.DB, scale perfharness.Scale) error {
	if err := seedPerfMatrixCatalogue(ctx, db, false, false, scale); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := seedPerfMatrixLive(ctx, tx, perfGateNow()); err != nil {
		return err
	}
	at := perfGateNow().Unix()
	firstMovie := core.MovieKey(perfharness.SweepAnchorMovie)
	lastMovie := core.MovieKey(perfharness.SweepAnchorMovie + 95)
	// Stock the genre shelf and both Recently Added continuation pages
	// with the same released movies in each catalogue.
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles
		SET rating=9.5, vote_count=25000, popularity=1000000, released_ts=?, primary_released_ts=?
		WHERE key BETWEEN ? AND ?`, at-86400, at-86400, firstMovie, lastMovie); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_genres (key,genre)
		SELECT key,'Drama' FROM catalog_titles WHERE key BETWEEN ? AND ?
		ON CONFLICT DO NOTHING`, firstMovie, lastMovie); err != nil {
		return err
	}
	// Pick a cast member with a complete movie page at both sizes.
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,role,kind,ord,thumb)
		SELECT key,2000000000,'Sweep Cast Member','Lead','cast',-1,'/p.jpg'
		FROM catalog_titles WHERE key BETWEEN ? AND ?`, firstMovie, lastMovie); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_home_release SET earliest_ts=? WHERE key BETWEEN ? AND ?`,
		at-300*86400, firstMovie, lastMovie); err != nil {
		return err
	}
	// Use the same known, released movies for the studio route at both sizes.
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_studios (key,studio)
		SELECT key,? FROM catalog_titles WHERE key BETWEEN ? AND ?`, perfharness.SweepStudio, firstMovie, lastMovie); err != nil {
		return err
	}
	// Both libraries have the same recent playback used by Home and
	// Insights. Grow the older history so Insights still has to seek into
	// its requested window, and Home does not get a different popularity row.
	if _, err := tx.ExecContext(ctx, `INSERT INTO stats_plays
		(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,watched_ms,bytes,completed)
		SELECT CASE WHEN t.n=1 THEN 'route-sweep-play' ELSE 'route-sweep-play-' || CAST(t.n AS TEXT) END,
		       u.id,t.key,u.username,t.title,'plex','Sweep fixture','direct',
		       t.ended-60,t.ended,t.ended,60000,1024,1
		FROM auth_users u CROSS JOIN (
			SELECT key,title,n,CASE WHEN n=1 THEN CAST(? AS BIGINT) ELSE CAST(? AS BIGINT) END AS ended
			FROM (
				SELECT key,title,ROW_NUMBER() OVER (ORDER BY key) AS n
				FROM catalog_titles WHERE type='movie' AND adult=0 ORDER BY key LIMIT ?
			) ranked
		) t WHERE u.is_owner=1`, at, at-45*86400, scale.SweepFactor); err != nil {
		return err
	}
	if err := pinRouteSweepProbes(ctx, tx, at); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := checkRouteSweepDetailFixture(ctx, db); err != nil {
		return err
	}
	return checkRouteSweepFixture(ctx, db, scale)
}

// The sweep compares the same probe pages at both sizes. The generator deals
// credits from a deck whose favourites gain titles as the library grows, so
// the anchor movie's and the first show's people, and the episodes airing
// in the Upcoming window, would otherwise differ between the two libraries.
const (
	routeSweepPinnedPerson  = 2000000001 // first pinned person; one block per probe
	routeSweepPinnedMovies  = 12         // movies after the anchor in each pinned filmography
	routeSweepPinnedShows   = 2          // common shows in each pinned filmography
	routeSweepUpcomingShows = 2          // common shows with an episode in the Upcoming window
	routeSweepUnwatchedShow = 110        // a common show the measured viewer has not started at either size
	routeSweepPagePerson    = 2000000019 // first person pinned into the people pages
	routeSweepPageCredits   = 200        // movies per page person: more than any generated person at 10x
)

// routeSweepPagePeople are named to sort into the first, second and third
// 40-person round of an unfiltered people page at both sizes.
var routeSweepPagePeople = []string{"Aaa Sweep Star", "Eee Sweep Series", "Hhh Sweep Series"}

func pinRouteSweepProbes(ctx context.Context, tx *sql.Tx, at int64) error {
	var showProbe int64
	if err := tx.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE type='show' ORDER BY sort_title, key LIMIT 1`).Scan(&showProbe); err != nil {
		return fmt.Errorf("route sweep show probe: %w", err)
	}
	anchor := int64(core.MovieKey(perfharness.SweepAnchorMovie))
	type credit struct{ kind, name string }
	probes := []struct {
		key     int64
		credits []credit
	}{
		{anchor, []credit{{"director", "Sweep Director"}, {"writer", "Sweep Writer"}, {"writer", "Sweep Story Writer"},
			{"crew", "Sweep Producer"}, {"crew", "Sweep Editor"}, {"cast", "Sweep Lead"}, {"cast", "Sweep Co-Star"},
			{"cast", "Sweep Support"}, {"cast", "Sweep Villain"}, {"cast", "Sweep Friend"}, {"cast", "Sweep Neighbour"},
			{"cast", "Sweep Cameo"}}},
		{showProbe, []credit{{"cast", "Sweep Series Lead"}, {"cast", "Sweep Series Co-Star"}, {"cast", "Sweep Series Support"},
			{"cast", "Sweep Series Guest"}, {"writer", "Sweep Series Writer"}, {"crew", "Sweep Series Producer"}}},
	}
	// Each pinned person's filmography: the probe, the movies after the
	// anchor and the first common shows, all present at both sizes.
	filmography := make([]int64, 0, routeSweepPinnedMovies+routeSweepPinnedShows)
	for n := 1; n <= routeSweepPinnedMovies; n++ {
		filmography = append(filmography, int64(core.MovieKey(perfharness.SweepAnchorMovie+int64(n))))
	}
	for n := 1; n <= routeSweepPinnedShows; n++ {
		filmography = append(filmography, int64(core.ShowKey(int64(n))))
	}
	person := int64(routeSweepPinnedPerson)
	for _, probe := range probes {
		if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_credits WHERE key=? AND person_tmdb<>2000000000`, probe.key); err != nil {
			return err
		}
		for ord, c := range probe.credits {
			for _, key := range append([]int64{probe.key}, filmography...) {
				if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,role,kind,ord,thumb)
					VALUES (?,?,?,?,?,?,'/p.jpg') ON CONFLICT DO NOTHING`, key, person, c.name, c.name, c.kind, ord); err != nil {
					return err
				}
			}
			person++
		}
	}
	// "Closer to Your Taste" and "Under 105 Minutes" shelves come from the
	// viewer's model, whose candidates grow with the library. Give both
	// probes their own keywords and three genres no other title has, so no
	// candidate outside their pinned filmography is similar enough at either
	// size, and keep the anchor under the runtime that offers shorter picks.
	for _, probe := range probes {
		motif := "sweep anchor motif"
		if probe.key == showProbe {
			motif = "sweep series motif"
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_keywords WHERE key=?`, probe.key); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_keywords(key,keyword) VALUES (?,?)`, probe.key, motif); err != nil {
			return err
		}
		// The generated genres would make shows that exist only in the larger
		// library similar enough for the anchor's post-play.
		if _, err := tx.ExecContext(ctx, `DELETE FROM catalog_genres WHERE key=?`, probe.key); err != nil {
			return err
		}
		for _, genre := range []string{"Sweep Noir", "Sweep Satire", "Sweep Western"} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_genres(key,genre) VALUES (?,?) ON CONFLICT DO NOTHING`, probe.key, genre); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET runtime_sec=7140 WHERE key=?`, anchor); err != nil {
		return err
	}
	// The episode probe belongs to the first show, which has no stored
	// recommendations, so its post-play fell back to the viewer's model and
	// picked titles only the larger library has. Give it twelve movies from
	// the anchor's block the measured viewer has not watched at either size.
	var recs []string
	for _, n := range []int64{114, 115, 116, 117, 118, 119, 120, 121, 122, 123, 126, 127} {
		recs = append(recs, core.MovieKey(n).String())
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_crowd(key,fetched_at,pages,recs) VALUES (?,?,1,?)
		ON CONFLICT(key) DO UPDATE SET fetched_at=excluded.fetched_at, pages=excluded.pages, recs=excluded.recs`,
		int64(core.ShowKey(1)), at, strings.Join(recs, ",")); err != nil {
		return err
	}
	// A detail page reads aired seasons and series evidence once when its
	// shelves hold a show. The anchor's recommendations are all movies, so
	// add a common show the viewer has not started: its related shelf then
	// holds a show at both sizes.
	unwatched := core.ShowKey(routeSweepUnwatchedShow).String()
	if _, err := tx.ExecContext(ctx, `UPDATE catalog_crowd SET recs=recs || ',' || ? WHERE key=?`, unwatched, anchor); err != nil {
		return err
	}
	// An unfiltered people page checks the 500 most credited people in name
	// order, 40 per round, and reads series evidence in a round whose proof
	// credits include a show. Which generated people those rounds hold
	// differs by size, so pin one person into each round: credited on that
	// show (more popular than their movies) and on more movies than any
	// generated person has at 10x.
	for i, name := range routeSweepPagePeople {
		person := int64(routeSweepPagePerson + i)
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,role,kind,ord,thumb)
			VALUES (?,?,?,?,'cast',?,'/p.jpg')`, int64(core.ShowKey(routeSweepUnwatchedShow)), person, name, name, i); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,role,kind,ord,thumb)
			SELECT key,?,?,?,'cast',?,'/p.jpg' FROM (
				SELECT key FROM catalog_titles
				WHERE type='movie' AND sort_title NOT LIKE 'zzzz%' AND key NOT BETWEEN ? AND ?
				ORDER BY popularity, key LIMIT ?
			) m`, person, name, name, i, anchor, int64(core.MovieKey(perfharness.SweepAnchorMovie+95)), routeSweepPageCredits); err != nil {
			return err
		}
	}
	// Upcoming lists episodes released since yesterday that have aired. Give
	// the first common shows' final episode an air date a few hours ago.
	for n := 1; n <= routeSweepUpcomingShows; n++ {
		if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET released_ts=?
			WHERE key=(SELECT key FROM catalog_titles WHERE show_key=? AND type='episode' ORDER BY season DESC, episode DESC LIMIT 1)`,
			at-6*3600, int64(core.ShowKey(int64(n)))); err != nil {
			return err
		}
	}
	return nil
}

// Check the pinned detail and people probes independently of the household.
// These rows must have the same shape before and after a fixture copy.
func checkRouteSweepDetailFixture(ctx context.Context, db *sql.DB) error {
	for _, axis := range []struct {
		name, query string
		want        int
	}{
		{"pinned probe credits", "SELECT COUNT(*) FROM catalog_credits WHERE person_tmdb BETWEEN 2000000001 AND 2000000018", 18 * (1 + routeSweepPinnedMovies + routeSweepPinnedShows)},
		{"anchor credits", "SELECT COUNT(*) FROM catalog_credits WHERE key=1000000000000101", 13},
		{"episode probe recommendations", "SELECT COUNT(*) FROM catalog_crowd WHERE key=2000000000000001 AND recs LIKE '1000000000000114,%'", 1},
		{"probe-only genres", "SELECT COUNT(*) FROM catalog_genres WHERE genre IN ('Sweep Noir','Sweep Satire','Sweep Western')", 6},
		{"anchor genres", "SELECT COUNT(*) FROM catalog_genres WHERE key=1000000000000101", 3},
		{"anchor recommends the unwatched show", "SELECT COUNT(*) FROM catalog_crowd WHERE key=1000000000000101 AND recs LIKE '%,2000000000000110'", 1},
		{"unwatched show history", `SELECT COUNT(*) FROM state_history h JOIN auth_users u ON u.id=h.user_id
			WHERE u.is_owner=1 AND h.rating_key BETWEEN 4000000000000000+110*10000000 AND 4000000000000000+111*10000000-1`, 0},
		{"people page credits", "SELECT COUNT(*) FROM catalog_credits WHERE person_tmdb BETWEEN 2000000019 AND 2000000021", len(routeSweepPagePeople) * (1 + routeSweepPageCredits)},
	} {
		var got int
		if err := db.QueryRowContext(ctx, axis.query).Scan(&got); err != nil {
			return fmt.Errorf("route fixture %s: %w", axis.name, err)
		}
		if got != axis.want {
			return fmt.Errorf("route fixture %s: got %d, want %d", axis.name, got, axis.want)
		}
	}
	return nil
}

func checkRouteSweepFixture(ctx context.Context, db *sql.DB, scale perfharness.Scale) error {
	if err := checkRouteSweepAxes(ctx, db, []routeSweepAxis{
		{"catalogue items", "SELECT COUNT(*) FROM catalog_titles", scale.Rows()},
		{"collections", "SELECT COUNT(*) FROM collections_specs", 240 * scale.SweepFactor},
		{"collection members", "SELECT COUNT(*) FROM collections_members", 240*48*scale.SweepFactor + routeSweepAnchorCollectionMembers - 48},
		{"add-on collections", "SELECT COUNT(*) FROM collections_specs WHERE browse_group LIKE 'addon:%'", 80 * scale.SweepFactor},
		{"anchor person credits", "SELECT COUNT(*) FROM catalog_credits WHERE person_tmdb=2000000000 AND kind='cast'", 96},
		{"plugin items", "SELECT COUNT(*) FROM plugin_items", scale.PluginItems},
	}); err != nil {
		return err
	}
	if err := perfharness.CheckPluginShelfFixture(ctx, db, scale.PluginItems); err != nil {
		return err
	}
	return checkRouteSweepHousehold(ctx, db, scale)
}

type routeSweepAxis struct {
	name, query string
	want        int
}

func checkRouteSweepAxes(ctx context.Context, db *sql.DB, axes []routeSweepAxis) error {
	for _, axis := range axes {
		var got int
		if err := db.QueryRowContext(ctx, axis.query).Scan(&got); err != nil {
			return fmt.Errorf("route fixture %s: %w", axis.name, err)
		}
		if got != axis.want {
			return fmt.Errorf("route fixture %s: got %d, want %d", axis.name, got, axis.want)
		}
	}
	return nil
}

func checkRouteSweepHousehold(ctx context.Context, db *sql.DB, scale perfharness.Scale) error {
	const playlistsPerViewer = 3
	ownerHistory := scale.HistoryPerViewer * scale.SweepFactor
	// Three viewer shares scale with the library. The owner keeps one
	// share, and the other two are split evenly across the fixed household.
	if err := checkRouteSweepAxes(ctx, db, []routeSweepAxis{
		{"viewers", "SELECT COUNT(*) FROM auth_users", routeSweepHousehold},
		{"owners", "SELECT COUNT(*) FROM auth_users WHERE is_owner=1", 1},
		{"restricted viewers", "SELECT COUNT(*) FROM auth_users WHERE restricted=1 AND is_owner=0", 1},
		{"playlists", "SELECT COUNT(*) FROM state_playlists", routeSweepHousehold * playlistsPerViewer},
		{"watch history", "SELECT COUNT(*) FROM state_history", 3 * ownerHistory},
		{"owner in-progress items", "SELECT COUNT(*) FROM state_watch w JOIN auth_users u ON u.id=w.user_id WHERE u.is_owner=1 AND w.view_offset_ns>0", 48},
	}); err != nil {
		return err
	}
	minHistory := 2 * ownerHistory / (routeSweepHousehold - 1)
	maxHistory := (2*ownerHistory + routeSweepHousehold - 2) / (routeSweepHousehold - 1)
	rows, err := db.QueryContext(ctx, `SELECT u.id,u.is_owner,
		(SELECT COUNT(*) FROM state_playlists p WHERE p.user_id=u.id),
		(SELECT COUNT(*) FROM state_history h WHERE h.user_id=u.id)
		FROM auth_users u`)
	if err != nil {
		return fmt.Errorf("route fixture viewer activity: %w", err)
	}
	defer rows.Close()
	var viewerHistory int
	for rows.Next() {
		var id int64
		var owner, playlists, history int
		if err := rows.Scan(&id, &owner, &playlists, &history); err != nil {
			return fmt.Errorf("route fixture viewer activity: %w", err)
		}
		if playlists != playlistsPerViewer {
			return fmt.Errorf("route fixture viewer %d playlists: got %d, want %d", id, playlists, playlistsPerViewer)
		}
		low, high := minHistory, maxHistory
		if owner == 1 {
			low, high = ownerHistory, ownerHistory
		}
		if history < low || history > high {
			return fmt.Errorf("route fixture viewer %d watch history: got %d, want %d to %d", id, history, low, high)
		}
		viewerHistory += history
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if viewerHistory != 3*ownerHistory {
		return fmt.Errorf("route fixture household watch history: got %d, want %d", viewerHistory, 3*ownerHistory)
	}
	return nil
}

// The sweep advances on completion signals. This deadline only diagnoses a
// stuck worker; queue depth and slow fixture disks are not pass criteria.
const routeSweepHangTimeout = perfSweepSettleTimeout

const routeSweepMediUXSetID = "52895"
const routeSweepMediUXPosterID = "82600c88-25c0-4a47-8fe6-72f6b5ed697a"

// The public movie-set capture was pared down to the fields the client reads.
// Only the movie identity is replaced with the shared sweep anchor.
const routeSweepMediUXHeader = `"id":52895,"title":"Set #52895","creator":{"username":"sexten"},"language":"en","downloadCount":18,"downloadAverage":18,"updatedAt":"2026-06-12T03:17:56.000Z"`

//go:embed testdata/route-sweep-mediux/poster.avif
var routeSweepMediUXPoster []byte

type routeSweepMediUXLoopback struct {
	base      *url.URL
	transport http.RoundTripper
}

func (f routeSweepMediUXLoopback) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" || (r.URL.Host != mediux.APIHost && r.URL.Host != mediux.ImageHost) {
		return nil, fmt.Errorf("unexpected MediUX fixture origin")
	}
	local := r.Clone(r.Context())
	local.Host = r.URL.Host
	local.URL.Scheme, local.URL.Host = f.base.Scheme, f.base.Host
	return f.transport.RoundTrip(local)
}

func routeSweepMediUXTransport(t *testing.T) http.RoundTripper {
	t.Helper()
	listPath := fmt.Sprintf("/movies/%d/sets", perfharness.SweepAnchorMovie)
	setBody := fmt.Sprintf(`{"data":{"kind":"movieSet",%s,"movie":{"id":%d,"title":"Aaa Sweep Feature","poster":{"id":%q,"extension":"jpg","language":"en"}}}}`,
		routeSweepMediUXHeader, perfharness.SweepAnchorMovie, routeSweepMediUXPosterID)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		switch r.Host + r.URL.Path {
		case mediux.APIHost + "/config":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"languages":[{"code":"en"}]}}`))
		case mediux.APIHost + listPath:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{` + routeSweepMediUXHeader + `}]}`))
		case mediux.APIHost + "/movie-set/" + routeSweepMediUXSetID:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(setBody))
		case mediux.ImageHost + "/assets/w300/" + routeSweepMediUXPosterID + ".avif",
			mediux.ImageHost + "/assets/placeholder/" + routeSweepMediUXPosterID + ".avif":
			w.Header().Set("Content-Type", "image/avif")
			_, _ = w.Write(routeSweepMediUXPoster)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return routeSweepMediUXLoopback{base, server.Client().Transport}
}

func seedRouteSweepMediUX(ctx context.Context, a *App, owner perfharness.Viewer) (map[perfharness.MatrixRouteKey]perfharness.Step, error) {
	target := core.MovieKey(perfharness.SweepAnchorMovie).String()
	body := fmt.Sprintf(`{"input":%q,"setType":"movie","targetKey":%q}`, routeSweepMediUXSetID, target)
	req := httptest.NewRequest(http.MethodPost, mediuxAdminBase+"/preview", strings.NewReader(body)).WithContext(ctx)
	req.RemoteAddr = "127.0.0.1:1000"
	req.Header.Set("X-Ether-Admin-Token", owner.PlexToken)
	req.Header.Set("X-Ether-Request", "1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return nil, fmt.Errorf("creating owner MediUX preview: HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var preview struct {
		PreviewID string
		Set       mediuxSetCard
		Assets    []struct {
			ID, ImageURL, TargetKey string
			Allowed                 bool
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
		return nil, fmt.Errorf("decoding owner MediUX preview: %w", err)
	}
	if preview.PreviewID == "" || len(preview.Assets) != 1 || !preview.Assets[0].Allowed ||
		preview.Assets[0].TargetKey != target || preview.Set.SetID != routeSweepMediUXSetID || len(preview.Set.Thumbs) != 1 {
		return nil, fmt.Errorf("owner MediUX preview did not resolve a single poster for %s", target)
	}
	asset := preview.Assets[0]
	if asset.ID == "" || asset.ImageURL != mediuxAdminBase+"/previews/"+preview.PreviewID+"/images/"+asset.ID {
		return nil, fmt.Errorf("owner MediUX preview omitted its scoped image link")
	}
	thumbnail := preview.Set.Thumbs[0]["imageUrl"]
	if thumbnail != mediuxAdminBase+"/thumbnails/movie/"+routeSweepMediUXSetID+"?kind=poster" {
		return nil, fmt.Errorf("MediUX set omitted its thumbnail link")
	}
	library, err := a.artwork.CreateMediUXLibrary(ctx, owner.ID, artworkservice.MediUXLibraryJob{
		Options: mediux.LibraryOptions{Type: core.TypeMovie},
		Phase:   "ready",
		Samples: []artworkservice.MediUXLibrarySample{{
			Key: target, Title: "Aaa Sweep Feature", Creator: preview.Set.Creator.Username,
			Image: mediux.Art{ID: routeSweepMediUXPosterID, Extension: "jpg"}, Kind: mediux.Poster,
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("seeding owner MediUX library preview: %w", err)
	}
	libraryPath := mediuxAdminBase + "/libraries"
	read := func(path string, accept func([]byte) bool) perfharness.Step {
		return perfharness.Step{Path: strings.TrimPrefix(path, "/ether/api"), Class: "static", ExpectedStatus: http.StatusOK, Accept: accept}
	}
	isPoster := func(body []byte) bool { return bytes.Equal(body, routeSweepMediUXPoster) }
	hasSet := func(body []byte) bool {
		var list struct{ Sets []mediuxSetCard }
		return json.Unmarshal(body, &list) == nil && len(list.Sets) == 1 &&
			list.Sets[0].SetID == routeSweepMediUXSetID && list.Sets[0].SetType == mediux.Movie
	}
	return map[perfharness.MatrixRouteKey]perfharness.Step{
		{Surface: "console", Method: http.MethodGet, Pattern: libraryPath}:                                            read(libraryPath, func(body []byte) bool { return bytes.Contains(body, []byte(library.ID)) }),
		{Surface: "console", Method: http.MethodGet, Pattern: libraryPath + "/languages"}:                             read(libraryPath+"/languages", func(body []byte) bool { return bytes.Contains(body, []byte(`"en"`)) }),
		{Surface: "console", Method: http.MethodGet, Pattern: libraryPath + "/{job}/images/{key}"}:                    read(libraryPath+"/"+library.ID+"/images/"+target, isPoster),
		{Surface: "console", Method: http.MethodGet, Pattern: mediuxAdminBase + "/sets"}:                              read(mediuxAdminBase+"/sets?targetKey="+target, hasSet),
		{Surface: "console", Method: http.MethodGet, Pattern: mediuxAdminBase + "/previews/{preview}/images/{asset}"}: read(asset.ImageURL, isPoster),
		{Surface: "console", Method: http.MethodGet, Pattern: mediuxAdminBase + "/thumbnails/{kind}/{id}"}:            read(thumbnail, isPoster),
	}, nil
}

func TestRouteSweepMediUXFixturesSurviveColdOpen(t *testing.T) {
	ctx := t.Context()
	if target, ok := store.NewTestPostgresTarget(t); ok {
		t.Setenv(config.DatabaseURLEnv, target)
	}
	dir := t.TempDir()
	options := Options{fixtureNow: perfGateNow, fixtureMediUXTransport: routeSweepMediUXTransport(t)}
	initial := setupTestAppIn(t, dir, true, options, nil)
	if err := initial.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := initial.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	movie := core.Title{Key: core.MovieKey(perfharness.SweepAnchorMovie), Type: core.TypeMovie, Title: "Aaa Sweep Feature",
		IDs: core.IDs{TMDB: perfharness.SweepAnchorMovie}, Released: perfGateNow().AddDate(-1, 0, 0)}
	if err := initial.catalog.UpsertTitle(ctx, movie, true); err != nil {
		t.Fatal(err)
	}
	reads, err := seedRouteSweepMediUX(ctx, initial, perfharness.Viewer{ID: owner.ID, PlexToken: "test-owner"})
	if err != nil {
		t.Fatal(err)
	}
	initial.Close()
	cold := setupTestAppIn(t, dir, true, options, nil)
	server := httptest.NewServer(cold.Handler())
	defer server.Close()

	check := func(method, path string, authorized bool, status int, contentType string, accept func([]byte) bool) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if authorized {
			req.Header.Set("X-Ether-Admin-Token", "test-owner")
			req.Header.Set("X-Ether-Request", "1")
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != status || !strings.HasPrefix(resp.Header.Get("Content-Type"), contentType) || accept != nil && !accept(data) {
			t.Errorf("%s %s returned HTTP %d, %q, %d bytes", method, path, resp.StatusCode, resp.Header.Get("Content-Type"), len(data))
		}
	}
	for key, step := range reads {
		contentType := "image/avif"
		if key.Pattern == mediuxAdminBase+"/sets" || key.Pattern == mediuxAdminBase+"/libraries" ||
			key.Pattern == mediuxAdminBase+"/libraries/languages" {
			contentType = "application/json"
		}
		path := "/ether/api" + step.Path
		check(http.MethodGet, path, true, http.StatusOK, contentType, step.Accept)
		check(http.MethodHead, path, true, http.StatusOK, contentType, func(body []byte) bool { return len(body) == 0 })
	}
	check(http.MethodGet, mediuxAdminBase+"/sets", true, http.StatusBadRequest, "application/json", nil)
	check(http.MethodGet, mediuxAdminBase+"/previews/unknown/images/unknown", true, http.StatusGone, "application/json", nil)
	check(http.MethodGet, mediuxAdminBase+"/sets?targetKey="+movie.Key.String(), false, http.StatusUnauthorized, "application/json", nil)
}

func replayScalingRoutes(t *testing.T, ctx context.Context, initial *App, opts Options, viewers []perfharness.Viewer, scale perfharness.Scale, workerCount int, shard routeSweepShard, sqliteSetup chan struct{}, startReplay func(), plan func(perfharness.SweepKey), progress func(perfharness.SweepKey, perfharness.SweepSample)) perfharness.SweepResults {
	t.Helper()
	if len(viewers) < 2 {
		t.Fatal("route sweep requires an owner and a separate viewer")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.Header.Get("X-Api-Key") == "route-sweep-arr" {
			switch r.URL.Path {
			case "/fixture-arr/api/v3/rootfolder":
				_, _ = w.Write([]byte(`[{"id":1,"path":"/fixture/movies"}]`))
				return
			case "/fixture-arr/api/v3/qualityprofile":
				_, _ = w.Write([]byte(`[{"id":1,"name":"Fixture quality"}]`))
				return
			case "/fixture-arr/api/v3/tag", "/fixture-arr/api/v3/movie":
				_, _ = w.Write([]byte(`[]`))
				return
			}
		}
		initial.Handler().ServeHTTP(w, r)
	}))
	defer server.Close()
	initial.frontends.start(ctx, server.Listener.Addr())
	mcpArgs, err := seedRouteSweepMCP(ctx, initial, viewers, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := seedRouteSweepApp(ctx, initial, viewers, opts.DataDir, scale); err != nil {
		t.Fatal(err)
	}
	mediuxReads, err := seedRouteSweepMediUX(ctx, initial, viewers[0])
	if err != nil {
		t.Fatal(err)
	}
	port := server.Listener.Addr().(*net.TCPAddr).Port
	runner := perfharness.NewRunner(port, true, viewers)
	runner.SetSweepReadFixtures(mediuxReads)
	runner.ReverseSweepOrder(os.Getenv(routeSweepReverseEnv) == "1")
	defer runner.Close()
	runner.SetRequestTime(perfGateNow())
	runner.SetTimeout(routeSweepHangTimeout)
	surfaces := map[string]bool{
		"plex": true, "jellyfin": true, "emby": true, "vela": true, "console": true, "stremio": true,
	}
	inventory := perfMatrixInventory(t, initial, surfaces, nil, true)
	checkReplicaRoutes := func(a *App) error {
		routes, err := perfMountedFrontendRoutes(a, surfaces)
		if err != nil {
			return err
		}
		for _, surface := range slices.Sorted(maps.Keys(routes)) {
			if !slices.Equal(routes[surface], inventory[surface]) {
				return fmt.Errorf("%s frontend routes differ from the scale's fixture inventory", surface)
			}
		}
		return nil
	}
	if initial.extendRT == nil || initial.extendRT.tools == nil {
		t.Fatal("MCP tools are unavailable")
	}
	var readTools []perfharness.SweepTool
	for _, tool := range initial.extendRT.tools.Visible(ctx, tools.Principal{
		ViewerID: viewers[0].ID, IsOwner: true, Surface: "mcp", Scopes: []string{"read"},
	}) {
		var schema map[string]any
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		readTools = append(readTools, perfharness.SweepTool{Name: tool.Name, Schema: schema, FixtureArgs: mcpArgs[tool.Name]})
	}
	if len(readTools) == 0 {
		t.Fatal("MCP read tool inventory is empty")
	}
	var closeWorkers []func()
	stats := &routeSweepSetupStats{}
	defer func() {
		for _, closeWorker := range closeWorkers {
			closeWorker()
		}
		// Each App's background work is counted when it closes.
		t.Logf("route sweep background work:%s", stats.backgroundTable())
	}()
	setup := func() ([]perfharness.SweepWorker, error) {
		start := time.Now()
		defer func() { stats.workersReady.Store(int64(time.Since(start))) }()
		settleCtx, cancel := context.WithTimeout(ctx, routeSweepHangTimeout)
		defer cancel()
		database := initial.cfg.Read().Database.URL
		// A running server's maintenance gives a table planner statistics
		// once its row count is ten times what they record. The seed adds
		// rows after startup analysed the fixture, so plan the snapshot
		// with the statistics that maintenance would have installed: not
		// with a 0-row record for a library the seed just filled.
		for {
			if err := initial.waitForIdle(settleCtx); err != nil {
				return nil, fmt.Errorf("waiting for fixture background work: %w", err)
			}
			err := routeSweepRefreshStatistics(settleCtx, initial.db)
			if err == nil {
				break
			}
			if !errors.Is(err, store.ErrPlannerStatisticsSchemaChanged) || settleCtx.Err() != nil {
				return nil, fmt.Errorf("refreshing the fixture's planner statistics: %w", err)
			}
			// An index can be installed while its scratch analysis runs.
			// The stale statistics were discarded. Settle again and use the
			// current schema within the existing setup deadline.
			t.Logf("restarting fixture planner statistics after schema change: %v", err)
		}
		// A truncating checkpoint is busy while a reader still holds a
		// snapshot, such as a request the seed started that is finishing
		// after the queues went idle. Wait for the work again and retry; a
		// checkpoint that never completes fails at the hang timeout.
		for {
			if err := initial.waitForIdle(settleCtx); err != nil {
				return nil, fmt.Errorf("waiting for fixture background work: %w", err)
			}
			if os.Getenv(PerfGatePGEnv) != "" {
				break
			}
			var busy, log, checkpointed int
			if err := initial.db.QueryRowContext(settleCtx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &checkpointed); err != nil {
				return nil, fmt.Errorf("fixture WAL checkpoint did not finish: %w", err)
			}
			if busy == 0 {
				break
			}
			select {
			case <-settleCtx.Done():
				return nil, fmt.Errorf("fixture WAL checkpoint did not finish: %w", settleCtx.Err())
			case <-time.After(50 * time.Millisecond):
			}
		}
		initial.Close()
		makeClone, err := routeSweepSnapshot(t, ctx, opts.DataDir, database)
		if err != nil {
			return nil, err
		}
		planDir := t.TempDir()
		plan, err := makeClone(planDir, workerCount)
		if err != nil {
			return nil, err
		}
		if err := withRouteSweepSetup(ctx, sqliteSetup, func() error {
			_, err := plan.restore(false)
			return err
		}); err != nil {
			return nil, err
		}
		// Plan inspection and table counts must not warm the serving clones.
		// The SQLite plan reader has the commit work's TEMP queue tables, so
		// the statements a write runs at commit are planned like any other.
		var planDB *sql.DB
		if keep := os.Getenv("ETHER_ROUTE_SWEEP_KEEP_PLAN"); keep != "" && plan.url == "" {
			// A local run can keep the planning clone, the database every
			// estimate in the report was read from, to inspect its plans.
			if err := cloneFile(filepath.Join(planDir, "ether.db"), filepath.Join(keep, fmt.Sprintf("route_x%d.db", scale.SweepFactor))); err != nil {
				return nil, fmt.Errorf("keeping the planning clone: %w", err)
			}
		}
		if plan.url == "" {
			planDB, err = store.OpenSQLitePlanReader(filepath.Join(planDir, "ether.db"), 1)
		} else {
			planDB, err = store.OpenPostgresMonitor(plan.url)
		}
		if err != nil {
			return nil, err
		}
		closeWorkers = append(closeWorkers, func() { planDB.Close() })
		plans := newRouteSweepPlans(planDB)
		if plan.url != "" && os.Getenv("ETHER_ROUTE_SWEEP_PLAN_EVIDENCE") == "1" {
			plans.planEvidence = reportSelectedSweepPlans(scale.SweepFactor)
		}
		workers := make([]perfharness.SweepWorker, 0, workerCount)
		for n := range workerCount {
			workerDir := t.TempDir()
			if err := copyRouteSweepFiles(opts.DataDir, workerDir); err != nil {
				return nil, err
			}
			replica, err := makeClone(workerDir, n)
			if err != nil {
				return nil, err
			}
			workerOpts := opts
			workerOpts.DataDir = workerDir
			cfg, err := config.Open(workerDir)
			if err != nil {
				return nil, err
			}
			err = cfg.Update(func(c *config.Config) error {
				c.Database.URL = replica.url
				return nil
			})
			cfg.Close()
			if err != nil {
				return nil, err
			}
			if startReplay != nil {
				if err := replica.prepare(); err != nil {
					return nil, fmt.Errorf("preparing sweep worker %d: %w", n, err)
				}
			}
			worker, closeWorker := newRouteSweepWorker(ctx, workerOpts, replica, plans, checkReplicaRoutes, sqliteSetup, stats, scale.PluginItems > 0)
			workers = append(workers, worker)
			closeWorkers = append(closeWorkers, closeWorker)
		}
		return workers, nil
	}
	restricted := viewers[perfharness.RestrictedViewer]
	policy, err := initial.users.PolicyUser(ctx, restricted.ID)
	if err != nil {
		t.Fatalf("reading restricted viewer share: %v", err)
	}
	restricted.AllowedLibraries = policy.AllowedLibraries
	setupAndStart := func() ([]perfharness.SweepWorker, error) {
		workers, err := setup()
		if err == nil && startReplay != nil {
			startReplay()
		}
		return workers, err
	}
	results, err := runner.SweepRoutes(ctx, viewers[0], viewers[1], restricted, inventory, filepath.Join("..", "conform", "profiles"), routeSweepSkips(), readTools, shard.includes, plan, setupAndStart, progress)
	t.Logf("route sweep setup (%d workers): %s", workerCount, stats)
	if err != nil {
		t.Error(err)
	}
	if len(results) == 0 {
		t.Error("empty route scaling sweep")
	}
	return results
}

func withRouteSweepSetup(ctx context.Context, slot chan struct{}, setup func() error) error {
	if slot != nil {
		select {
		case slot <- struct{}{}:
			defer func() { <-slot }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return setup()
}

func newRouteSweepWorker(ctx context.Context, opts Options, replica routeSweepReplica, plans *routeSweepPlans, checkRoutes func(*App) error, sqliteSetup chan struct{}, stats *routeSweepSetupStats, pluginShelf bool) (perfharness.SweepWorker, func()) {
	opts.fixtureSweepNotifications = true
	var serving sync.RWMutex
	var active, current *App
	var stopApp context.CancelFunc
	var lifeMu sync.Mutex
	var life routeSweepLife
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serving.RLock()
		defer serving.RUnlock()
		if active == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if replica.watch != nil && isMeasuredSweepTag(r.Header.Get(PerfTagHeader)) {
			lifeMu.Lock()
			if life.changed == nil && life.watchErr == nil {
				life.changed, life.watchErr = replica.watch(ctx, active)
			}
			lifeMu.Unlock()
		}
		active.Handler().ServeHTTP(w, r)
	}))
	var domain string
	// endLife ends the watch on the current cold life and reports whether
	// the next cold App can reuse its database.
	endLife := func() (bool, error) {
		lifeMu.Lock()
		ended := life
		life = routeSweepLife{}
		lifeMu.Unlock()
		if ended.watchErr != nil {
			return false, ended.watchErr
		}
		if ended.changed == nil {
			if current != nil && replica.watch != nil {
				stats.changed(&ended)
			}
			return false, nil
		}
		tables, err := ended.changed()
		if err != nil {
			return false, err
		}
		if ended.wrote != "" || ended.setupWrote {
			stats.changed(&ended)
			return false, nil
		}
		stats.appWrote(tables)
		return true, nil
	}
	closeApp := func() {
		if current != nil {
			current.perf.waitTraces()
			stats.background(true, store.LineageBackground(domain))
			stopApp()
			server.CloseClientConnections()
			serving.Lock()
			active = nil
			serving.Unlock()
			current.perf.waitTraces()
			current.Close()
			current = nil
		}
	}
	recent := map[string]PerfTraceRecord{}
	return perfharness.SweepWorker{
		Port:        server.Listener.Addr().(*net.TCPAddr).Port,
		ConfirmWarm: os.Getenv(perfCIReleaseGateEnv) == "1",
		Cold: func(forceRestore bool) error {
			coldStart := time.Now()
			// Read the watch while the previous App is still open, so its
			// shutdown, like its startup, is part of a cold App.
			keep, err := endLife()
			if err != nil {
				return fmt.Errorf("checking the previous cold life's database: %w", err)
			}
			appCtx, stop := context.WithCancel(ctx)
			var a *App
			if err := withRouteSweepSetup(ctx, sqliteSetup, func() error {
				closeApp()
				restoreStart := time.Now()
				how, err := replica.restore(keep && !forceRestore)
				if err != nil {
					return fmt.Errorf("restoring cold fixture: %w", err)
				}
				stats.restored(how, time.Since(restoreStart))
				a, err = New(appCtx, opts)
				if err != nil {
					return fmt.Errorf("starting cold fixture: %w", err)
				}
				if pluginShelf {
					// The seeded plugin library is a host kind, which each
					// App registers in memory, as the matrix gate does.
					if _, err := registerPerfPluginShelfFixture(appCtx, a, opts.DataDir); err != nil {
						a.Close()
						return fmt.Errorf("registering the plugin shelf fixture: %w", err)
					}
				}
				return nil
			}); err != nil {
				stop()
				return err
			}
			current, stopApp = a, stop
			a.catalog.FreezeCacheMinute()
			a.frontends.start(appCtx, server.Listener.Addr())
			if err := checkRoutes(a); err != nil {
				closeApp()
				return fmt.Errorf("cold fixture route inventory: %w", err)
			}
			a.perf.mu.Lock()
			a.perf.asyncTrace = true
			a.perf.sweepCollect = true
			a.perf.sweepSettle = a.settleRouteSweepApp
			a.perf.sweepTrace = func(rec PerfTraceRecord) {
				recent[rec.Tag] = rec
			}
			a.perf.mu.Unlock()
			settleCtx, cancel := context.WithTimeout(ctx, routeSweepHangTimeout)
			defer cancel()
			if err := a.waitForIdle(settleCtx); err != nil {
				return fmt.Errorf("waiting for cold fixture startup: %w", err)
			}
			if domain, err = store.LineageDomain(settleCtx, a.db); err != nil {
				return fmt.Errorf("naming the cold fixture's database: %w", err)
			}
			stats.background(false, store.LineageBackground(domain))
			// Startup work can populate different catalogue entries at each
			// scale. Start the measured cold route with a fresh read generation.
			a.catalog.CatalogueSourcesChanged()
			serving.Lock()
			active = a
			serving.Unlock()
			stats.coldNanos.Add(int64(time.Since(coldStart)))
			return nil
		},
		BeforeCold: func() {
			// Live TV keeps source settings for 30 wall-clock seconds.
			// Startup and setup take longer at the larger scale, so whether
			// a cold route read a source depended on how long they took.
			// It reads every source it needs, at both scales. Viewer
			// availability is checked every 30 seconds in the same way.
			current.livetv.ExpireSourceCache()
			current.livetv.ExpireAppAvailability()
			// Setup requests can hydrate the whole small page by chance.
			// Measure every cold route from the same empty title cache, as
			// the gate's cold Home samples do.
			current.catalog.ClearTitleSnapshots()
		},
		IssueWebCode: func(ctx context.Context, viewerID int64) (string, error) {
			grants, err := identity.NewGrants(current.db, current.users, time.Hour, nil, current.cfg)
			if err != nil {
				return "", err
			}
			return grants.IssueWebCode(ctx, viewerID)
		},
		Trace: func(tag string) (perfharness.TraceRecord, perfharness.SweepWork, error) {
			current.perf.waitTraces()
			current.perf.mu.Lock()
			rec := recent[tag]
			clear(recent)
			current.perf.mu.Unlock()
			wrote := rec.Unsettled || rec.Writes != 0 || rec.WriteTransactions != 0
			lifeMu.Lock()
			if life.changed != nil || life.watchErr != nil {
				switch {
				case isMeasuredSweepTag(tag):
					route := routeSweepTagRoute(tag)
					if !slices.Contains(life.routes, route) {
						life.routes = append(life.routes, route)
					}
					if wrote && life.wrote == "" {
						life.wrote = route
					}
				case wrote:
					life.setupWrote = true
				}
			}
			lifeMu.Unlock()
			trace := perfharness.TraceRecord{
				Registration: rec.Registration, Unsettled: rec.Unsettled, Tag: rec.Tag, Method: rec.Method,
				Status: rec.Status, Queries: rec.Queries, Reads: rec.Reads, Writes: rec.Writes,
				WriteTransactions: rec.WriteTransactions, Rows: rec.Rows, DBTime: rec.DBTime,
			}
			trace.SetSweepFailureTiming(rec.Reason, rec.Phase, rec.Phases)
			if rec.Unsettled || !isMeasuredSweepTag(rec.Tag) {
				return trace, perfharness.SweepWork{}, nil
			}
			work, err := plans.measure(ctx, rec.Statements)
			if err == nil && len(rec.Unattributed) != 0 {
				err = routeSweepUnattributed(rec.Unattributed)
			}
			return trace, work, err
		},
	}, func() {
		// No cold start follows, so only release the watch.
		if life.changed != nil {
			_, _ = life.changed()
		}
		closeApp()
		server.Close()
	}
}

func (a *App) settleRouteSweepApp(ctx context.Context) bool {
	if a.waitForIdle(ctx) != nil {
		return false
	}
	if wait := a.perf.sweepNotificationEnqueues; wait != nil && wait(ctx) != nil {
		return false
	}
	if a.stats != nil {
		if a.stats.WaitForPlaybackDeviceAllocations(ctx) != nil {
			return false
		}
		// PlaybackInfo can enqueue a timeline rekey from a detached source
		// whose SQL is attributed by lineage. Join it before copying stats.
		if tag, _ := ctx.Value(perfRequestTag{}).(string); strings.HasSuffix(routeSweepTagRoute(tag), "/PlaybackInfo") {
			if a.stats.FlushTimeline(ctx) != nil {
				return false
			}
		}
	}
	return a.waitForIdle(ctx) == nil
}

// routeSweepUnattributed fails a request during which the database ran
// work that no request started and no origin names: it may be the
// request's own work, lost from its count. The report names call sites,
// never SQL text, which can carry literals.
func routeSweepUnattributed(statements []store.StatementStat) error {
	var total int64
	sites := map[string]bool{}
	for _, st := range statements {
		total += st.Count
		site, _, _ := strings.Cut(st.Site, " < ")
		if site == "" {
			site = "unknown site"
		}
		sites[site] = true
	}
	hint := ""
	if !store.TracebackAncestors() {
		hint = " (run with GODEBUG=tracebackancestors=16 to trace work whose starting goroutine has exited)"
	}
	return fmt.Errorf("unattributed database work during the request: %d statements no request started and no origin names, at %s%s", total, strings.Join(slices.Sorted(maps.Keys(sites)), ", "), hint)
}

func copyRouteSweepFiles(src, dst string) error {
	return filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case entry.IsDir():
			return os.MkdirAll(target, 0o700)
		case strings.HasPrefix(rel, "ether.db") || rel == "trace.jsonl":
			return nil
		case entry.Type() == fs.ModeSymlink:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case entry.Type().IsRegular():
			return cloneFile(path, target)
		}
		return nil
	})
}

// routeSweepRestore says how a cold start got its database.
type routeSweepRestore int

const (
	// PostgreSQL: no request of the previous cold life wrote, so the next
	// cold App reuses its database.
	routeSweepReused routeSweepRestore = iota
	// SQLite: a copy-on-write clone of the fixture, the same cost at any size.
	routeSweepCloned
	// SQLite: a byte copy, on a file system without clones.
	routeSweepCopied
	// PostgreSQL: dropped and created again from the sealed template.
	routeSweepRecreated
)

// routeSweepSetupStats is the harness's own per-route setup cost at one scale.
// None of it is part of a route's measurement.
type routeSweepSetupStats struct {
	workersReady                             atomic.Int64
	colds, reused, cloned, copied, recreated atomic.Int64
	restoreNanos, coldNanos                  atomic.Int64

	// Background work by origin, from App start until its startup work is
	// idle, and from then until the App closes.
	mu                 sync.Mutex
	startup, serving   map[string]*routeSweepBackground
	startups, closings int64
	// Why a cold start could not reuse its database.
	wrote     map[string]int // a measured request wrote or did not settle
	setup     int            // a set-up request inside the watch wrote
	unwatched int            // no measured request ran, so nothing was watched
	// Lives in which the App changed a table while no traced request wrote.
	appWrites map[string]int
}

type routeSweepBackground struct {
	named            bool
	apps, statements int64
	most             int64
}

// background adds one App's background work in phase.
func (s *routeSweepSetupStats) background(serving bool, work []store.BackgroundWork) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &s.startup
	if serving {
		m = &s.serving
		s.closings++
	} else {
		s.startups++
	}
	if *m == nil {
		*m = map[string]*routeSweepBackground{}
	}
	for _, w := range work {
		key := w.Origin
		if !w.Named {
			key = "unnamed at " + w.Origin
		}
		b := (*m)[key]
		if b == nil {
			b = &routeSweepBackground{named: w.Named}
			(*m)[key] = b
		}
		b.apps++
		b.statements += w.Statements
		b.most = max(b.most, w.Statements)
	}
}

// backgroundTable reports each origin's background statements per App.
func (s *routeSweepSetupStats) backgroundTable() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, phase := range []struct {
		name string
		m    map[string]*routeSweepBackground
		apps int64
	}{{"from App start until startup work is idle", s.startup, s.startups}, {"while serving the sweep", s.serving, s.closings}} {
		fmt.Fprintf(&b, "\nbackground statements %s (%d Apps):\n| Origin | Apps that ran it | Statements | Mean per App | Most in one App |\n|---|---:|---:|---:|---:|\n", phase.name, phase.apps)
		keys := slices.SortedFunc(maps.Keys(phase.m), func(x, y string) int { return cmp.Compare(phase.m[y].statements, phase.m[x].statements) })
		for _, key := range keys {
			w := phase.m[key]
			mean := int64(0)
			if phase.apps > 0 {
				mean = w.statements / phase.apps
			}
			fmt.Fprintf(&b, "| %s | %d | %d | %d | %d |\n", key, w.apps, w.statements, mean, w.most)
		}
	}
	return b.String()
}

func (s *routeSweepSetupStats) restored(how routeSweepRestore, d time.Duration) {
	s.colds.Add(1)
	s.restoreNanos.Add(int64(d))
	switch how {
	case routeSweepReused:
		s.reused.Add(1)
	case routeSweepCloned:
		s.cloned.Add(1)
	case routeSweepCopied:
		s.copied.Add(1)
	case routeSweepRecreated:
		s.recreated.Add(1)
	}
}

// changed records why a cold life's database is not reused.
func (s *routeSweepSetupStats) changed(life *routeSweepLife) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case life.wrote != "":
		if s.wrote == nil {
			s.wrote = map[string]int{}
		}
		s.wrote[life.wrote]++
	case life.setupWrote:
		s.setup++
	default:
		s.unwatched++
	}
}

// appWrote records the tables a cold life changed outside traced writes.
func (s *routeSweepSetupStats) appWrote(tables []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, table := range tables {
		if s.appWrites == nil {
			s.appWrites = map[string]int{}
		}
		s.appWrites[table]++
	}
}

func (s *routeSweepSetupStats) String() string {
	text := fmt.Sprintf("workers ready in %s; %d cold starts (%d reused the database, %d cloned, %d copied, %d recreated); restoring took %s and cold starts %s in total",
		time.Duration(s.workersReady.Load()).Round(time.Millisecond), s.colds.Load(), s.reused.Load(), s.cloned.Load(), s.copied.Load(), s.recreated.Load(),
		time.Duration(s.restoreNanos.Load()).Round(time.Millisecond), time.Duration(s.coldNanos.Load()).Round(time.Millisecond))
	if s.copied.Load() != 0 {
		text += ". This file system has no copy-on-write clones, so each changed database was copied whole: run the sweep on APFS, XFS or btrfs"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := func(m map[string]int, unit string) string {
		keys := slices.Sorted(maps.Keys(m))
		for i, key := range keys {
			if m[key] > 1 {
				keys[i] = fmt.Sprintf("%s (%d %s)", key, m[key], unit)
			}
		}
		return strings.Join(keys, "; ")
	}
	if len(s.wrote) != 0 {
		text += ". Restored after these routes wrote or left work running: " + list(s.wrote, "times")
	}
	if len(s.appWrites) != 0 {
		text += ". While routes were measured, the App's own background work changed: " + list(s.appWrites, "lives")
	}
	if s.setup != 0 {
		text += fmt.Sprintf(". Restored %d times after a set-up request wrote while a route was watched", s.setup)
	}
	if s.unwatched != 0 {
		text += fmt.Sprintf(". Restored %d times after a cold start that measured no request", s.unwatched)
	}
	return text
}

// routeSweepLife is what one cold life of a worker's App did to its database.
// The watch starts at the life's first measured request: the writes the App
// makes as it starts and the set-up requests' writes (signing in, for one)
// happen on every cold start, on a fresh copy too, and are part of starting
// a cold App.
type routeSweepLife struct {
	// changed reports the tables any connection changed since the watch
	// started. Nil until the first measured request.
	changed    func() ([]string, error)
	watchErr   error
	routes     []string // the measured routes, in order
	wrote      string   // the first measured route that wrote or did not settle
	setupWrote bool     // a set-up request wrote inside the watch
}

// routeSweepTagRoute names a measured request by its sweep tag,
// phase|client|request|sequence, without the phase and sequence.
func routeSweepTagRoute(tag string) string {
	_, route, _ := strings.Cut(tag, "|")
	if i := strings.LastIndexByte(route, '|'); i >= 0 {
		route = route[:i]
	}
	return strings.TrimSpace(strings.ReplaceAll(route, "|", " "))
}

// routeSweepReplica is one copy of the sealed fixture, for a worker or the
// planner.
type routeSweepReplica struct {
	url string
	// prepare copies a PostgreSQL serving replica during setup, before the
	// other scale can begin. The first cold start consumes this pristine copy.
	prepare func() error
	// restore runs before each cold start. A cold start is a cold App: a new
	// process state, pools and caches. With keep, no request of the previous
	// cold life wrote, and the replica may be reused; otherwise it becomes
	// the sealed fixture again.
	restore func(keep bool) (routeSweepRestore, error)
	// watch starts watching the replica for changes made through any
	// connection, and returns the function that lists the changed tables.
	// Without it every cold start restores the replica.
	watch func(ctx context.Context, a *App) (func() ([]string, error), error)
}

type routeSweepClone func(dir string, replica int) (routeSweepReplica, error)

// routeSweepSnapshot seals the fixture once and gives every replica a restore
// that runs before each cold start. SQLite replicas are copy-on-write clones,
// made again for every cold start. A PostgreSQL replica is a full copy of the
// template, so it is copied again only after a cold life in which a request
// wrote: a measured request (GET and HEAD never should, so the gate already
// fails it), or a set-up request after measuring began. Every other change
// in the life is the App's own: its startup work and its background loops
// write on a fresh copy too, at times of their own. The database's change
// counters name those tables in the setup report, so a new background writer
// shows up there; they cannot decide reuse, since no cold life is without
// them.
func routeSweepSnapshot(t *testing.T, ctx context.Context, dir, database string) (routeSweepClone, error) {
	if os.Getenv(PerfGatePGEnv) == "" {
		pristine := filepath.Join(t.TempDir(), "pristine.db")
		if err := os.Rename(filepath.Join(dir, "ether.db"), pristine); err != nil {
			return nil, err
		}
		return func(workerDir string, _ int) (routeSweepReplica, error) {
			live := filepath.Join(workerDir, "ether.db")
			// A copy-on-write clone takes milliseconds at any size, less
			// than proving the previous life changed nothing, so every
			// cold start gets one.
			return routeSweepReplica{
				restore: func(bool) (routeSweepRestore, error) {
					if err := removeRouteSweepSQLiteSidecars(live); err != nil {
						return 0, err
					}
					cloned, err := cloneOrCopyFile(pristine, live)
					if err != nil {
						return 0, err
					}
					if cloned {
						return routeSweepCloned, nil
					}
					return routeSweepCopied, nil
				},
			}, nil
		}, nil
	}
	u, err := url.Parse(database)
	if err != nil {
		return nil, err
	}
	name := strings.TrimPrefix(u.Path, "/")
	// Only clone the disposable database generated by perfGatePostgres.
	if !strings.HasPrefix(name, "ether_gate_route_") || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz_0123456789") != "" {
		return nil, fmt.Errorf("unexpected sweep database name")
	}
	admin, err := sql.Open(store.PostgresDriverName, os.Getenv(PerfGatePGEnv))
	if err != nil {
		return nil, err
	}
	var version int
	if err := admin.QueryRowContext(ctx, "SHOW server_version_num").Scan(&version); err != nil {
		admin.Close()
		return nil, fmt.Errorf("reading sweep PostgreSQL version: %w", err)
	}
	strategy := ""
	if version >= 150000 {
		// A changed replica needs a full copy of the sealed fixture. WAL_LOG
		// logs every copied block and repeatedly forces WAL-driven checkpoints
		// when two workers clone the large fixture. FILE_COPY logs directory
		// copies and preserves the same data, indexes and planner statistics.
		// PostgreSQL 14 already uses file copying and has no STRATEGY clause.
		strategy = " STRATEGY FILE_COPY"
	}
	// The seed database is already closed. Seal it and use it directly as
	// the template for both planning and serving replicas.
	if err := drainRouteSweepDatabase(ctx, admin, name); err != nil {
		admin.Close()
		return nil, err
	}
	cleanup := func(database string) {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := dropRouteSweepDatabase(cleanup, admin, database); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { admin.Close() })
	return func(_ string, replica int) (routeSweepReplica, error) {
		clone := fmt.Sprintf("%s_w%d", name, replica)
		cloneURL := *u
		cloneURL.Path, cloneURL.RawPath = "/"+clone, ""
		dsn := cloneURL.String()
		t.Cleanup(func() { cleanup(clone) })
		created := false
		prepared := false
		recreate := func() error {
			reset, cancel := context.WithTimeout(ctx, routeSweepHangTimeout)
			defer cancel()
			created = false
			if err := dropRouteSweepDatabase(reset, admin, clone); err != nil {
				return err
			}
			if _, err := admin.ExecContext(reset, "CREATE DATABASE "+sweepQuoteIdentifier(clone)+" TEMPLATE "+sweepQuoteIdentifier(name)+strategy); err != nil {
				return fmt.Errorf("cloning sweep database: %w", err)
			}
			created = true
			return nil
		}
		return routeSweepReplica{
			url: dsn,
			prepare: func() error {
				err := recreate()
				prepared = err == nil
				return err
			},
			restore: func(keep bool) (routeSweepRestore, error) {
				if prepared {
					if err := ctx.Err(); err != nil {
						return 0, err
					}
					prepared = false
					return routeSweepRecreated, nil
				}
				if keep && created {
					return routeSweepReused, nil
				}
				if err := recreate(); err != nil {
					return 0, err
				}
				return routeSweepRecreated, nil
			},
			watch: func(ctx context.Context, a *App) (func() ([]string, error), error) {
				before, err := routeSweepPGSettledChanges(ctx, a.db, dsn)
				if err != nil {
					return nil, err
				}
				return func() ([]string, error) {
					after, err := routeSweepPGSettledChanges(ctx, a.db, dsn)
					if err != nil {
						return nil, err
					}
					var changed []string
					for key, count := range after {
						if was, ok := before[key]; !ok || was != count {
							changed = append(changed, key)
						}
					}
					for key := range before {
						if _, ok := after[key]; !ok {
							changed = append(changed, key)
						}
					}
					slices.Sort(changed)
					return changed, nil
				}, nil
			},
		}, nil
	}, nil
}

func removeRouteSweepSQLiteSidecars(live string) error {
	for _, path := range []string{live + "-wal", live + "-shm", live + "-journal"} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// routeSweepPGSettledChanges reads the replica's change counters once the
// App's connections have reported everything they did. A backend reports its
// row changes up to ten seconds after making them, and at once only when it
// exits, so without the flush the counters at a route's first request could
// still lack the App's startup and sign-in writes and see them arrive during
// the route. pg_stat_force_next_flush reports before the backend answers.
// The App is idle between requests, so its pools' connections are idle; the
// session-lock pool's connections only take advisory locks.
func routeSweepPGSettledChanges(ctx context.Context, primary *sql.DB, dsn string) (map[string]string, error) {
	pools := []*sql.DB{primary, store.BackgroundDB(primary), store.CatalogueReader(store.WithCatalogueRead(ctx), primary)}
	for i, db := range pools {
		if slices.Contains(pools[:i], db) {
			continue
		}
		idle := db.Stats().Idle
		conns := make([]*sql.Conn, 0, idle)
		var err error
		for range idle {
			var conn *sql.Conn
			if conn, err = db.Conn(ctx); err != nil {
				break
			}
			conns = append(conns, conn)
		}
		for _, conn := range conns {
			if err == nil {
				_, err = conn.ExecContext(ctx, "SELECT pg_stat_force_next_flush()")
			}
			conn.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("flushing sweep App statistics: %w", err)
		}
	}
	return routeSweepPGChanges(ctx, dsn)
}

// routeSweepPGChanges reads, per table, every change a session can make to
// a database: row changes (catalogues and TOAST included, so DDL and large
// objects count), and VACUUM and ANALYZE, which rewrite planner statistics in
// place. Sequences count too, since they move without a row change. Shared
// catalogues are left out: they change when another replica is created or
// dropped. So are autovacuum and autoanalyze: the server runs them on its
// own, they change no row a route reads, and routes are planned on their own
// replica.
func routeSweepPGChanges(ctx context.Context, dsn string) (map[string]string, error) {
	db, err := sql.Open(store.PostgresDriverName, dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.QueryContext(ctx, `SELECT format('%I.%I', s.schemaname, s.relname),
			format('%s %s %s %s %s', s.n_tup_ins, s.n_tup_upd, s.n_tup_del, s.vacuum_count, s.analyze_count)
		FROM pg_stat_all_tables s JOIN pg_class c ON c.oid = s.relid WHERE NOT c.relisshared
		UNION ALL
		SELECT format('%I.%I', schemaname, sequencename), COALESCE(last_value::text, '-') FROM pg_sequences`)
	if err != nil {
		return nil, fmt.Errorf("reading sweep database changes: %w", err)
	}
	defer rows.Close()
	changes := map[string]string{}
	for rows.Next() {
		var name, count string
		if err := rows.Scan(&name, &count); err != nil {
			return nil, fmt.Errorf("reading sweep database changes: %w", err)
		}
		changes[name] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading sweep database changes: %w", err)
	}
	return changes, nil
}

// The replica's App and its pools have already closed. Block reconnects and
// wait for any remaining backends to exit before PostgreSQL invalidates pages.
func dropRouteSweepDatabase(ctx context.Context, admin *sql.DB, name string) error {
	var exists bool
	if err := admin.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
		return fmt.Errorf("finding sweep database: %w", err)
	}
	if !exists {
		return nil
	}
	if err := drainRouteSweepDatabase(ctx, admin, name); err != nil {
		return err
	}
	if _, err := admin.ExecContext(ctx, "DROP DATABASE "+sweepQuoteIdentifier(name)+" WITH (FORCE)"); err != nil {
		return fmt.Errorf("dropping sweep database: %w", err)
	}
	return nil
}

func drainRouteSweepDatabase(ctx context.Context, admin *sql.DB, name string) error {
	if _, err := admin.ExecContext(ctx, "ALTER DATABASE "+sweepQuoteIdentifier(name)+" ALLOW_CONNECTIONS false"); err != nil {
		return fmt.Errorf("blocking sweep database connections: %w", err)
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		var remaining int
		if err := admin.QueryRowContext(ctx, `
			SELECT COUNT(pg_terminate_backend(pid))
			FROM pg_stat_activity WHERE datname = $1`, name).Scan(&remaining); err != nil {
			return fmt.Errorf("terminating sweep database backends: %w", err)
		}
		if remaining == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for sweep database backends: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// Seed the persisted signed index so the listing survives cold clones and
// never depends on a live marketplace.
func seedRouteSweepMarketplace(ctx context.Context, a *App, pluginID string) error {
	const indexURL = "https://route-sweep.example.invalid/index.json"
	seed := sha256.Sum256([]byte("ether route sweep marketplace fixture"))
	private := ed25519.NewKeyFromSeed(seed[:])
	public := base64.StdEncoding.EncodeToString(private.Public().(ed25519.PublicKey))
	public, err := config.MarketplacePublicKey(public)
	if err != nil {
		return err
	}
	index, err := json.Marshal(catalogue.Index{
		Schema: 1, Name: "Fixture marketplace",
		Entries: []catalogue.Entry{{
			ID: pluginID, Name: "Fixture directory", Kind: "integration",
			Summary: "Finds local fixture accounts",
			Versions: []catalogue.Version{{
				Version: "1.0.0", URL: "https://route-sweep.example.invalid/directory.zip",
				SHA256: strings.Repeat("0", 64),
			}},
		}},
	})
	if err != nil {
		return err
	}
	signature := catalogue.SignDetached(index, private)
	if _, err := catalogue.ParseAndVerify(index, []byte(signature), private.Public().(ed25519.PublicKey)); err != nil {
		return err
	}
	id := sha256.Sum256([]byte(indexURL + "\x00" + public))
	if _, err := a.db.ExecContext(ctx, `INSERT INTO plugins_marketplace_indexes (id, raw_json, signature, fetched_at)
		VALUES (?, ?, ?, ?)`, fmt.Sprintf("%x", id), string(index), signature, perfGateNow().Unix()); err != nil {
		return err
	}
	return a.cfg.Update(func(c *config.Config) error {
		c.Plugins.Marketplaces = []config.Marketplace{{IndexURL: indexURL, PublicKey: public}}
		return nil
	})
}

func seedRouteSweepMCP(ctx context.Context, a *App, viewers []perfharness.Viewer, fixtureURL string) (map[string]json.RawMessage, error) {
	var contactID int64
	for _, viewer := range viewers {
		if !viewer.Owner {
			contactID = viewer.ID
			break
		}
	}
	if contactID == 0 {
		return nil, fmt.Errorf("MCP sweep requires a non-owner viewer")
	}

	const directoryID = "community.example.matrixdirectory"
	if err := seedRouteSweepMarketplace(ctx, a, directoryID); err != nil {
		return nil, fmt.Errorf("seeding sweep marketplace: %w", err)
	}
	const directoryManifest = `{
		"id":"community.example.matrixdirectory","name":"Fixture directory","version":"1.0.0",
		"ether":{"protocol":1,"kind":"integration","summary":"Finds local fixture accounts",
			"runtime":{"kind":"hosted","entry":"plugin.js"},"capabilities":["sign_in"],
			"contributes":{"integration":{"category":"automation","adds":["Finds fixture accounts"],"connect":"none"}}}
	}`
	const directoryScript = `function handle(req) {
		if (req.path === "/ether/sign-in/find") {
			return {status:200, body:{active:req.body.username === "fixture-viewer", externalId:"fixture-viewer", displayName:"Fixture Viewer"}};
		}
		return {status:200, body:{status:"ok"}};
	}`
	mgr := a.pluginsRT.mgr
	preview, err := mgr.PreviewInstall(ctx, plugins.Source{
		Kind: "studio", Manifest: []byte(directoryManifest),
		Files: map[string][]byte{"plugin.js": []byte(directoryScript)},
	})
	if err != nil {
		return nil, err
	}
	if _, err := mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		return nil, err
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		c.SignInProviders = append(c.SignInProviders, config.SignInProvider{PluginID: directoryID})
		c.ArrIntegrations = append(c.ArrIntegrations, config.ArrIntegration{
			ID: "route-sweep", Kind: "radarr", Name: "Fixture Radarr",
			URL: fixtureURL + "/fixture-arr", APIKey: "route-sweep-arr",
		})
		return nil
	}); err != nil {
		return nil, err
	}

	now := perfGateNow().Unix()
	movie := core.MovieKey(1)
	var historyID, collectionID int64
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, `INSERT INTO resolver_history(resolved_at,rating_key,title_name,release_id,release_name,candidates,trace)
		VALUES(?,?,'Fixture movie','fixture-release','Fixture release',1,?) RETURNING id`, now, movie,
		`{"candidates":[{"releaseId":"fixture-release","name":"Fixture release","score":90}]}`).Scan(&historyID); err != nil {
		return nil, err
	}
	// Use a collection already in the scaled library for the MCP preview.
	if err := tx.QueryRowContext(ctx, `SELECT id FROM collections_specs WHERE build_hash='matrix-build-1'`).Scan(&collectionID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	// A device-sent support capture for the owner, read back by its report ID.
	diagnostic, err := a.support.RecordClient(ctx, diagnostics.ClientSubmission{
		DeviceKey: "vela:route-sweep", ViewerID: viewers[0].ID, ViewerName: viewers[0].Username,
		Credential: "route-sweep-credential",
		Body:       []byte(`{"generation":1,"category":"playback","note":"Route sweep fixture","app":{"version":"0.4.2","platform":"android"},"device":{"model":"Fixture device"}}`),
	})
	if err != nil {
		return nil, fmt.Errorf("seeding sweep client diagnostics: %w", err)
	}

	ranker, err := studio.Scaffold(studio.ScaffoldRequest{ID: "community.example.matrixranker", Name: "Fixture ranker"})
	if err != nil {
		return nil, err
	}
	const sportsID = "community.example.matrixsports"
	viewSpec := json.RawMessage(`{"specVersion":1,"layout":"list","header":[{"kind":"page-header","title":"Fixture overview"}],"body":[{"kind":"stat-tile","iconKey":"check","accent":"teal","label":"Matched","value":"1"}]}`)
	args := map[string]map[string]any{
		"viewspec_validate":          {"spec": viewSpec},
		"viewspec_render":            {"spec": viewSpec, "data": map[string]any{"count": 1}},
		"viewer_contact_get":         {"viewerId": contactID},
		"viewer_directory_find":      {"pluginId": directoryID, "username": "fixture-viewer"},
		"marketplace_plugin_details": {"pluginId": directoryID},
		"plugin_scaffold":            {"id": ranker.Manifest.ID, "name": ranker.Manifest.Name},
		"plugin_check":               {"manifest": ranker.Manifest, "files": ranker.Files},
		"plugin_replay":              {"kind": "ranking", "devInstance": map[string]any{"manifest": ranker.Manifest, "files": ranker.Files}},
		"resolve_trace":              {"historyId": historyID},
		"collection_preview":         {"collectionKey": fmt.Sprint(core.SmartKey(collectionID)), "limit": 10},
		"livetv_look_draft":          {"look": json.RawMessage(`{"name":"Fixture style","scenes":[]}`)},
		"audit_log_list":             {"limit": 10},
		"arr_options":                {"connection": "route-sweep"},
		"plugin_health":              {"pluginId": sportsID},
		"plugin_shadow_report":       {"plugin": sportsID, "limit": 10},
		"client_diagnostics":         {"reportId": diagnostic.ReportID},
	}
	out := make(map[string]json.RawMessage, len(args))
	for tool, input := range args {
		encoded, err := json.Marshal(input)
		if err != nil {
			return nil, fmt.Errorf("MCP fixture for %s: %w", tool, err)
		}
		out[tool] = encoded
	}
	return out, nil
}

func seedRouteSweepApp(ctx context.Context, a *App, viewers []perfharness.Viewer, dir string, scale perfharness.Scale) error {
	viewer, factor := viewers[0], scale.SweepFactor
	if len(viewers) <= perfharness.RestrictedViewer || !viewers[perfharness.RestrictedViewer].Restricted {
		return fmt.Errorf("route sweep has no restricted viewer fixture")
	}
	restricted := viewers[perfharness.RestrictedViewer].ID
	movie, err := stockRouteSweepRestrictedMovie(ctx, a, perfGateNow())
	if err != nil {
		return err
	}
	if err := stockRouteSweepMoviePlaylist(ctx, a.db, restricted, movie); err != nil {
		return err
	}
	if err := stockRouteSweepMovieAddition(ctx, a, restricted); err != nil {
		return err
	}
	var poster bytes.Buffer
	if err := jpeg.Encode(&poster, image.NewRGBA(image.Rect(0, 0, 10, 16)), nil); err != nil {
		return err
	}
	// Stremio and Vela use the shared poster reader's w780 working
	// master. Reuse the stock pixels so both read it offline.
	for _, key := range []string{"original/p.jpg", "w780/p.jpg", "w500/p.jpg", "w185/p.jpg", "original/b.jpg"} {
		if _, _, err := a.images.GetLoaded(ctx, key, func(context.Context) ([]byte, string, error) {
			return poster.Bytes(), "image/jpeg", nil
		}); err != nil {
			return err
		}
	}
	for _, seed := range []func(context.Context, *App) error{
		seedPerfMatrixBranding, installPerfMatrixSports,
		seedPerfMatrixConsoleAPIKey,
	} {
		if err := seed(ctx, a); err != nil {
			return err
		}
	}
	if err := seedPerfMatrixSkins(ctx, a, poster.Bytes()); err != nil {
		return err
	}
	if err := installPerfMatrixVelaCatalogue(ctx, a, viewer, poster.Bytes(), factor); err != nil {
		return err
	}
	if err := installPerfMatrixMediaBrowserMusic(ctx, a, viewer, factor); err != nil {
		return err
	}
	if err := seedRouteSweepLocalFiles(ctx, a, dir); err != nil {
		return fmt.Errorf("seeding the sweep's local files library: %w", err)
	}
	if scale.PluginItems > 0 {
		// Serve the seeded plugin library, its collection view and its
		// Home facet rows, as the matrix gate does.
		if err := publishPerfPluginShelfFixture(ctx, a, dir, viewers, factor); err != nil {
			return fmt.Errorf("publishing the plugin shelf fixture: %w", err)
		}
	}
	if err := publishRouteSweepPluginShelves(ctx, a); err != nil {
		return err
	}
	if err := pinRouteSweepShelves(ctx, a, restricted); err != nil {
		return err
	}
	if err := a.state.Scrobble(ctx, viewer.ID, core.MovieKey(perfharness.SweepAnchorMovie)); err != nil {
		return fmt.Errorf("recording sweep history: %w", err)
	}
	if err := seedRouteSweepVelaHome(ctx, a, viewer, factor); err != nil {
		return fmt.Errorf("seeding the owner's Vela Home: %w", err)
	}
	if err := a.livetv.SaveOwnerGroups(ctx, []livetv.OwnerGroup{{
		ID: "matrix-sports", Name: "Matrix sports",
		Groups: []livetv.OwnerGroupSource{{SourceID: "matrix-guide", Name: "Sports"}},
	}}); err != nil {
		return err
	}
	return a.registrar.RefreshOwner(ctx)
}

// Local files scale with the library: one owned movie in every 250 and every
// episode of one show in every 64, the same share at each size.
const (
	routeSweepLocalMovieStride = 250
	routeSweepLocalShowStride  = 64
)

// seedRouteSweepLocalFiles adds a Local folders library whose files the
// scanner has already matched, through the same apply paths a scan uses.
// One owned movie in five releases after the fixture's clock: the library
// admits it from its file although catalogue discovery still hides it.
// Every local read checks membership and policy for its keys
// (catalog.matchTitleKeys), which the catalogue-only fixture never ran.
func seedRouteSweepLocalFiles(ctx context.Context, a *App, dir string) error {
	svc := a.localMediaService()
	if svc == nil {
		return fmt.Errorf("local files are unavailable")
	}
	lib, err := a.libraries.CreateLocalFolders(ctx, "Sweep local files", core.Presentations{})
	if err != nil {
		return err
	}
	folder := filepath.Join(dir, "sweep-local-files")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	root, err := svc.CreateRoot(ctx, lib.ID, folder)
	if err != nil {
		return err
	}
	if err := svc.ApplyRootStatus(ctx, localmedia.RootStatus{RootID: strconv.FormatInt(root.ID, 10), Online: true, Device: "route-sweep"}); err != nil {
		return err
	}
	at := perfGateNow()
	var changes []localmedia.Change
	var proposals []localmedia.Proposal
	add := func(rel string, proposal localmedia.Proposal) {
		changes = append(changes, localmedia.Change{Op: localmedia.OpAdded, Entry: localmedia.Entry{
			RelPath: rel, Size: 1 << 30, ModTime: at.Add(-48 * time.Hour), Kind: localmedia.KindVideo,
		}})
		proposal.RelPath, proposal.Confidence, proposal.Source = rel, 1, "arr"
		proposals = append(proposals, proposal)
	}
	rows, err := a.db.QueryContext(ctx, `SELECT key, tmdb_id, title, year FROM catalog_titles
		WHERE type='movie' AND adult=0 AND tmdb_id%?=0 AND (key<? OR key>?) ORDER BY key`,
		routeSweepLocalMovieStride, int64(core.MovieKey(perfharness.SweepAnchorMovie)), int64(core.MovieKey(perfharness.SweepAnchorMovie+95)))
	if err != nil {
		return err
	}
	var unreleased []int64
	for n := 0; rows.Next(); n++ {
		var key, tmdb int64
		var title string
		var year int
		if err := rows.Scan(&key, &tmdb, &title, &year); err != nil {
			rows.Close()
			return err
		}
		if n%5 == 0 {
			unreleased = append(unreleased, key)
		}
		add(fmt.Sprintf("Movies/%s (%d)/%s (%d).mkv", title, year, title, year), localmedia.Proposal{
			Kind: "movie", Candidates: []localmedia.Candidate{{TMDB: tmdb, Title: title, Year: year, Kind: "movie"}},
		})
	}
	if err := rows.Close(); err != nil {
		return err
	}
	rows, err = a.db.QueryContext(ctx, `SELECT s.tmdb_id, s.title, e.season, e.episode FROM catalog_titles s
		JOIN catalog_titles e ON e.show_key=s.key AND e.type='episode'
		WHERE s.type='show' AND s.tmdb_id%?=0 ORDER BY s.key, e.season, e.episode`, routeSweepLocalShowStride)
	if err != nil {
		return err
	}
	for rows.Next() {
		var tmdb int64
		var title string
		var season, episode int
		if err := rows.Scan(&tmdb, &title, &season, &episode); err != nil {
			rows.Close()
			return err
		}
		add(fmt.Sprintf("Shows/%s/Season %02d/%s S%02dE%02d.mkv", title, season, title, season, episode), localmedia.Proposal{
			Kind: "episode", Candidates: []localmedia.Candidate{{TMDB: tmdb, Title: title, Kind: "episode"}},
			Season: season, Episodes: []int{episode},
		})
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(unreleased) == 0 || len(proposals) == len(unreleased) {
		return fmt.Errorf("local files fixture found %d files", len(proposals))
	}
	// The owned, unreleased movies: discovery hides them from catalogue
	// browsing until they release.
	for _, key := range unreleased {
		if _, err := a.db.ExecContext(ctx, `UPDATE catalog_titles SET released_ts=?, primary_released_ts=? WHERE key=?`,
			at.Add(30*24*time.Hour).Unix(), at.Add(30*24*time.Hour).Unix(), key); err != nil {
			return err
		}
	}
	if err := svc.ApplyChanges(ctx, root.ID, changes); err != nil {
		return err
	}
	if err := svc.ApplyProposals(ctx, root.ID, proposals); err != nil {
		return err
	}
	var matched int
	if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM local_files WHERE root_id=? AND match_state='matched'`, root.ID).Scan(&matched); err != nil {
		return err
	}
	if matched != len(proposals) {
		return fmt.Errorf("local files fixture matched %d of %d files", matched, len(proposals))
	}
	return store.DrainOnlineWork(ctx, a.db)
}

// seedRouteSweepVelaHome gives the owner's Home the content a real server's
// Home carries besides recommendation rows: playlists that hold plugin music
// tracks and catalogue titles, plugin tracks and films in progress, and
// favourite Live TV channels. Their number grows with the sweep factor, so a
// Home that loads anything once per card, playlist or channel shows up as
// statement growth between the two sizes.
func seedRouteSweepVelaHome(ctx context.Context, a *App, viewer perfharness.Viewer, factor int) error {
	factor = max(factor, 1)
	var tracks []core.RatingKey
	rows, err := a.db.QueryContext(ctx, `SELECT seq FROM plugin_items WHERE level='track' AND seq>0 ORDER BY seq LIMIT ?`, 6*factor)
	if err != nil {
		return err
	}
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			rows.Close()
			return err
		}
		tracks = append(tracks, core.PluginKey(seq))
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(tracks) < 6*factor {
		return fmt.Errorf("the sweep has %d plugin tracks, need %d", len(tracks), 6*factor)
	}
	// Two playlists at 1x and eleven at 10x. Every other one mixes three
	// tracks with a film; the rest hold only tracks, four per scale step,
	// with no stored poster, so Home draws their cover from the tracks as it
	// does for a music listener's own playlists. One playlist is still empty.
	playlists := 1 + factor
	for n := range playlists {
		var items []core.RatingKey
		if n%2 == 0 {
			items = append(items, core.MovieKey(perfharness.SweepAnchorMovie+int64(n)+1))
			for k := range 3 {
				items = append(items, tracks[(n*3+k)%len(tracks)])
			}
		} else {
			for k := range 4 * factor {
				items = append(items, tracks[(n+k)%len(tracks)])
			}
		}
		if _, err := a.state.Create(ctx, viewer.ID, fmt.Sprintf("Sweep mix %02d", n+1), items); err != nil {
			return err
		}
	}
	if _, err := a.state.Create(ctx, viewer.ID, "Sweep mix empty", nil); err != nil {
		return err
	}
	// Tracks and films in progress: three of each at 1x, thirty at 10x.
	for n := range 3 * factor {
		if err := a.state.Progress(ctx, viewer.ID, tracks[len(tracks)-1-n], time.Minute, 4*time.Minute, "paused"); err != nil {
			return err
		}
		if err := a.state.Progress(ctx, viewer.ID, core.MovieKey(perfharness.SweepAnchorMovie+int64(100+n)), 20*time.Minute, 2*time.Hour, "paused"); err != nil {
			return err
		}
	}
	if a.livetv == nil || a.favorites == nil {
		return nil
	}
	owner, err := a.users.PolicyUser(ctx, viewer.ID)
	if err != nil || owner == nil {
		return errors.Join(err, errors.New("the sweep owner is missing"))
	}
	var channels []string
	rows, err = a.db.QueryContext(ctx, `SELECT id FROM livetv_channels ORDER BY id LIMIT ?`, 2*factor)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		channels = append(channels, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	return a.favorites.SyncPlexChannels(ctx, owner, channels)
}

// publishRouteSweepPluginShelves publishes every viewer's shelf policy for
// the plugin libraries the sweep installs and builds their shelf index, so
// the sweep measures the shelves production serves. The server publishes a
// push catalogue's policies from its push writer, which these fixtures
// bypass by writing items directly, and the gate never calls Run, so online
// work runs here in the bounded steps the server runs after it listens.
// The unpublished fallback is covered by pluginitems' focused shelf tests.
func publishRouteSweepPluginShelves(ctx context.Context, a *App) error {
	users, err := a.users.Users(ctx)
	if err != nil {
		return err
	}
	for _, entry := range users {
		viewer, err := a.users.PolicyUser(ctx, entry.ID)
		if err != nil {
			return err
		}
		if viewer == nil {
			continue
		}
		if err := a.refreshViewerPluginShelfAdmission(ctx, viewer); err != nil {
			return fmt.Errorf("publishing plugin shelves for viewer %d: %w", viewer.ID, err)
		}
	}
	if err := store.DrainOnlineWork(ctx, a.db); err != nil {
		return err
	}
	var published, unbuilt int
	if err := a.db.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(SUM(CASE WHEN built<>epoch THEN 1 ELSE 0 END),0) FROM plugin_shelf_library l
WHERE EXISTS(SELECT 1 FROM plugin_shelf_viewer v WHERE v.library_id=l.library_id)`).Scan(&published, &unbuilt); err != nil {
		return err
	}
	if published == 0 || unbuilt != 0 {
		return fmt.Errorf("plugin shelf index: %d of %d published libraries are not built", unbuilt, published)
	}
	return nil
}

func stockRouteSweepMoviePlaylist(ctx context.Context, db *sql.DB, viewer int64, movie core.RatingKey) error {
	// Replace the first movie slot in the existing short playlist, keeping
	// its entry count and the episode in the first slot.
	result, err := db.ExecContext(ctx, `UPDATE state_playlist_items SET rating_key=?
		WHERE position=1 AND playlist_id=(SELECT id FROM state_playlists WHERE user_id=? AND title='Playlist 1')`, movie, viewer)
	if err != nil {
		return fmt.Errorf("stocking the restricted Movies playlist: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking the restricted Movies playlist: %w", err)
	}
	if count != 1 {
		return fmt.Errorf("stocking the restricted Movies playlist updated %d entries, want 1", count)
	}
	return nil
}

func stockRouteSweepMovieAddition(ctx context.Context, a *App, viewer int64) error {
	// Movies sorts Recently Added by release date, not added_at. The Home
	// lead already includes the shared collection movie. Pick another title
	// past Home's 120 candidates but inside the section's 1,000-title walk
	// at both scales. Allow six weeks for the fixture's digital release.
	now := perfGateNow()
	var key core.RatingKey
	if err := a.db.QueryRowContext(ctx, `SELECT t.key FROM catalog_titles t
		JOIN catalog_home_release h ON h.key=t.key
		WHERE t.key BETWEEN ? AND ? AND t.type='movie' AND t.browsable=1 AND t.adult=0
		AND t.content_rating IN ('G','PG') AND t.released_ts BETWEEN ? AND ? AND t.rating<7
		AND h.checked=1 AND h.earliest_ts BETWEEN 1 AND ?
		AND NOT EXISTS (SELECT 1 FROM state_watch w WHERE w.user_id=? AND w.rating_key=t.key)
		AND NOT EXISTS (SELECT 1 FROM collections_specs s JOIN collections_members m ON m.spec_id=s.id
			WHERE s.build_hash='matrix-build-1' AND m.key=t.key)
		ORDER BY t.popularity,t.key LIMIT 1`, core.MovieKey(1000), core.MovieKey(10000),
		now.AddDate(0, 0, -90).Unix(), now.AddDate(0, 0, -60).Unix(), now.Unix(), viewer).Scan(&key); err != nil {
		return fmt.Errorf("selecting a restricted Movies addition: %w", err)
	}
	result, err := a.catalog.BulkTags(ctx, []core.RatingKey{key}, []string{routeSweepMovieShareLabel}, nil)
	if err != nil {
		return fmt.Errorf("sharing the restricted Movies addition: %w", err)
	}
	if len(result.Skipped) != 0 {
		return fmt.Errorf("could not share the restricted Movies addition %s", key)
	}
	return nil
}

func pinRouteSweepShelves(ctx context.Context, a *App, restricted int64) error {
	// Anchor the top of Home on the same stocked sources at both sizes.
	// Keep the rest of the template available to the ordinary row planner.
	var collectionID int64
	if err := a.db.QueryRowContext(ctx, `SELECT id FROM collections_specs WHERE build_hash='matrix-build-1'`).Scan(&collectionID); err != nil {
		return err
	}
	collection := core.SmartKey(collectionID).String()
	home, _ := a.personalize.Page(ctx, core.PageHome)
	home.Rows = append(home.Rows,
		core.Row{
			ID:        perfharness.VelaCollectionPageRow,
			Source:    core.RowSource{Kind: personalize.SourceCollectionCards, Params: map[string]string{"collections": collection}},
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2},
			CollectionPage: &core.CollectionPageLayout{Rows: []core.CollectionPageRow{
				{Source: core.RowSource{Kind: "collection-popular"}},
			}},
		},
		core.Row{
			ID:        perfharness.SweepVelaTitleRow,
			Source:    core.RowSource{Kind: personalize.SourceCollection, Params: map[string]string{"collection": fmt.Sprint(collectionID)}},
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 5},
		},
	)
	home = routeSweepPinnedPage(home, map[string]int{
		personalize.KindContinue: 1, personalize.KindRecentlyAdded: 3, personalize.KindPopular: 4,
	})
	if _, err := a.personalize.SavePage(ctx, home); err != nil {
		return err
	}

	tab := a.libraryRowsTab(ctx, core.LibraryMovies)
	if tab == "" {
		return fmt.Errorf("movie library has no recommendations tab")
	}
	movies, err := a.personalize.TemplatePage(ctx, core.LibraryPage(core.LibraryMovies, tab))
	if err != nil {
		return err
	}
	movies = routeSweepPinnedPage(movies, map[string]int{
		personalize.KindTopGenre: 2, personalize.KindRecentlyAdded: 3,
	})
	_, err = a.personalize.SavePage(ctx, routeSweepRestrictedMoviesPage(movies, restricted))
	return err
}

func routeSweepRestrictedMoviesPage(page core.RowPage, viewer int64) core.RowPage {
	// The restricted share has a small movie window. Use its newest movies,
	// the bounded Top Rated feed, and its own playlists. Keep the default
	// Home overlap rules and the normal template for the other viewers.
	hidden := core.RowPlacement{Mode: core.PlacementHide}
	variant := core.PageVariant{Viewer: viewer}
	for i := range page.Rows {
		row := &page.Rows[i]
		if row.ID == "" {
			row.ID = personalize.NewRowID()
		}
		if row.Source.Kind != personalize.KindRecentlyAdded {
			variant.Rows = append(variant.Rows, core.RowOverride{Row: row.ID, Placement: &hidden})
		}
	}
	page.Variants = append(page.Variants, variant)
	audience := core.Audience{Mode: core.AudienceOnly, Viewers: []int64{viewer}}
	for _, kind := range []string{personalize.KindLibraryPlaylists, personalize.KindTopRated} {
		page.Rows = append(page.Rows, core.Row{
			Source: core.RowSource{Kind: kind}, Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: audience},
		})
	}
	return page
}

func routeSweepPinnedPage(page core.RowPage, positions map[string]int) core.RowPage {
	pinned := map[string]bool{}
	for i := range page.Rows {
		position, ok := positions[page.Rows[i].Source.Kind]
		if !ok {
			continue
		}
		page.Rows[i].Placement.Mode = core.PlacementPinned
		page.Rows[i].Placement.Position = position
		pinned[page.Rows[i].Source.Kind] = true
	}
	// The default template does not carry every sweep shelf (Home has no
	// Popular row), so add the missing ones the way an owner would.
	for _, kind := range slices.Sorted(maps.Keys(positions)) {
		if !pinned[kind] {
			page.Rows = append(page.Rows, core.Row{Source: core.RowSource{Kind: kind}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: positions[kind]}})
		}
	}
	if page.ListOrder {
		// SavePage clears absolute positions for list-ordered pages. Put
		// the fixture rows first in the persisted order before that happens.
		position := func(row core.Row) int {
			if row.Placement.Mode == core.PlacementPinned && row.Placement.Position > 0 {
				return row.Placement.Position
			}
			return len(page.Rows) + 1
		}
		slices.SortStableFunc(page.Rows, func(left, right core.Row) int {
			return cmp.Compare(position(left), position(right))
		})
	}
	return page
}

func TestRouteSweepRestrictedMoviesLayout(t *testing.T) {
	ctx := t.Context()
	a := setupTestApp(t, true)
	const viewerID = 7
	key := core.LibraryPage(core.LibraryMovies, a.libraryRowsTab(ctx, core.LibraryMovies))
	page, err := a.personalize.TemplatePage(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	page = routeSweepPinnedPage(page, map[string]int{
		personalize.KindTopGenre: 2, personalize.KindRecentlyAdded: 3,
	})
	saved, err := a.personalize.SavePage(ctx, routeSweepRestrictedMoviesPage(page, viewerID))
	if err != nil {
		t.Fatal(err)
	}
	if saved.SkipHome != nil && !*saved.SkipHome {
		t.Fatal("the Movies page should still skip the titles shown on Home")
	}
	var normal, restricted []string
	variant := saved.VariantFor(viewerID)
	if variant == nil {
		t.Fatal("the restricted Movies layout was not saved")
	}
	for _, row := range saved.Rows {
		if row.Placement.Audience.Includes(0) {
			normal = append(normal, row.Source.Kind)
		}
		if row.Placement.Audience.Includes(viewerID) && !slices.ContainsFunc(variant.Rows, func(override core.RowOverride) bool {
			return override.Row == row.ID && override.Placement != nil && override.Placement.Mode == core.PlacementHide
		}) {
			restricted = append(restricted, row.Source.Kind)
		}
	}
	if !slices.Contains(normal, personalize.KindTopGenre) || !slices.Contains(normal, personalize.KindPickedByEther) {
		t.Fatalf("shared Movies layout lost its template: %v", normal)
	}
	want := []string{personalize.KindRecentlyAdded, personalize.KindLibraryPlaylists, personalize.KindTopRated}
	if !slices.Equal(restricted, want) {
		t.Errorf("restricted Movies has sources %v, want %v", restricted, want)
	}
}

func routeSweepSkips() map[perfharness.MatrixRouteKey]string {
	// Share the explicit inventory exemptions for provider dependencies,
	// sessions and dispatcher mounts with the route matrix.
	skips := matrixRouteExceptions()
	addRouteSweepFixtureSkips(skips)
	skips[perfharness.MatrixRouteKey{Surface: "emby", Method: http.MethodGet, Pattern: "/emby/SyncPlay/List"}] = "SyncPlay is a Jellyfin endpoint, with no matching request in the Emby client captures"
	for _, entry := range []struct{ surface, path string }{
		{"console", "/ether/api/stream"},
		{"vela", "/vela/v0/events"},
		{"vela", "/vela/v0/live/stream"},
		{"vela", "/vela/v0/sessions/{id}/events"},
	} {
		skips[perfharness.MatrixRouteKey{Surface: entry.surface, Method: "*", Pattern: entry.path}] = "open event stream requires an event producer and a streaming scenario"
	}
	skips[perfharness.MatrixRouteKey{Surface: "vela", Method: "*", Pattern: "/vela/v0/search/updates"}] = "requires an in-memory search turn created by the initiating POST"
	// These route outputs need a session or a provider-produced file.
	for _, path := range []string{
		"/vela/v0/disc-sessions/{id}/state",
		"/vela/v0/disc-sessions/{id}/assets/{asset}",
		"/vela/v0/download/{ticket}/subtitles/{track}",
		"/vela/v0/downloads/{job}",
	} {
		skips[perfharness.MatrixRouteKey{Surface: "vela", Method: "*", Pattern: path}] = "requires a resolved media asset or playback session"
	}
	return skips
}

// routeSweepRefreshStatistics is the statistics step of store.Maintain
// without its integrity check, which reads the whole fixture.
func routeSweepRefreshStatistics(ctx context.Context, db *sql.DB) error {
	if store.DialectOf(db) == store.Postgres {
		_, err := db.ExecContext(ctx, `ANALYZE`)
		return err
	}
	_, err := store.RefreshStatistics(ctx, db)
	return err
}
