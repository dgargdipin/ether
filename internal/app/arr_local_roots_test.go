package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
	"github.com/braedonsaunders/ether/internal/store"
)

func fakeStat(files map[string]int64) arrStatSize {
	return func(p string) (int64, bool) {
		size, ok := files[filepath.Clean(p)]
		return size, ok
	}
}

func TestDiscoverArrMappings(t *testing.T) {
	row := config.ArrIntegration{ID: "r1", Kind: "radarr", Name: "Radarr", URL: "http://radarr.test", APIKey: "k"}
	known := []collections.ArrKnownFile{
		{Path: "/movies/A/a.mkv", Size: 100},
		{Path: "/movies/B/b.mkv", Size: 200},
		{Path: "/other/C/c.mkv", Size: 50},
	}
	base := t.TempDir()
	ether := filepath.Join(base, "mnt", "media", "movies")
	files := map[string]int64{
		filepath.Join(ether, "A", "a.mkv"): 100,
		filepath.Join(ether, "B", "b.mkv"): 200,
	}
	disc := DiscoverArrMappings(row, []string{"/movies", "/other"}, known, []string{ether}, fakeStat(files))
	if len(disc.Mappings) != 1 || disc.Mappings[0].EtherRoot != ether || disc.Mappings[0].Manual {
		t.Fatalf("mappings: %+v", disc.Mappings)
	}
	if len(disc.Unseen) != 1 || disc.Unseen[0] != "/other" {
		t.Fatalf("unseen: %+v", disc.Unseen)
	}

	// A present file with the wrong size rejects the candidate.
	files[filepath.Join(ether, "B", "b.mkv")] = 999
	disc = DiscoverArrMappings(row, []string{"/movies"}, known, []string{ether}, fakeStat(files))
	if len(disc.Mappings) != 0 || len(disc.Unseen) != 1 {
		t.Fatalf("wrong-size mapping accepted: %+v", disc)
	}

	// The owner's manual mapping always wins, even with no evidence.
	row.ArrPath, row.EtherPath = "/movies", filepath.Join(base, "owner", "movies")
	disc = DiscoverArrMappings(row, []string{"/movies", "/Movies", "/Movies/4k"}, nil, nil, fakeStat(nil))
	want := ArrPathMapping{ArrRoot: "/movies", EtherRoot: row.EtherPath, Manual: true}
	if len(disc.Mappings) != 1 || disc.Mappings[0] != want {
		t.Fatalf("manual mapping lost: %+v", disc.Mappings)
	}
	if len(disc.Unseen) != 2 || disc.Unseen[0] != "/Movies" || disc.Unseen[1] != "/Movies/4k" {
		t.Fatalf("case-distinct Arr roots must remain unmapped: %+v", disc.Unseen)
	}
}

func arrRootsTestApp(t *testing.T) *App {
	t.Helper()
	ctx := context.Background()
	db := store.OpenTest(t)
	libs, err := libraries.New(ctx, db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &App{cfg: cfg, db: db, libraries: libs, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func seedArrSnapshot(t *testing.T, a *App, row config.ArrIntegration, item collections.ArrItem, key core.RatingKey) {
	t.Helper()
	data, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	source := core.CatalogueSourceStorageKey(core.ArrCatalogueSourcePrefix + row.ID)
	if _, err := a.db.ExecContext(context.Background(),
		`INSERT INTO arr_titles(source_id,arr_id,key,arr_url,data) VALUES(?,?,?,?,?)`,
		source, item.ID, int64(key), row.URL, string(data)); err != nil {
		t.Fatal(err)
	}
}

func writeBackdated(t *testing.T, root, rel, body string) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestComputeArrDiscoverySamplesSmallSecondaryRoot(t *testing.T) {
	ctx := context.Background()
	a := arrRootsTestApp(t)
	base := t.TempDir()
	primary := filepath.Join(base, "primary")
	secondary := filepath.Join(base, "secondary")
	const body = "video"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/rootfolder" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode([]collections.ArrRootFolder{{ID: 1, Path: primary}, {ID: 2, Path: secondary}})
	}))
	defer server.Close()
	row := config.ArrIntegration{ID: "sonarr-roots", Kind: "sonarr", URL: server.URL, APIKey: "k"}

	// The first stored title alone exceeds the old 512-file budget.
	item := collections.ArrItem{ID: 1, Path: filepath.Join(primary, "Show")}
	for i := 1; i <= 513; i++ {
		rel := fmt.Sprintf("Show/episode-%03d.mkv", i)
		if i <= maxArrDiscoveryChecks {
			writeBackdated(t, primary, rel, body)
		}
		item.EpisodePaths = append(item.EpisodePaths, collections.ArrEpisodePath{
			Season: 1, Episode: i, Path: filepath.Join(primary, filepath.FromSlash(rel)), Size: int64(len(body)),
		})
	}
	seedArrSnapshot(t, a, row, item, core.ShowKey(1001))
	episode := writeBackdated(t, secondary, "Anime/episode-001.mkv", body)
	seedArrSnapshot(t, a, row, collections.ArrItem{
		ID: 2, Path: filepath.Join(secondary, "Anime"),
		EpisodePaths: []collections.ArrEpisodePath{{Season: 1, Episode: 1, Path: episode, Size: int64(len(body))}},
	}, core.ShowKey(1002))

	disc, err := a.computeArrDiscovery(ctx, row)
	if err != nil {
		t.Fatal(err)
	}
	if len(disc.Unseen) != 0 || len(disc.Mappings) != 2 {
		t.Fatalf("expected both Arr roots to be discovered: %+v", disc)
	}
	for i, root := range []string{primary, secondary} {
		want := ArrPathMapping{ArrRoot: normalizeArrPath(root), EtherRoot: root}
		if disc.Mappings[i] != want {
			t.Fatalf("mapping %d = %+v, want %+v", i, disc.Mappings[i], want)
		}
	}
}

func TestDiscoverArrLocalRootsFakeArr(t *testing.T) {
	ctx := context.Background()
	a := arrRootsTestApp(t)
	etherRoot := t.TempDir()
	body := strings.Repeat("v", 4096)
	writeBackdated(t, etherRoot, "Film (2001)/film.mkv", body)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/rootfolder" {
			_, _ = fmt.Fprint(w, `[{"id":1,"path":"/movies"},{"id":2,"path":"/missing"}]`)
			return
		}
		w.WriteHeader(404)
	}))
	defer server.Close()
	row := config.ArrIntegration{ID: "radarr-1", Kind: "radarr", Name: "Radarr", URL: server.URL, APIKey: "k"}
	if err := row.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := a.cfg.Update(func(c *config.Config) error { c.ArrIntegrations = []config.ArrIntegration{row}; return nil }); err != nil {
		t.Fatal(err)
	}
	seedArrSnapshot(t, a, row, collections.ArrItem{
		ID: 5, TMDB: 603, HasFile: true, Path: "/movies/Film (2001)",
		MovieFile: collections.ArrFile{RelativePath: "film.mkv", Size: int64(len(body))},
	}, core.MovieKey(603))

	// Discovery checks candidates against real files; seed the same
	// folder as an existing local root so it is among the candidates.
	svc := a.localMediaService()
	disc, err := a.discoverArrLocalRoots(ctx, row)
	if err != nil {
		t.Fatal(err)
	}
	if len(disc.Mappings) != 0 {
		t.Fatalf("mapping invented without a candidate folder: %+v", disc.Mappings)
	}
	// Point a manual mapping at the real folder: roots appear.
	row.ArrPath, row.EtherPath = "/movies", etherRoot
	if err := a.cfg.Update(func(c *config.Config) error { c.ArrIntegrations = []config.ArrIntegration{row}; return nil }); err != nil {
		t.Fatal(err)
	}
	disc, err = a.discoverArrLocalRoots(ctx, row)
	if err != nil {
		t.Fatal(err)
	}
	if len(disc.Mappings) != 1 || disc.Mappings[0].EtherRoot != filepath.Clean(etherRoot) {
		t.Fatalf("mappings: %+v", disc.Mappings)
	}
	roots, err := svc.ListRoots(ctx, 0)
	if err != nil || len(roots) != 1 || roots[0].Path != filepath.Clean(etherRoot) {
		t.Fatalf("roots: %+v %v", roots, err)
	}
	libs, err := a.libraries.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, lib := range libs {
		if lib.Name == "Movies on disk" && lib.FolderOnly() {
			found = true
		}
	}
	if !found {
		t.Fatalf("Movies on disk library missing: %+v", libs)
	}
	if msg := a.arrFolderError(ctx, row); msg != "Ether can't see Radarr's folder /missing" {
		t.Fatalf("folder error: %q", msg)
	}
	// Arr identity reaches the scanner through the mapping.
	infos, err := a.localArrForRoot(ctx, localmedia.Root{Path: etherRoot})
	if err != nil || infos["Film (2001)/film.mkv"].IDs.TMDB != 603 {
		t.Fatalf("arr identity: %+v %v", infos, err)
	}
}

func TestArrWebhookTargetedDirs(t *testing.T) {
	ctx := context.Background()
	a := arrRootsTestApp(t)
	root := t.TempDir()
	writeBackdated(t, root, "Show/Season 01/ep.mkv", "x")
	svc := a.localMediaService()
	lib, err := a.libraries.CreateLocalFolders(ctx, "Shows on disk", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	localRoot, err := svc.CreateRoot(ctx, lib.ID, root)
	if err != nil {
		t.Fatal(err)
	}
	row := config.ArrIntegration{ID: "sonarr-1", Kind: "sonarr", Name: "Sonarr", URL: "http://sonarr.test", APIKey: "k",
		ArrSyncSettings: config.ArrSyncSettings{ArrPath: "/tv", EtherPath: root}}
	var event arrEvent
	payload := `{"eventType":"Download","series":{"id":9,"path":"/tv/Show"},"episodeFile":{"relativePath":"Season 01/ep.mkv"}}`
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		t.Fatal(err)
	}
	dirs := a.arrEventDirs(ctx, row, event.filePaths())
	want := [2]string{strconv.FormatInt(localRoot.ID, 10), "Show/Season 01"}
	if len(dirs) != 1 || dirs[0] != want {
		t.Fatalf("dirs: %+v want %v", dirs, want)
	}
	// A delete of a now-missing file rescans its parent folder only.
	if err := os.Remove(filepath.Join(root, "Show", "Season 01", "ep.mkv")); err != nil {
		t.Fatal(err)
	}
	dirs = a.arrEventDirs(ctx, row, []string{"/tv/Show/Season 01/ep.mkv"})
	if len(dirs) != 1 || dirs[0] != want {
		t.Fatalf("delete dirs: %+v want %v", dirs, want)
	}
}

type arrTestSearcher struct{}

func (arrTestSearcher) Search(_ context.Context, query string, _ int, kind string) ([]identify.Candidate, error) {
	if strings.Contains(strings.ToLower(query), "matrix") && kind == "movie" {
		return []identify.Candidate{{IDs: identify.IDs{TMDB: 603}, Title: "The Matrix", Year: 1999, Kind: "movie"}}, nil
	}
	return nil, nil
}

func scanAndPlay(t *testing.T, a *App, root string) {
	t.Helper()
	ctx := context.Background()
	svc := a.localMediaService()
	lib, err := a.libraries.CreateLocalFolders(ctx, "Local folders", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	localRoot, err := svc.CreateRoot(ctx, lib.ID, root)
	if err != nil {
		t.Fatal(err)
	}
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		Searcher:   arrTestSearcher{},
		ArrForRoot: a.localArrForRoot,
		SettleAge:  time.Millisecond,
	})
	id := strconv.FormatInt(localRoot.ID, 10)
	if _, err := runner.ScanRoot(ctx, id); err != nil {
		t.Fatal(err)
	}
	rels, err := svc.LocalReleases(ctx, localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie"), -1, 0)
	if err != nil || len(rels) != 1 {
		t.Fatalf("releases: %+v %v", rels, err)
	}
	f, err := svc.OpenGUID(ctx, rels[0].GUID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 4)
	if _, err := f.ReadAt(buf, 0); err != nil || string(buf) != "vvvv" {
		t.Fatalf("play read: %q %v", buf, err)
	}
}

func TestLocalFlowWithoutArr(t *testing.T) {
	a := arrRootsTestApp(t)
	root := t.TempDir()
	writeBackdated(t, root, "The Matrix (1999)/The Matrix (1999).mkv", strings.Repeat("v", 4096))
	scanAndPlay(t, a, root)
}

func TestLocalFlowWithUnreachableArr(t *testing.T) {
	a := arrRootsTestApp(t)
	row := config.ArrIntegration{ID: "radarr-x", Kind: "radarr", Name: "Radarr", URL: "http://127.0.0.1:1", APIKey: "k"}
	if err := row.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := a.cfg.Update(func(c *config.Config) error { c.ArrIntegrations = []config.ArrIntegration{row}; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := a.discoverArrLocalRoots(context.Background(), row); err == nil {
		t.Fatal("discovery against an unreachable Arr should fail")
	}
	root := t.TempDir()
	writeBackdated(t, root, "The Matrix (1999)/The Matrix (1999).mkv", strings.Repeat("v", 4096))
	scanAndPlay(t, a, root)
}

func TestMigrateArrFileReleases(t *testing.T) {
	ctx := context.Background()
	a := arrRootsTestApp(t)
	root := t.TempDir()
	writeBackdated(t, root, "The Matrix (1999)/The Matrix (1999).mkv", strings.Repeat("v", 4096))
	scanAndPlay(t, a, root)

	old := core.Release{ID: "arr:old", GUID: "arr-file:radarr-1:603:0:0:deadbeef", Name: "The Matrix (1999).mkv", Protocol: "direct", Size: 4096}
	data, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	key := core.MovieKey(603)
	if _, err := a.db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key, release_id, release_json, pinned_at) VALUES(?,?,?,1)`,
		int64(key), old.ID, string(data)); err != nil {
		t.Fatal(err)
	}
	moved, err := a.migrateArrFileReleases(ctx)
	if err != nil || moved != 1 {
		t.Fatalf("moved %d, %v", moved, err)
	}
	var id, stored string
	if err := a.db.QueryRowContext(ctx, `SELECT release_id, release_json FROM resolver_pins WHERE rating_key=?`, int64(key)).Scan(&id, &stored); err != nil {
		t.Fatal(err)
	}
	var got core.Release
	if err := json.Unmarshal([]byte(stored), &got); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got.GUID, "local-file:") || got.ID != id || got.ID == old.ID {
		t.Fatalf("pin not migrated: %+v", got)
	}
	// A second pass moves nothing.
	if moved, err := a.migrateArrFileReleases(ctx); err != nil || moved != 0 {
		t.Fatalf("second pass moved %d, %v", moved, err)
	}
}

func TestImportLocalFoldersPlugin(t *testing.T) {
	ctx := context.Background()
	a := arrRootsTestApp(t)
	root := t.TempDir()
	writeBackdated(t, root, "Film/film.mkv", strings.Repeat("v", 2048))
	writeBackdated(t, root, "Unmatched (2017)/unmatched.mkv", strings.Repeat("v", 2048))
	writeBackdated(t, root, "Unmatched (2017)/movie.nfo", `<movie><uniqueid type="tmdb">27205</uniqueid></movie>`)
	pluginID := "tv.ether.examples.local-folders"
	if _, err := a.db.ExecContext(ctx, `INSERT INTO plugins_installed(id,name,version,manifest,enabled,installed_at,updated_at) VALUES(?,?,?,?,1,1,1)`,
		pluginID, "Local folders", "1.4.3", "{}"); err != nil {
		t.Fatal(err)
	}
	grants, _ := json.Marshal(map[string]any{"folders": []string{root}})
	if _, err := a.db.ExecContext(ctx, `INSERT INTO plugins_grants(plugin,grants) VALUES(?,?)`, pluginID, string(grants)); err != nil {
		t.Fatal(err)
	}
	matchKey := `match:` + mustJSON(t, []string{root, "Film"})
	if _, err := a.db.ExecContext(ctx, `INSERT INTO plugins_kv(plugin,kkey,value,size) VALUES(?,?,?,?)`,
		pluginID, matchKey, []byte(`{"tmdbId":603,"type":"movie"}`), 26); err != nil {
		t.Fatal(err)
	}
	unmatched := mustJSON(t, []map[string]string{{"root": root, "name": "Unmatched (2017)"}})
	if _, err := a.db.ExecContext(ctx, `INSERT INTO plugins_kv(plugin,kkey,value,size) VALUES(?,?,?,?)`,
		pluginID, "unmatched", []byte(unmatched), len(unmatched)); err != nil {
		t.Fatal(err)
	}
	a.importLocalFoldersPlugin(ctx)
	svc := a.localMediaService()
	roots, err := svc.ListRoots(ctx, 0)
	if err != nil || len(roots) != 1 {
		t.Fatalf("roots: %+v %v", roots, err)
	}
	matches, err := svc.ImportedMatches(ctx, roots[0].ID)
	if err != nil || len(matches) != 1 || matches[0].TMDB != 603 || matches[0].Dir != "Film" || matches[0].Kind != "movie" {
		t.Fatalf("matches: %+v %v", matches, err)
	}
	var enabled int
	if err := a.db.QueryRowContext(ctx, `SELECT enabled FROM plugins_installed WHERE id=?`, pluginID).Scan(&enabled); err != nil || enabled != 0 {
		t.Fatalf("plugin still enabled: %d %v", enabled, err)
	}
	// The override applies as a manual match after a scan.
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{SettleAge: time.Millisecond})
	if _, err := runner.ScanRoot(ctx, strconv.FormatInt(roots[0].ID, 10)); err != nil {
		t.Fatal(err)
	}
	rels, err := svc.LocalReleases(ctx, localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie"), -1, 0)
	if err != nil || len(rels) != 1 {
		t.Fatalf("imported match did not play: %+v %v", rels, err)
	}
	files, err := svc.ListFilesInDir(ctx, roots[0].ID, "Unmatched (2017)")
	if err != nil || len(files) != 2 || files[1].MatchSource != "nfo" || files[1].TMDB != 27205 {
		t.Fatalf("legacy unmatched folder did not get a fresh NFO match: %+v, %v", files, err)
	}
	// Once only: a second run changes nothing.
	a.importLocalFoldersPlugin(ctx)
	if roots, _ := svc.ListRoots(ctx, 0); len(roots) != 1 {
		t.Fatalf("second import duplicated roots: %+v", roots)
	}
}

func TestDiscoverArrMappingsWindowsPathsZeroSizeAndParentRoots(t *testing.T) {
	row := config.ArrIntegration{ID: "r1", Kind: "radarr", Name: "Radarr", URL: "http://radarr.test", APIKey: "k"}
	etherMovies := string(filepath.Separator) + filepath.Join("mnt", "media", "movies")
	etherParent := string(filepath.Separator) + filepath.Join("mnt", "media")

	// Windows backslashes + trailing slashes + duplicate case variants are normalized and discovered.
	knownWin := []collections.ArrKnownFile{
		{Path: `Z:\Movies\A\a.mkv`, Size: 100},
		{Path: `z:\movies\B\b.mkv`, Size: 200},
	}
	files := map[string]int64{
		filepath.Join(etherMovies, "A", "a.mkv"): 100,
		filepath.Join(etherMovies, "B", "b.mkv"): 200,
	}
	disc := DiscoverArrMappings(row, []string{`Z:\Movies\`, `z:\movies`}, knownWin, []string{etherMovies}, fakeStat(files))
	if len(disc.Mappings) != 1 || disc.Mappings[0].ArrRoot != "Z:/Movies" || disc.Mappings[0].EtherRoot != etherMovies {
		t.Fatalf("windows arrRoots discovery failed: %+v", disc)
	}

	// Trailing slash on POSIX arrRoot is normalized and discovered via an existing parent local root.
	knownParent := []collections.ArrKnownFile{
		{Path: "/data/media/movies/A/a.mkv", Size: 100},
		{Path: "/data/media/movies/B/b.mkv", Size: 200},
	}
	disc = DiscoverArrMappings(row, []string{"/data/media/movies/"}, knownParent, []string{etherParent}, fakeStat(files))
	if len(disc.Mappings) != 1 || disc.Mappings[0].ArrRoot != "/data/media/movies" || disc.Mappings[0].EtherRoot != etherMovies {
		t.Fatalf("parent local root discovery failed: %+v", disc)
	}

	// Zero-size known files never satisfy discovery even when matching zero-size files exist.
	zeroKnown := []collections.ArrKnownFile{
		{Path: "/movies/Zero/z.mkv", Size: 0},
	}
	zeroFiles := map[string]int64{
		filepath.Join(etherMovies, "Zero", "z.mkv"): 0,
	}
	disc = DiscoverArrMappings(row, []string{"/movies"}, zeroKnown, []string{etherMovies}, fakeStat(zeroFiles))
	if len(disc.Mappings) != 0 || len(disc.Unseen) != 1 {
		t.Fatalf("zero-size files should not verify a mapping: %+v", disc)
	}

	// Windows and UNC manual mappings are matched case-insensitively.
	row.ArrPath, row.EtherPath = `z:\media\`, etherParent
	disc = DiscoverArrMappings(row, []string{`Z:\Media\Movies\`}, nil, nil, fakeStat(nil))
	if len(disc.Mappings) != 1 || !disc.Mappings[0].Manual || disc.Mappings[0].EtherRoot != filepath.Join(etherParent, "Movies") {
		t.Fatalf("windows case-insensitive manual mapping failed: %+v", disc)
	}
	row.ArrPath, row.EtherPath = `\\NAS\Media`, etherParent
	disc = DiscoverArrMappings(row, []string{`\\nas\media\movies\`}, nil, nil, fakeStat(nil))
	if len(disc.Mappings) != 1 || !disc.Mappings[0].Manual || disc.Mappings[0].EtherRoot != etherMovies {
		t.Fatalf("UNC case-insensitive manual mapping failed: %+v", disc)
	}
}

func TestArrRootsNoNestingAndOfflinePreservation(t *testing.T) {
	ctx := context.Background()
	a := arrRootsTestApp(t)
	parent := t.TempDir()
	moviesDir := filepath.Join(parent, "movies")
	body := strings.Repeat("v", 4096)
	writeBackdated(t, moviesDir, "Film (2001)/film.mkv", body)
	writeBackdated(t, moviesDir, "Film (2001)/Subs/film.en.srt", "fixture subtitle")

	svc := a.localMediaService()
	lib, err := a.libraries.CreateLocalFolders(ctx, "All media", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	localRoot, err := svc.CreateRoot(ctx, lib.ID, parent)
	if err != nil {
		t.Fatal(err)
	}
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		ArrForRoot: a.localArrForRoot, SettleAge: time.Millisecond,
	})
	a.localFilesRunner = runner
	t.Cleanup(runner.Close)
	if _, err := runner.ScanRoot(ctx, fmt.Sprint(localRoot.ID)); err != nil {
		t.Fatal(err)
	}
	dir := "movies/Film (2001)"
	if files, err := svc.ListFilesInDir(ctx, localRoot.ID, dir); err != nil ||
		len(files) != 1 || files[0].MatchState != localmedia.StateNeedsLook {
		t.Fatalf("expected a file awaiting match before Arr discovery: %+v, %v", files, err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/rootfolder" {
			_, _ = fmt.Fprint(w, `[{"id":1,"path":"/data/movies"}]`)
			return
		}
		w.WriteHeader(404)
	}))
	defer server.Close()
	row := config.ArrIntegration{ID: "radarr-nest", Kind: "radarr", Name: "Radarr", URL: server.URL, APIKey: "k"}
	if err := row.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := a.cfg.Update(func(c *config.Config) error { c.ArrIntegrations = []config.ArrIntegration{row}; return nil }); err != nil {
		t.Fatal(err)
	}
	seedArrSnapshot(t, a, row, collections.ArrItem{
		ID: 5, TMDB: 603, HasFile: true, Path: "/data/movies/Film (2001)",
		MovieFile: collections.ArrFile{RelativePath: "film.mkv", Size: int64(len(body))},
	}, core.MovieKey(603))

	// Discovering /data/movies -> parent/movies must reuse the covering parent root, not nest a child root.
	disc, err := a.discoverArrLocalRoots(ctx, row)
	if err != nil {
		t.Fatal(err)
	}
	if len(disc.Mappings) != 1 || disc.Mappings[0].EtherRoot != filepath.Clean(moviesDir) {
		t.Fatalf("expected child mapping %q, got %+v", moviesDir, disc)
	}
	roots, err := svc.ListRoots(ctx, 0)
	if err != nil || len(roots) != 1 || roots[0].Path != filepath.Clean(parent) {
		t.Fatalf("nested child root created under covering parent: %+v %v", roots, err)
	}

	// Wait for discovery's retry and verify it matched the unchanged file.
	runner.Close()
	files, err := svc.ListFilesInDir(ctx, localRoot.ID, dir)
	if err != nil || len(files) != 1 || files[0].MatchSource != "arr" || files[0].TMDB != 603 {
		t.Fatalf("expected a match from the newly mapped Arr path: %+v, %v", files, err)
	}
	if sidecars, err := svc.SidecarsOf(ctx, files[0].ID); err != nil || len(sidecars) != 1 || sidecars[0].Language != "en" {
		t.Fatalf("retry lost the subtitle in Subs: %+v, %v", sidecars, err)
	}

	// Conversely, if only the child root exists, ensuring an enclosing parent mapping skips creating an overlapping ancestor.
	a2 := arrRootsTestApp(t)
	svc2 := a2.localMediaService()
	lib2, err := a2.libraries.CreateLocalFolders(ctx, "Movies", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc2.CreateRoot(ctx, lib2.ID, moviesDir); err != nil {
		t.Fatal(err)
	}
	if err := a2.ensureArrLocalRoot(ctx, svc2, row, ArrPathMapping{ArrRoot: "/data", EtherRoot: parent}); err != nil {
		t.Fatal(err)
	}
	roots2, err := svc2.ListRoots(ctx, 0)
	if err != nil || len(roots2) != 1 || roots2[0].Path != filepath.Clean(moviesDir) {
		t.Fatalf("overlapping ancestor root created above existing child: %+v %v", roots2, err)
	}

	// Temporarily offline NAS folder during a subsequent discovery preserves the previously discovered arr_local_roots row.
	if err := os.RemoveAll(moviesDir); err != nil {
		t.Fatal(err)
	}
	if _, err := a.discoverArrLocalRoots(ctx, row); err != nil {
		t.Fatal(err)
	}
	mappings := a.arrPathMappings(ctx, row)
	if len(mappings) != 1 || mappings[0].EtherRoot != filepath.Clean(moviesDir) {
		t.Fatalf("offline folder wiped previously discovered mapping: %+v", mappings)
	}
	if errMsg := a.arrFolderError(ctx, row); errMsg != "" {
		t.Fatalf("unexpected folder error while preserving offline mapping: %q", errMsg)
	}

	// When the folder IS readable again but contains a wrong-sized file, verification fails and the stale mapping IS cleared.
	writeBackdated(t, moviesDir, "Film (2001)/film.mkv", "wrong-size")
	if _, err := a.discoverArrLocalRoots(ctx, row); err != nil {
		t.Fatal(err)
	}
	if mappings := a.arrPathMappings(ctx, row); len(mappings) != 0 {
		t.Fatalf("readable mismatched folder should clear stale mapping, got %+v", mappings)
	}
	if errMsg := a.arrFolderError(ctx, row); !strings.Contains(errMsg, "/data/movies") {
		t.Fatalf("expected unseen folder error after mismatch, got %q", errMsg)
	}
}

func TestHasAnyLocalEpisodeRespectsOnlineAndReadable(t *testing.T) {
	ctx := context.Background()
	a := arrRootsTestApp(t)
	root := t.TempDir()
	writeBackdated(t, root, "Show/Season 01/Show - S01E02.mkv", strings.Repeat("v", 2048))

	svc := a.localMediaService()
	lib, err := a.libraries.CreateLocalFolders(ctx, "Shows", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	localRoot, err := svc.CreateRoot(ctx, lib.ID, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ImportMatch(ctx, localmedia.ImportedMatch{RootID: localRoot.ID, Dir: "Show", TMDB: 1396, Kind: "episode"}); err != nil {
		t.Fatal(err)
	}
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{SettleAge: time.Millisecond})
	if _, err := runner.ScanRoot(ctx, strconv.FormatInt(localRoot.ID, 10)); err != nil {
		t.Fatal(err)
	}

	row := config.ArrIntegration{ID: "sonarr-1", Kind: "sonarr", Name: "Sonarr", URL: "http://sonarr.test", APIKey: "k"}
	title := &core.Title{Type: core.TypeShow, IDs: core.IDs{TMDB: 1396}}
	if issue := a.localTitleFileIssue(ctx, row, title); issue != "" {
		t.Fatalf("expected online episode to report playable, got %q", issue)
	}
	if err := svc.ApplyRootStatus(ctx, localmedia.RootStatus{RootID: strconv.FormatInt(localRoot.ID, 10), Online: false, Reason: "offline"}); err != nil {
		t.Fatal(err)
	}
	if issue := a.localTitleFileIssue(ctx, row, title); issue != "unknown" {
		t.Fatalf("offline root should not report episode playable, got %q", issue)
	}
}

func TestLocalArrScanPathsMatchFolderRel(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "tv")
	sibling := filepath.Join(base, "tv2")
	season := filepath.Join(root, "show", "season")
	for _, dir := range []string{season, sibling} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"one.mkv", "two.mkv"} {
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	rootAlias := filepath.Join(base, "library")
	outer := filepath.Join(root, "outer")
	inner := filepath.Join(root, "inner")
	if err := os.Symlink(root, rootAlias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	link := func(target, path string) {
		t.Helper()
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	link(season, inner)
	link(inner, outer)
	link(sibling, filepath.Join(root, "escape"))
	link(filepath.Join(sibling, "one.mkv"), filepath.Join(season, "file-link.mkv"))
	paths := newLocalArrScanPaths(rootAlias, scan.LinkPaths{})

	check := func(paths *localArrScanPaths, path, want string, wantOK bool) {
		t.Helper()
		if old, ok := folderRel(rootAlias, path); old != want || ok != wantOK {
			t.Fatalf("existing folderRel(%q) = (%q, %t), want (%q, %t)", path, old, ok, want, wantOK)
		}
		if got, ok := paths.relative(path); got != want || ok != wantOK {
			t.Fatalf("scan relative(%q) = (%q, %t), want (%q, %t)", path, got, ok, want, wantOK)
		}
	}
	check(paths, filepath.Join(outer, "one.mkv"), "show/season/one.mkv", true)
	check(paths, filepath.Join(outer, "two.mkv"), "show/season/two.mkv", true)
	check(paths, filepath.Join(outer, "file-link.mkv"), "", false)
	check(paths, filepath.Join(outer, "missing.mkv"), "show/season/missing.mkv", true)
	check(paths, filepath.Join(outer, "missing", "one.mkv"), "show/season/missing/one.mkv", true)
	check(paths, filepath.Join(root, "escape", "one.mkv"), "", false)
	check(paths, filepath.Join(sibling, "one.mkv"), "", false)

	if err := os.Remove(inner); err != nil {
		t.Fatal(err)
	}
	link(sibling, inner)
	check(newLocalArrScanPaths(rootAlias, scan.LinkPaths{}), filepath.Join(outer, "one.mkv"), "", false)
}

func TestLocalArrFileLinkMapping(t *testing.T) {
	ctx := context.Background()
	a := arrRootsTestApp(t)
	root, mount, outside := t.TempDir(), t.TempDir(), t.TempDir()
	row := config.ArrIntegration{
		ID: "radarr", Kind: "radarr", Name: "Radarr", URL: "http://radarr.test", APIKey: "test",
		ArrPath: "/movies", EtherPath: root,
		MountPairs: []config.ArrMountPair{{ArrPath: "/arr-mount", EtherPath: mount}},
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		c.ArrIntegrations = []config.ArrIntegration{row}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	writeBackdated(t, root, "plain.mkv", "plain")
	writeBackdated(t, root, "real/dir.mkv", "directory")
	tests := []struct {
		name, arrPath, link, target, want string
	}{
		{"approved file link", "/movies/link.mkv", "link.mkv", writeBackdated(t, mount, "file.mkv", "file"), "link.mkv"},
		{"unapproved escape", "/movies/escape.mkv", "escape.mkv", writeBackdated(t, outside, "file.mkv", "outside"), ""},
		{"plain file", "/movies/plain.mkv", "", "", "plain.mkv"},
		{"directory link", "/movies/alias/dir.mkv", "alias", filepath.Join(root, "real"), "real/dir.mkv"},
		{"Arr mount target", "/arr-mount/target.mkv", "renamed.mkv", writeBackdated(t, mount, "target.mkv", "target"), "renamed.mkv"},
		{"translated file link", "/movies/translated.mkv", "translated.mkv", filepath.FromSlash("../arr-mount/translated.mkv"), "translated.mkv"},
	}
	writeBackdated(t, mount, "translated.mkv", "translated")
	for i, tt := range tests {
		if tt.link != "" {
			if err := os.Symlink(tt.target, filepath.Join(root, tt.link)); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}
		id := int64(i + 1)
		seedArrSnapshot(t, a, row, collections.ArrItem{
			ID: int(id), TMDB: id, HasFile: true, MovieFile: collections.ArrFile{Path: tt.arrPath},
		}, core.MovieKey(id))
	}

	matches, err := a.localArrForRoot(ctx, localmedia.Root{Path: root})
	if err != nil {
		t.Fatal(err)
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := int64(i + 1)
			var got []string
			for rel, match := range matches {
				if match.IDs.TMDB == id {
					got = append(got, rel)
				}
			}
			if tt.want == "" && len(got) == 0 {
				return
			}
			if len(got) != 1 || got[0] != tt.want {
				t.Fatalf("Arr path %q mapped to %q, want %q", tt.arrPath, got, tt.want)
			}
		})
	}
}

func TestArrManagedScanUsesFolderLinkMountAndReportsSkippedLinks(t *testing.T) {
	ctx := context.Background()
	a := arrRootsTestApp(t)
	root, mount, outside := t.TempDir(), t.TempDir(), t.TempDir()
	conn := config.ArrIntegration{
		ID: "radarr", Kind: "radarr", Name: "Radarr", URL: "http://radarr.test", APIKey: "test",
		ArrPath: "/movies", EtherPath: root,
	}
	if err := a.cfg.Update(func(c *config.Config) error {
		c.ArrIntegrations = []config.ArrIntegration{conn}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	files := []struct {
		name, target string
	}{
		{"approved.mkv", writeBackdated(t, mount, "film.mkv", "approved")},
		{"broken.mkv", filepath.Join(mount, "missing.mkv")},
		{"outside.mkv", writeBackdated(t, outside, "film.mkv", "unapproved")},
	}
	for i, file := range files {
		if err := os.Symlink(file.target, filepath.Join(root, file.name)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		id := int64(i + 1)
		seedArrSnapshot(t, a, conn, collections.ArrItem{
			ID: int(id), TMDB: id, HasFile: true,
			MovieFile: collections.ArrFile{Path: "/movies/" + file.name},
		}, core.MovieKey(id))
	}

	svc := a.localMediaService()
	lib, err := a.libraries.CreateLocalFolders(ctx, "Movies", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	localRoot, err := svc.CreateRoot(ctx, lib.ID, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetLinkMount(ctx, localRoot.ID, mount); err != nil {
		t.Fatal(err)
	}
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		ArrForRoot: a.localArrForRoot, ArrForScan: a.localArrForScan, ArrManagesRoot: a.arrManagesLocalRoot,
		SettleAge: time.Millisecond,
	})
	t.Cleanup(runner.Close)
	if _, err := runner.ScanRoot(ctx, strconv.FormatInt(localRoot.ID, 10)); err != nil {
		t.Fatal(err)
	}
	indexed, err := svc.RecordedFilePaths(ctx, localRoot.ID)
	if err != nil || len(indexed) != 1 || indexed[0].RelPath != "approved.mkv" {
		t.Fatalf("recorded files = %+v, %v; want only approved.mkv", indexed, err)
	}
	updated, err := svc.GetRoot(ctx, localRoot.ID)
	if err != nil {
		t.Fatal(err)
	}
	if report := updated.SkippedLinks; report.Count != 2 || report.BrokenCount != 1 {
		t.Fatalf("skipped links = %+v; want two skipped, including one missing target", report)
	}
	if updated.SkippedLinks.Target == "" || updated.SkippedLinks.TargetCount != 1 {
		t.Fatalf("skipped links = %+v; want a suggested folder for the unapproved link", updated.SkippedLinks)
	}
}

func TestArrSymlinkRootIdentityAndWebhookEvents(t *testing.T) {
	ctx := context.Background()
	a := arrRootsTestApp(t)
	realRoot := t.TempDir()
	symlinkParent := t.TempDir()
	symlinkRoot := filepath.Join(symlinkParent, "movies-link")
	if err := os.Symlink(realRoot, symlinkRoot); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	body := strings.Repeat("v", 2048)
	writeBackdated(t, realRoot, "Movie (2001)/movie.mkv", body)

	svc := a.localMediaService()
	lib, err := a.libraries.CreateLocalFolders(ctx, "Movies", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	localRoot, err := svc.CreateRoot(ctx, lib.ID, symlinkRoot)
	if err != nil {
		t.Fatal(err)
	}
	row := config.ArrIntegration{
		ID: "radarr-sym", Kind: "radarr", Name: "Radarr", URL: "http://radarr.test", APIKey: "k",
		ArrSyncSettings: config.ArrSyncSettings{ArrPath: "/movies", EtherPath: realRoot},
	}
	if err := row.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := a.cfg.Update(func(c *config.Config) error { c.ArrIntegrations = []config.ArrIntegration{row}; return nil }); err != nil {
		t.Fatal(err)
	}
	seedArrSnapshot(t, a, row, collections.ArrItem{
		ID: 10, TMDB: 603, HasFile: true, Path: "/movies/Movie (2001)",
		MovieFile: collections.ArrFile{RelativePath: "movie.mkv", Size: int64(len(body))},
	}, core.MovieKey(603))

	// localArrForRoot matches across symlinked root <-> real mapping path.
	infos, err := a.localArrForRoot(ctx, localRoot)
	if err != nil || infos["Movie (2001)/movie.mkv"].IDs.TMDB != 603 {
		t.Fatalf("symlinked root missed arr identity: %+v %v", infos, err)
	}

	// Scan so Movie (2001) is recorded in local_dirs.
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		ArrForRoot: a.localArrForRoot,
		SettleAge:  time.Millisecond,
	})
	if _, err := runner.ScanRoot(ctx, strconv.FormatInt(localRoot.ID, 10)); err != nil {
		t.Fatal(err)
	}

	// Radarr Rename webhook exposes both new path and previousPath from renamedMovieFiles.
	var renameEv arrEvent
	renamePayload := `{"eventType":"Rename","movie":{"id":10,"folderPath":"/movies/Movie (2001)"},"renamedMovieFiles":[{"path":"/movies/Movie (2001)/new.mkv","previousPath":"/movies/Old Movie (2001)/old.mkv"}]}`
	if err := json.Unmarshal([]byte(renamePayload), &renameEv); err != nil {
		t.Fatal(err)
	}
	paths := renameEv.filePaths()
	hasNew, hasPrev := false, false
	for _, p := range paths {
		if p == "/movies/Movie (2001)/new.mkv" {
			hasNew = true
		}
		if p == "/movies/Old Movie (2001)/old.mkv" {
			hasPrev = true
		}
	}
	if !hasNew || !hasPrev {
		t.Fatalf("rename webhook missed paths: %+v", paths)
	}

	// Targeted webhook resolves through the symlinked root.
	dirs := a.arrEventDirs(ctx, row, []string{"/movies/Movie (2001)/movie.mkv"})
	want := [2]string{strconv.FormatInt(localRoot.ID, 10), "Movie (2001)"}
	if len(dirs) != 1 || dirs[0] != want {
		t.Fatalf("symlinked webhook dirs: %+v want %v", dirs, want)
	}

	// MovieDelete removes the whole folder; arrEventDirs keeps it targeted at "Movie (2001)" via local_dirs instead of root "".
	if err := os.RemoveAll(filepath.Join(realRoot, "Movie (2001)")); err != nil {
		t.Fatal(err)
	}
	dirs = a.arrEventDirs(ctx, row, []string{"/movies/Movie (2001)"})
	if len(dirs) != 1 || dirs[0] != want {
		t.Fatalf("vanished known dir fell back to root: %+v want %v", dirs, want)
	}
}

func TestMigrateArrFileReleasesOnScanFinishedAndEdgeCases(t *testing.T) {
	ctx := context.Background()
	a := arrRootsTestApp(t)
	root := t.TempDir()
	// Two files for the same movie: an .mkv and a .strm, so single-candidate fallback cannot decide.
	writeBackdated(t, root, "The Matrix (1999)/The Matrix (1999).mkv", strings.Repeat("v", 4096))
	writeBackdated(t, root, "The Matrix (1999)/The Matrix (1999) Cloud.strm", "https://cdn.example.invalid/matrix.mkv\n")

	svc := a.localMediaService()
	lib, err := a.libraries.CreateLocalFolders(ctx, "Movies", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	localRoot, err := svc.CreateRoot(ctx, lib.ID, root)
	if err != nil {
		t.Fatal(err)
	}

	// Seed pre-0.4 arr-file: rows BEFORE the first scan runs.
	key := core.MovieKey(603)
	oldSTRM := core.Release{
		ID:       "arr:strm-old",
		GUID:     "arr-file:radarr-1:603:0:0:strmhash",
		Name:     "The Matrix (1999) Cloud", // pre-0.4 stripped .strm and used Size 0
		Protocol: "direct",
		Size:     0,
	}
	oldSTRMJSON, err := json.Marshal(oldSTRM)
	if err != nil {
		t.Fatal(err)
	}
	oldMKV := core.Release{
		ID:       "arr:mkv-old",
		GUID:     "arr-file:radarr-1:603:0:0:mkvhash",
		Name:     "The Matrix (1999).mkv",
		Protocol: "direct",
		Size:     4096,
	}
	oldMKVJSON, err := json.Marshal(oldMKV)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key, release_id, release_json, pinned_at) VALUES(?,?,?,1)`,
		int64(key), oldSTRM.ID, string(oldSTRMJSON)); err != nil {
		t.Fatal(err)
	}
	// Two different viewers share the same (rating_key, release_id) in resolver_viewer_choices.
	for _, uid := range []int64{1, 2} {
		if _, err := a.db.ExecContext(ctx,
			`INSERT INTO resolver_viewer_choices(user_id, rating_key, scope, selector, release_id, release_json, chosen_at) VALUES(?,?,'title','',?,?,1)`,
			uid, int64(key), oldMKV.ID, string(oldMKVJSON)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.db.ExecContext(ctx,
		`INSERT INTO playback_resume(user_id, rating_key, release_id, release_json, nzb_hash, updated_at) VALUES(1,?,?,?,'h1',1)`,
		int64(key), oldSTRM.ID, string(oldSTRMJSON)); err != nil {
		t.Fatal(err)
	}

	// Scan with OnScanFinished wired: migration runs automatically right after the first scan.
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		Searcher:       arrTestSearcher{},
		SettleAge:      time.Millisecond,
		OnScanFinished: a.maybeMigrateArrFileReleases,
	})
	if _, err := runner.ScanRoot(ctx, strconv.FormatInt(localRoot.ID, 10)); err != nil {
		t.Fatal(err)
	}
	if !a.arrFileMigrationDone.Load() {
		t.Fatal("expected arrFileMigrationDone gate to close once zero arr-file rows remain")
	}

	// Pin migrated specifically to the .strm release (not the .mkv).
	var pinJSON string
	if err := a.db.QueryRowContext(ctx, `SELECT release_json FROM resolver_pins WHERE rating_key=?`, int64(key)).Scan(&pinJSON); err != nil {
		t.Fatal(err)
	}
	var gotPin core.Release
	if err := json.Unmarshal([]byte(pinJSON), &gotPin); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(gotPin.GUID, "local-file:") || gotPin.Name != "The Matrix (1999) Cloud.strm" {
		t.Fatalf("retired .strm pin migrated to wrong release: %+v", gotPin)
	}

	// Both viewers in resolver_viewer_choices migrated to the .mkv release.
	rows, err := a.db.QueryContext(ctx, `SELECT release_json FROM resolver_viewer_choices WHERE rating_key=?`, int64(key))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	viewerMigrated := 0
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var rel core.Release
		if err := json.Unmarshal([]byte(raw), &rel); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(rel.GUID, "local-file:") || rel.Name != "The Matrix (1999).mkv" {
			t.Fatalf("viewer choice migrated to wrong release: %+v", rel)
		}
		viewerMigrated++
	}
	if viewerMigrated != 2 {
		t.Fatalf("expected 2 migrated viewer choices, got %d", viewerMigrated)
	}

	// playback_resume row also migrated to the .strm release.
	var resumeJSON string
	if err := a.db.QueryRowContext(ctx, `SELECT release_json FROM playback_resume WHERE user_id=1 AND rating_key=?`, int64(key)).Scan(&resumeJSON); err != nil {
		t.Fatal(err)
	}
	var gotResume core.Release
	if err := json.Unmarshal([]byte(resumeJSON), &gotResume); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(gotResume.GUID, "local-file:") || gotResume.Name != "The Matrix (1999) Cloud.strm" {
		t.Fatalf("resume row migrated to wrong release: %+v", gotResume)
	}
}

func TestImportLocalFoldersPluginOfflineRevokedAndNested(t *testing.T) {
	ctx := context.Background()

	// 1. Offline folder on boot 1 is retried on boot 2, while an owner-deleted
	// folder from boot 1 is never recreated.
	a := arrRootsTestApp(t)
	onlineDir := t.TempDir()
	offlineBase := t.TempDir()
	offlineDir := filepath.Join(offlineBase, "nas-share") // does not exist yet on boot 1
	writeBackdated(t, onlineDir, "FilmA/a.mkv", strings.Repeat("v", 2048))
	pluginID := "tv.ether.examples.local-folders"
	if _, err := a.db.ExecContext(ctx, `INSERT INTO plugins_installed(id,name,version,manifest,enabled,installed_at,updated_at) VALUES(?,?,?,?,1,1,1)`,
		pluginID, "Local folders", "1.4.3", "{}"); err != nil {
		t.Fatal(err)
	}
	grants, _ := json.Marshal(map[string]any{"folders": []string{onlineDir, offlineDir}})
	if _, err := a.db.ExecContext(ctx, `INSERT INTO plugins_grants(plugin,grants) VALUES(?,?)`, pluginID, string(grants)); err != nil {
		t.Fatal(err)
	}
	offlineMatchKey := `match:` + mustJSON(t, []string{offlineDir, "FilmB"})
	if _, err := a.db.ExecContext(ctx, `INSERT INTO plugins_kv(plugin,kkey,value,size) VALUES(?,?,?,?)`,
		pluginID, offlineMatchKey, []byte(`{"tmdbId":603,"type":"movie"}`), 26); err != nil {
		t.Fatal(err)
	}

	// Boot 1: onlineDir imported, plugin disabled, top-level marker NOT set yet.
	a.importLocalFoldersPlugin(ctx)
	svc := a.localMediaService()
	roots, err := svc.ListRoots(ctx, 0)
	if err != nil || len(roots) != 1 || roots[0].Path != filepath.Clean(onlineDir) {
		t.Fatalf("boot 1 roots: %+v %v", roots, err)
	}
	if done, err := svc.ImportDone(ctx, localFoldersPluginImport); err != nil || done {
		t.Fatalf("top-level import should remain pending while a folder is offline: done=%v err=%v", done, err)
	}

	// Owner removes onlineDir before boot 2, and the NAS share mounts.
	if err := svc.RemoveRoot(ctx, roots[0].ID, true); err != nil {
		t.Fatal(err)
	}
	writeBackdated(t, offlineDir, "FilmB/b.mkv", strings.Repeat("v", 2048))

	// Boot 2: offlineDir imported with its manual match; owner-deleted onlineDir NOT recreated.
	a.importLocalFoldersPlugin(ctx)
	roots, err = svc.ListRoots(ctx, 0)
	if err != nil || len(roots) != 1 || roots[0].Path != filepath.Clean(offlineDir) {
		t.Fatalf("boot 2 roots: %+v %v", roots, err)
	}
	matches, err := svc.ImportedMatches(ctx, roots[0].ID)
	if err != nil || len(matches) != 1 || matches[0].Dir != "FilmB" || matches[0].TMDB != 603 {
		t.Fatalf("boot 2 imported matches: %+v %v", matches, err)
	}
	if done, err := svc.ImportDone(ctx, localFoldersPluginImport); err != nil || !done {
		t.Fatalf("top-level import should be marked done after all folders imported: done=%v err=%v", done, err)
	}

	// 2. Revoked "folders" grant and cleared grants both import nothing even when stale scanned KV exists.
	for _, tc := range []struct {
		name   string
		grants map[string]any
	}{
		{"revoked", map[string]any{"folders": []string{onlineDir}, "revoked": []string{"folders"}}},
		{"cleared", map[string]any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a2 := arrRootsTestApp(t)
			if _, err := a2.db.ExecContext(ctx, `INSERT INTO plugins_installed(id,name,version,manifest,enabled,installed_at,updated_at) VALUES(?,?,?,?,1,1,1)`,
				pluginID, "Local folders", "1.4.3", "{}"); err != nil {
				t.Fatal(err)
			}
			gBytes, _ := json.Marshal(tc.grants)
			if _, err := a2.db.ExecContext(ctx, `INSERT INTO plugins_grants(plugin,grants) VALUES(?,?)`, pluginID, string(gBytes)); err != nil {
				t.Fatal(err)
			}
			scannedBytes, _ := json.Marshal([]string{onlineDir})
			if _, err := a2.db.ExecContext(ctx, `INSERT INTO plugins_kv(plugin,kkey,value,size) VALUES(?,?,?,?)`,
				pluginID, "scanned", scannedBytes, len(scannedBytes)); err != nil {
				t.Fatal(err)
			}
			a2.importLocalFoldersPlugin(ctx)
			roots, err := a2.localMediaService().ListRoots(ctx, 0)
			if err != nil || len(roots) != 0 {
				t.Fatalf("%s grant should import zero roots, got %+v %v", tc.name, roots, err)
			}
		})
	}

	// 3. Nested plugin folders (parent + parent/sub) create only one root and prefix child matches.
	a3 := arrRootsTestApp(t)
	parent := t.TempDir()
	sub := filepath.Join(parent, "sub")
	writeBackdated(t, sub, "FilmC/c.mkv", strings.Repeat("v", 2048))
	if _, err := a3.db.ExecContext(ctx, `INSERT INTO plugins_installed(id,name,version,manifest,enabled,installed_at,updated_at) VALUES(?,?,?,?,1,1,1)`,
		pluginID, "Local folders", "1.4.3", "{}"); err != nil {
		t.Fatal(err)
	}
	// List child before parent to verify shortest-path ordering still creates only the parent root.
	nestedGrants, _ := json.Marshal(map[string]any{"folders": []string{sub, parent}})
	if _, err := a3.db.ExecContext(ctx, `INSERT INTO plugins_grants(plugin,grants) VALUES(?,?)`, pluginID, string(nestedGrants)); err != nil {
		t.Fatal(err)
	}
	subMatchKey := `match:` + mustJSON(t, []string{sub, "FilmC"})
	if _, err := a3.db.ExecContext(ctx, `INSERT INTO plugins_kv(plugin,kkey,value,size) VALUES(?,?,?,?)`,
		pluginID, subMatchKey, []byte(`{"tmdbId":603,"type":"movie"}`), 26); err != nil {
		t.Fatal(err)
	}
	a3.importLocalFoldersPlugin(ctx)
	svc3 := a3.localMediaService()
	roots3, err := svc3.ListRoots(ctx, 0)
	if err != nil || len(roots3) != 1 || roots3[0].Path != filepath.Clean(parent) {
		t.Fatalf("nested plugin folders created wrong roots: %+v %v", roots3, err)
	}
	matches3, err := svc3.ImportedMatches(ctx, roots3[0].ID)
	if err != nil || len(matches3) != 1 || matches3[0].Dir != "sub/FilmC" || matches3[0].TMDB != 603 {
		t.Fatalf("nested match not prefixed: %+v %v", matches3, err)
	}
	runner3 := localmedia.NewRunner(svc3, localmedia.RunnerOptions{SettleAge: time.Millisecond})
	if _, err := runner3.ScanRoot(ctx, strconv.FormatInt(roots3[0].ID, 10)); err != nil {
		t.Fatal(err)
	}
	rels, err := svc3.LocalReleases(ctx, localmedia.IdentityFromIDs(core.IDs{TMDB: 603}, "movie"), -1, 0)
	if err != nil || len(rels) != 1 {
		t.Fatalf("prefixed nested imported match did not apply on scan: %+v %v", rels, err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
