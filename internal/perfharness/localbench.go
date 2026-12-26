package perfharness

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/metrics"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/libraries" // registers libraries_catalogue_members
	"github.com/braedonsaunders/ether/internal/livestat"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/store"
)

// The 1-million-file local-files gate (spec item 8): a deterministic
// synthetic tree in Radarr and Sonarr naming, scanned and matched by the
// real scan engine, identifier and store with a fake searcher, so the
// claim "nothing a client asks for gets slower as the library grows" is
// measured at 1k, 100k and 1M files. See docs/performance.md.

// TMDB id bases for the synthetic universe. The fake searcher and the
// client-path probes share them.
const (
	LocalBenchMovieTMDBBase = 10_000_000
	LocalBenchShowTMDBBase  = 20_000_000
	localBenchAnimeTMDBBase = 30_000_000
	localBenchDailyTMDBBase = 40_000_000
)

// Probe titles exist at every scale (they are title 1 of their section).
const (
	LocalBenchProbeMovieTMDB = LocalBenchMovieTMDBBase + 1
	LocalBenchProbeShowTMDB  = LocalBenchShowTMDBBase + 1
	LocalBenchProbeSeason    = 1
	LocalBenchProbeEpisode   = 1
	// A targeted rescan adds this season to the probe show.
	LocalBenchNewSeason = 9
)

// LocalBenchSpec sizes one synthetic local-files tree.
type LocalBenchSpec struct {
	Files int
	Seed  uint64 // 0 means the default seed
}

// LocalFilePlan is one file of the synthetic tree. Videos are sparse
// (Size is the apparent size, no bytes are written); small files carry
// their Content.
type LocalFilePlan struct {
	RelPath string
	Size    int64
	Content []byte
	ModTime time.Time
	// ArrTMDB > 0 marks a file Sonarr or Radarr manage: the harness
	// asserts its identity through ArrForRoot and the identifier must
	// not parse, search or score it.
	ArrTMDB     int64
	ArrKind     string // "movie" or "episode"
	ArrSeason   int
	ArrEpisodes []int
}

// Section shares of the file budget, in percent, in emit order. About
// 60k movies and 20k shows fall out of these at 1M files.
var localBenchSections = []struct {
	name  string
	share int
}{
	{"movies", 22},
	{"shows", 55},
	{"anime", 6},
	{"dailies", 3},
	{"personal", 6},
	{"needslook", 3},
	{"clutter", 5},
}

func localBenchBaseTime() time.Time { return time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC) }

// EmitLocalTreePlan streams the deterministic plan for spec: exactly
// spec.Files files, the same on every run and machine.
func EmitLocalTreePlan(spec LocalBenchSpec, emit func(LocalFilePlan) error) error {
	if spec.Files <= 0 {
		return fmt.Errorf("localbench: Files must be positive")
	}
	seed := spec.Seed
	if seed == 0 {
		seed = 0x040
	}
	g := &localPlanGen{
		rng:  rand.New(rand.NewPCG(seed, 0x11fe)),
		emit: emit,
		base: localBenchBaseTime(),
	}
	budgets := make([]int, len(localBenchSections))
	spent := 0
	for i, s := range localBenchSections {
		budgets[i] = spec.Files * s.share / 100
		spent += budgets[i]
	}
	budgets[1] += spec.Files - spent // rounding goes to shows
	for i, s := range localBenchSections {
		if budgets[i] <= 0 {
			continue
		}
		g.left = budgets[i]
		var err error
		switch s.name {
		case "movies":
			err = g.movies()
		case "shows":
			err = g.shows()
		case "anime":
			err = g.anime()
		case "dailies":
			err = g.dailies()
		case "personal":
			err = g.personal()
		case "needslook":
			err = g.needsLook()
		case "clutter":
			err = g.clutter()
		}
		if err != nil {
			return err
		}
		if g.left != 0 {
			return fmt.Errorf("localbench: section %s left %d files unplanned", s.name, g.left)
		}
	}
	return nil
}

type localPlanGen struct {
	rng  *rand.Rand
	emit func(LocalFilePlan) error
	base time.Time
	left int // files left in the current section's budget
	seq  int64
}

// file emits one planned file if the section budget allows, and reports
// whether it did.
func (g *localPlanGen) file(rel string, size int64, content []byte) (bool, error) {
	return g.fileArr(LocalFilePlan{RelPath: rel, Size: size, Content: content})
}

func (g *localPlanGen) fileArr(p LocalFilePlan) (bool, error) {
	if g.left <= 0 {
		return false, nil
	}
	g.left--
	g.seq++
	p.ModTime = g.base.Add(time.Duration(g.seq) * time.Second)
	if err := g.emit(p); err != nil {
		return false, err
	}
	return true, nil
}

func (g *localPlanGen) chance(pct int) bool { return g.rng.IntN(100) < pct }

func movieFolder(i int) (dir, title string, year int) {
	year = 1950 + i%75
	title = fmt.Sprintf("Synth Movie %06d", i)
	return fmt.Sprintf("Movies/%s (%d)", title, year), title, year
}

func showFolder(i int) (dir, title string) {
	title = fmt.Sprintf("Synth Show %05d", i)
	return "TV/" + title, title
}

// ProbeShowNewSeasonDir is where a targeted rescan's new files land.
func ProbeShowNewSeasonDir() string {
	dir, _ := showFolder(1)
	return fmt.Sprintf("%s/Season %02d", dir, LocalBenchNewSeason)
}

func (g *localPlanGen) movies() error {
	for i := 1; g.left > 0; i++ {
		dir, title, year := movieFolder(i)
		tmdb := int64(LocalBenchMovieTMDBBase + i)
		arr := i%10 == 0    // one movie in ten is Radarr-managed
		tagged := i%10 == 5 // one in ten carries a {tmdb-…} folder tag
		nfoIDs := i%20 == 3 // one in twenty carries its ID in the .nfo
		folder := dir
		if tagged {
			folder = fmt.Sprintf("%s {tmdb-%d}", dir, tmdb)
		}
		main := LocalFilePlan{
			RelPath: fmt.Sprintf("%s/%s (%d) [Bluray-2160p][DV HDR10][DTS-HD MA 7.1][x265]-SYNTH.mkv", folder, title, year),
			Size:    int64(8+g.rng.IntN(40)) << 30,
		}
		if arr {
			main.ArrTMDB, main.ArrKind = tmdb, "movie"
		}
		if ok, err := g.fileArr(main); err != nil {
			return err
		} else if !ok {
			return nil
		}
		stem := strings.TrimSuffix(main.RelPath, ".mkv")
		if g.chance(35) { // a second version of the same movie
			v := LocalFilePlan{
				RelPath: fmt.Sprintf("%s/%s (%d) [WEBDL-1080p][EAC3 5.1][x264]-SYNTH.mkv", folder, title, year),
				Size:    int64(2+g.rng.IntN(6)) << 30,
			}
			if arr {
				v.ArrTMDB, v.ArrKind = tmdb, "movie"
			}
			if _, err := g.fileArr(v); err != nil {
				return err
			}
		}
		if g.chance(65) {
			if _, err := g.file(stem+".en.srt", 0, []byte("1\n00:00:00,000 --> 00:00:01,000\nsynthetic\n")); err != nil {
				return err
			}
		}
		if g.chance(35) {
			nfo := fmt.Sprintf("<movie><title>%s</title><year>%d</year></movie>", title, year)
			if nfoIDs {
				nfo = fmt.Sprintf(`<movie><title>%s</title><year>%d</year><uniqueid type="tmdb">%d</uniqueid></movie>`, title, year, tmdb)
			}
			if _, err := g.file(stem+".nfo", 0, []byte(nfo)); err != nil {
				return err
			}
		}
		if g.chance(30) {
			if _, err := g.file(folder+"/poster.jpg", 0, []byte("poster")); err != nil {
				return err
			}
		}
		if g.chance(15) {
			if _, err := g.file(folder+"/Featurettes/Making of.mkv", int64(300+g.rng.IntN(900))<<20, nil); err != nil {
				return err
			}
		}
		if g.chance(10) {
			if _, err := g.file(fmt.Sprintf("%s/%s (%d)-trailer.mkv", folder, title, year), int64(50+g.rng.IntN(150))<<20, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *localPlanGen) shows() error {
	for i := 1; g.left > 0; i++ {
		dir, title := showFolder(i)
		tmdb := int64(LocalBenchShowTMDBBase + i)
		arr := i%10 == 0 // one show in ten is Sonarr-managed
		if g.chance(40) {
			nfo := fmt.Sprintf("<tvshow><title>%s</title></tvshow>", title)
			if _, err := g.file(dir+"/tvshow.nfo", 0, []byte(nfo)); err != nil {
				return err
			}
		}
		seasons := 1 + g.rng.IntN(3)
		for s := 1; s <= seasons; s++ {
			eps := 6 + g.rng.IntN(7)
			for e := 1; e <= eps; e++ {
				rel := fmt.Sprintf("%s/Season %02d/%s - S%02dE%02d - Episode %d [WEBDL-1080p][EAC3 5.1][x264]-SYNTH.mkv", dir, s, title, s, e, e)
				p := LocalFilePlan{RelPath: rel, Size: int64(1+g.rng.IntN(4)) << 30}
				if arr {
					p.ArrTMDB, p.ArrKind, p.ArrSeason, p.ArrEpisodes = tmdb, "episode", s, []int{e}
				}
				if ok, err := g.fileArr(p); err != nil {
					return err
				} else if !ok {
					return nil
				}
				if g.chance(30) {
					if _, err := g.file(strings.TrimSuffix(rel, ".mkv")+".en.srt", 0, []byte("1\n00:00:00,000 --> 00:00:01,000\nsynthetic\n")); err != nil {
						return err
					}
				}
			}
		}
		if g.chance(25) { // specials
			for e := 1; e <= 1+g.rng.IntN(2); e++ {
				rel := fmt.Sprintf("%s/Specials/%s - S00E%02d - Special %d.mkv", dir, title, e, e)
				p := LocalFilePlan{RelPath: rel, Size: int64(500+g.rng.IntN(900)) << 20}
				if arr {
					p.ArrTMDB, p.ArrKind, p.ArrSeason, p.ArrEpisodes = tmdb, "episode", 0, []int{e}
				}
				if _, err := g.fileArr(p); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (g *localPlanGen) anime() error {
	for i := 1; g.left > 0; i++ {
		title := fmt.Sprintf("Synth Anime %04d", i)
		eps := 12 + g.rng.IntN(40)
		for e := 1; e <= eps; e++ {
			rel := fmt.Sprintf("Anime/%s/[SynthSubs] %s - %03d [1080p][HEVC].mkv", title, title, e)
			if ok, err := g.file(rel, int64(700+g.rng.IntN(900))<<20, nil); err != nil {
				return err
			} else if !ok {
				return nil
			}
		}
	}
	return nil
}

func (g *localPlanGen) dailies() error {
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 1; g.left > 0; i++ {
		title := fmt.Sprintf("Synth Daily %03d", i)
		eps := 20 + g.rng.IntN(60)
		for e := range eps {
			day := base.AddDate(0, 0, e)
			rel := fmt.Sprintf("TV Daily/%s/%s - %s.mkv", title, title, day.Format("2006-01-02"))
			if ok, err := g.file(rel, int64(800+g.rng.IntN(900))<<20, nil); err != nil {
				return err
			} else if !ok {
				return nil
			}
		}
	}
	return nil
}

func (g *localPlanGen) personal() error {
	folders := []string{"Personal/Family", "Personal/Holidays", "Personal/Kids", "Personal/Wedding"}
	names := []string{"Beach Day", "Birthday Party", "School Play", "Garden Timelapse", "First Steps", "Road Trip"}
	for i := 1; g.left > 0; i++ {
		rel := fmt.Sprintf("%s/%s %04d.mp4", folders[i%len(folders)], names[i%len(names)], i)
		if _, err := g.file(rel, int64(100+g.rng.IntN(900))<<20, nil); err != nil {
			return err
		}
	}
	return nil
}

func (g *localPlanGen) needsLook() error {
	for i := 1; g.left > 0; i++ {
		rel := fmt.Sprintf("Unsorted/Ambiguous Movie %05d (2020).mkv", i)
		if _, err := g.file(rel, int64(2+g.rng.IntN(6))<<30, nil); err != nil {
			return err
		}
	}
	return nil
}

func (g *localPlanGen) clutter() error {
	kinds := []func(int) string{
		func(i int) string { return fmt.Sprintf("Movies/.DS_Store.%d", i) },
		func(i int) string { return fmt.Sprintf("TV/notes %05d.txt", i) },
		func(i int) string { return fmt.Sprintf("@eaDir/thumb_%05d.jpg", i) },
		func(i int) string { return fmt.Sprintf("#recycle/old %05d.mkv", i) },
		func(i int) string { return fmt.Sprintf("Downloads/Thumbs %05d.db", i) },
	}
	for i := 1; g.left > 0; i++ {
		if _, err := g.file(kinds[i%len(kinds)](i), 0, []byte("clutter")); err != nil {
			return err
		}
	}
	return nil
}

// LocalTreeStats is what WriteLocalTree put on disk.
type LocalTreeStats struct {
	Files int
	Dirs  int
	Arr   map[string]identify.ArrInfo
}

type localTreeWriter struct {
	root string
	dirs sync.Map // dir -> struct{} already created
}

// WriteLocalTree writes sparse videos and small sidecars under root, with
// deterministic old mtimes so nothing looks still-copying. It streams the
// plan, so its own memory stays flat at any scale.
func WriteLocalTree(ctx context.Context, root string, spec LocalBenchSpec, workers int) (LocalTreeStats, error) {
	if workers <= 0 {
		workers = 16
	}
	w := &localTreeWriter{root: root}
	jobs := make(chan LocalFilePlan, 2*workers)
	var files atomic.Int64
	var mu sync.Mutex
	arr := map[string]identify.ArrInfo{}
	errCh := make(chan error, 1)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				if err := w.write(p); err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				files.Add(1)
			}
		}()
	}
	emitErr := EmitLocalTreePlan(spec, func(p LocalFilePlan) error {
		if p.ArrTMDB > 0 {
			mu.Lock()
			arr[p.RelPath] = identify.ArrInfo{
				IDs: identify.IDs{TMDB: p.ArrTMDB}, Kind: p.ArrKind,
				Season: p.ArrSeason, Episodes: append([]int(nil), p.ArrEpisodes...),
			}
			mu.Unlock()
		}
		select {
		case jobs <- p:
			return nil
		case err := <-errCh:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	close(jobs)
	wg.Wait()
	if emitErr != nil {
		return LocalTreeStats{}, emitErr
	}
	select {
	case err := <-errCh:
		return LocalTreeStats{}, err
	default:
	}
	dirs := 0
	w.dirs.Range(func(_, _ any) bool { dirs++; return true })
	return LocalTreeStats{Files: int(files.Load()), Dirs: dirs, Arr: arr}, nil
}

func (w *localTreeWriter) write(p LocalFilePlan) error {
	abs := filepath.Join(w.root, filepath.FromSlash(p.RelPath))
	dir := filepath.Dir(abs)
	if _, ok := w.dirs.Load(dir); !ok {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		w.dirs.Store(dir, struct{}{})
	}
	f, err := os.OpenFile(abs, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if len(p.Content) > 0 {
		if _, err := f.Write(p.Content); err != nil {
			f.Close()
			return err
		}
	} else if p.Size > 0 {
		if err := truncateSparseVideo(f, p.Size); err != nil {
			f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chtimes(abs, p.ModTime, p.ModTime)
}

// WriteLocalBenchNewFiles adds n new episode files of the probe show in
// a new season folder, for the targeted-rescan measurement.
func WriteLocalBenchNewFiles(root string, n int) error {
	dir, title := showFolder(1)
	seasonDir := fmt.Sprintf("%s/Season %02d", dir, LocalBenchNewSeason)
	w := &localTreeWriter{root: root}
	base := localBenchBaseTime()
	for e := 1; e <= n; e++ {
		p := LocalFilePlan{
			RelPath: fmt.Sprintf("%s/%s - S%02dE%02d - New %d [WEBDL-1080p]-SYNTH.mkv", seasonDir, title, LocalBenchNewSeason, e, e),
			Size:    2 << 30,
			ModTime: base.Add(time.Duration(e) * time.Minute),
		}
		if err := w.write(p); err != nil {
			return err
		}
	}
	return nil
}

// LocalBenchSearcher is the fake TMDB searcher. It answers only the
// synthetic universe, by exact title, and counts its searches so the
// report can prove Arr and tag files never reached it for identity.
type LocalBenchSearcher struct {
	Searches atomic.Int64
}

var (
	reSynthMovie = regexp.MustCompile(`^Synth Movie (\d+)$`)
	reSynthShow  = regexp.MustCompile(`^Synth Show (\d+)$`)
	reSynthAnime = regexp.MustCompile(`^Synth Anime (\d+)$`)
	reSynthDaily = regexp.MustCompile(`^Synth Daily (\d+)$`)
	reAmbiguous  = regexp.MustCompile(`^Ambiguous Movie (\d+)$`)
)

func synthNum(re *regexp.Regexp, q string) (int64, bool) {
	m := re.FindStringSubmatch(strings.TrimSpace(q))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	return n, err == nil
}

func (s *LocalBenchSearcher) Search(_ context.Context, query string, year int, kind string) ([]identify.Candidate, error) {
	s.Searches.Add(1)
	one := func(base, n int64, k string) []identify.Candidate {
		return []identify.Candidate{{IDs: identify.IDs{TMDB: base + n}, Title: query, Year: year, Kind: k}}
	}
	switch {
	case kind == "movie":
		if n, ok := synthNum(reSynthMovie, query); ok {
			return one(LocalBenchMovieTMDBBase, n, "movie"), nil
		}
		if n, ok := synthNum(reAmbiguous, query); ok {
			// Two equally good answers: a tie the identifier
			// must send to Needs a look.
			return []identify.Candidate{
				{IDs: identify.IDs{TMDB: 50_000_000 + n}, Title: query, Year: year, Kind: "movie"},
				{IDs: identify.IDs{TMDB: 51_000_000 + n}, Title: query, Year: year, Kind: "movie"},
			}, nil
		}
	case kind == "tv":
		if n, ok := synthNum(reSynthShow, query); ok {
			return one(LocalBenchShowTMDBBase, n, "tv"), nil
		}
		if n, ok := synthNum(reSynthAnime, query); ok {
			return one(localBenchAnimeTMDBBase, n, "tv"), nil
		}
		if n, ok := synthNum(reSynthDaily, query); ok {
			return one(localBenchDailyTMDBBase, n, "tv"), nil
		}
	default:
		if n, ok := synthNum(reSynthMovie, query); ok {
			return one(LocalBenchMovieTMDBBase, n, "movie"), nil
		}
		if n, ok := synthNum(reSynthShow, query); ok {
			return one(LocalBenchShowTMDBBase, n, "tv"), nil
		}
	}
	return nil, nil
}

// LocalBenchEpisodeExists is the fake episode checker: every synthetic
// show has the seasons and episodes the generator wrote.
func LocalBenchEpisodeExists(_ context.Context, ids identify.IDs, season, episode int) (bool, bool) {
	switch {
	case ids.TMDB > LocalBenchShowTMDBBase && ids.TMDB < localBenchAnimeTMDBBase,
		ids.TMDB > localBenchAnimeTMDBBase && ids.TMDB < localBenchDailyTMDBBase,
		ids.TMDB > localBenchDailyTMDBBase && ids.TMDB < 50_000_000:
		return season >= 0 && season <= 50 && episode >= 1 && episode <= 500, true
	}
	return false, false
}

// --- the run ---

// LocalBenchOptions drives one localbench run over several scales.
type LocalBenchOptions struct {
	// OutDir holds each scale's tree and database while it runs.
	OutDir string
	Scales []int // file counts, ascending (default 1k, 100k, 1M)
	Seed   uint64
	// Workers bounds tree-generation parallelism (default 16).
	Workers int
	// Keep leaves each scale's tree and database in place after the
	// run. The default deletes them; a 1M tree is ~150k directories.
	Keep bool
	// NewFiles is how many files the targeted rescan adds (default 100).
	NewFiles int
	// Iterations is how many times each client path is measured per
	// scale (default 30).
	Iterations int
	// HeapProfileDir, when set, receives a heap profile taken right
	// after each scale's first scan (heap-<files>.pprof), for
	// diagnosing what a scan retains.
	HeapProfileDir string
	Progress       func(string)
}

// LocalClientRow is one client path's work at one scale: rows and
// statements from the store's query stats (the gate's numbers) plus
// wall latency (reported; Mac load skews it).
type LocalClientRow struct {
	Name       string        `json:"name"`
	RowsMin    int64         `json:"rowsMin"`
	RowsMax    int64         `json:"rowsMax"`
	QueriesMin int64         `json:"queriesMin"`
	QueriesMax int64         `json:"queriesMax"`
	DBTimeP50  time.Duration `json:"dbTimeP50"`
	Samples    int           `json:"samples"`
	P50        time.Duration `json:"p50"`
	P95        time.Duration `json:"p95"`
	Results    int           `json:"results"` // items the last call returned
}

// LocalWriteLatency is a small watch-state-shaped write's latency.
type LocalWriteLatency struct {
	Writes int           `json:"writes"`
	P50    time.Duration `json:"p50"`
	P95    time.Duration `json:"p95"`
	Max    time.Duration `json:"max"`
	Errors int           `json:"errors"`
}

// LocalScaleReport is one scale's measurements.
type LocalScaleReport struct {
	Files      int               `json:"files"`
	Dirs       int               `json:"dirs"`
	Generate   time.Duration     `json:"generate"`
	FirstScan  time.Duration     `json:"firstScan"`
	Rescan     time.Duration     `json:"rescan"`
	Targeted   time.Duration     `json:"targeted"`           // rescan of one new folder
	PeakHeap   int64             `json:"peakHeapDuringScan"` // peak live heap bytes over the pre-scan baseline
	PeakRSS    int64             `json:"peakRSS"`            // process peak RSS after the first scan (getrusage)
	DBBytes    int64             `json:"dbBytes"`            // ether.db + WAL
	Rows       int64             `json:"fileRows"`
	Matched    int64             `json:"matched"`
	MatchedArr int64             `json:"matchedArr"`
	NeedsLook  int64             `json:"needsLook"`
	Personal   int64             `json:"personal"`
	Unmatched  int64             `json:"unmatched"`
	Searches   int64             `json:"searches"`
	WriteIdle  LocalWriteLatency `json:"writeIdle"`
	WriteScan  LocalWriteLatency `json:"writeDuringScan"`
	Clients    []LocalClientRow  `json:"clients"`
	// ScanTop is the first scan's most expensive statements, so a
	// slow first scan names its own cause.
	ScanQueries int64                 `json:"scanQueries"`
	ScanDBTime  time.Duration         `json:"scanDbTime"`
	ScanTop     []store.StatementStat `json:"scanTop,omitempty"`
}

// LocalBenchReport is the whole run.
type LocalBenchReport struct {
	Scales   []LocalScaleReport `json:"scales"`
	Failures []string           `json:"failures,omitempty"`
}

// Gate thresholds between scales, in the style of the library-scale
// gate (internal/app/perf_gate_test.go): each allows for noise and for
// logarithmic growth, never for linear growth.
const (
	localGateRowsFactor    = 2.0
	localGateRowsSlack     = 200
	localGateQueriesFactor = 1.5
	localGateQueriesSlack  = 20
	localGateDBFactor      = 5.0
	localGateDBSlack       = 10 * time.Millisecond
	localGateHeapFactor    = 2.0
	localGateHeapSlack     = 64 << 20
	localGateWriteFactor   = 4.0
	localGateWriteSlack    = 50 * time.Millisecond
)

// LocalGateFailures compares adjacent scales and the write-under-scan
// and memory bounds. Pure: unit tests feed it synthetic rows.
func LocalGateFailures(scales []LocalScaleReport) []string {
	var out []string
	for i := 1; i < len(scales); i++ {
		s, l := scales[i-1], scales[i]
		byName := map[string]LocalClientRow{}
		for _, r := range s.Clients {
			byName[r.Name] = r
		}
		for _, lr := range l.Clients {
			sr, ok := byName[lr.Name]
			if !ok {
				continue
			}
			where := fmt.Sprintf("%s (%d -> %d files)", lr.Name, s.Files, l.Files)
			if float64(lr.RowsMin) > localGateRowsFactor*float64(sr.RowsMax)+localGateRowsSlack {
				out = append(out, fmt.Sprintf("%s: rows read grow with the library (%d -> %d)", where, sr.RowsMax, lr.RowsMin))
			}
			if float64(lr.QueriesMin) > localGateQueriesFactor*float64(sr.QueriesMax)+localGateQueriesSlack {
				out = append(out, fmt.Sprintf("%s: statements grow with the library (%d -> %d)", where, sr.QueriesMax, lr.QueriesMin))
			}
			if lr.DBTimeP50 > time.Duration(localGateDBFactor*float64(sr.DBTimeP50))+localGateDBSlack {
				out = append(out, fmt.Sprintf("%s: database time grows with the library (%s -> %s)", where, sr.DBTimeP50, lr.DBTimeP50))
			}
		}
		if float64(l.PeakHeap) > localGateHeapFactor*float64(s.PeakHeap)+localGateHeapSlack {
			out = append(out, fmt.Sprintf("scan memory (%d -> %d files): peak heap over baseline grows with the library (%d -> %d bytes)", s.Files, l.Files, s.PeakHeap, l.PeakHeap))
		}
	}
	for _, sc := range scales {
		if sc.WriteScan.Writes == 0 || sc.WriteIdle.Writes == 0 {
			continue
		}
		if sc.WriteScan.P95 > time.Duration(localGateWriteFactor*float64(sc.WriteIdle.P95))+localGateWriteSlack {
			out = append(out, fmt.Sprintf("writes during the %d-file scan wait behind it (p95 %s idle -> %s during scan)", sc.Files, durationSample(sc.WriteIdle.P95, sc.WriteIdle.Writes), durationSample(sc.WriteScan.P95, sc.WriteScan.Writes)))
		}
	}
	return out
}

func (o LocalBenchOptions) progress(format string, a ...any) {
	if o.Progress != nil {
		o.Progress(fmt.Sprintf(format, a...))
	}
}

// RunLocalBench generates, scans and measures each scale in turn.
func RunLocalBench(ctx context.Context, opts LocalBenchOptions) (*LocalBenchReport, error) {
	if opts.OutDir == "" {
		return nil, fmt.Errorf("localbench: OutDir is required")
	}
	if len(opts.Scales) == 0 {
		opts.Scales = []int{1_000, 100_000, 1_000_000}
	}
	if opts.NewFiles <= 0 {
		opts.NewFiles = 100
	}
	if opts.Iterations <= 0 {
		opts.Iterations = 30
	}
	rep := &LocalBenchReport{}
	for _, files := range opts.Scales {
		sr, err := runLocalBenchScale(ctx, opts, files)
		if err != nil {
			return rep, fmt.Errorf("scale %d: %w", files, err)
		}
		rep.Scales = append(rep.Scales, sr)
	}
	rep.Failures = LocalGateFailures(rep.Scales)
	return rep, nil
}

func runLocalBenchScale(ctx context.Context, opts LocalBenchOptions, files int) (LocalScaleReport, error) {
	spec := LocalBenchSpec{Files: files, Seed: opts.Seed}
	dir := filepath.Join(opts.OutDir, fmt.Sprintf("files-%d", files))
	dbPath := filepath.Join(opts.OutDir, fmt.Sprintf("ether-%d.db", files))
	if !opts.Keep {
		defer func() {
			_ = os.RemoveAll(dir)
			for _, suffix := range []string{"", "-wal", "-shm"} {
				_ = os.Remove(dbPath + suffix)
			}
		}()
	}
	sr := LocalScaleReport{Files: files}

	opts.progress("%d files: generating the tree", files)
	start := time.Now()
	stats, err := WriteLocalTree(ctx, dir, spec, opts.Workers)
	if err != nil {
		return sr, fmt.Errorf("generate: %w", err)
	}
	sr.Generate, sr.Dirs = time.Since(start), stats.Dirs
	if stats.Files != files {
		return sr, fmt.Errorf("generate: wrote %d files, want %d", stats.Files, files)
	}

	db, err := store.OpenPath(ctx, dbPath)
	if err != nil {
		return sr, err
	}
	defer db.Close()
	// The app runs the store's WAL checkpointer for the life of the
	// server (as does syncbench); without it a scan's writes pile up
	// in the WAL and every read walks its frames, which is a harness
	// artifact, not the engine's cost.
	cpCtx, stopCheckpointer := context.WithCancel(ctx)
	defer stopCheckpointer()
	go store.RunCheckpointer(cpCtx, db, func() bool { return true }, nil)
	svc, err := localmedia.New(db, localmedia.Options{})
	if err != nil {
		return sr, err
	}
	root, err := svc.CreateRoot(ctx, 7, dir)
	if err != nil {
		return sr, err
	}
	rootID := strconv.FormatInt(root.ID, 10)

	// A one-row watch-state-shaped write target on the same database:
	// its latency is what a scan must never hold up.
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS localbench_watch (id INTEGER PRIMARY KEY, position INTEGER NOT NULL, at INTEGER NOT NULL)`); err != nil {
		return sr, err
	}
	if sr.WriteIdle, err = measureWrites(ctx, db, 30); err != nil {
		return sr, err
	}

	searcher := &LocalBenchSearcher{}
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		Searcher:       searcher,
		EpisodeChecker: LocalBenchEpisodeExists,
		SettleAge:      time.Millisecond,
		ArrForRoot: func(context.Context, localmedia.Root) (map[string]identify.ArrInfo, error) {
			return stats.Arr, nil
		},
	})

	// First scan, with the memory sampler and the writer running.
	runtime.GC()
	baseline := heapInuse()
	sampler := startHeapSampler()
	writer := startWriteLoop(db)
	opts.progress("%d files: first scan", files)
	scanCtx, scanStats := store.WithQueryStats(ctx)
	start = time.Now()
	sum, err := runner.ScanRoot(scanCtx, rootID)
	sr.FirstScan = time.Since(start)
	sr.ScanQueries, sr.ScanDBTime = scanStats.Queries(), scanStats.DBTime()
	if top := scanStats.Statements(); len(top) > 0 {
		sr.ScanTop = top[:min(5, len(top))]
	}
	sr.PeakHeap = sampler.Stop() - baseline
	if sr.PeakHeap < 0 {
		sr.PeakHeap = 0
	}
	sr.WriteScan = writer.Stop()
	sr.PeakRSS = peakRSS()
	if opts.HeapProfileDir != "" {
		runtime.GC()
		if pf, perr := os.Create(filepath.Join(opts.HeapProfileDir, fmt.Sprintf("heap-%d.pprof", files))); perr == nil {
			_ = pprof.WriteHeapProfile(pf)
			pf.Close()
		}
	}
	if err != nil {
		return sr, fmt.Errorf("first scan: %w", err)
	}
	if !sum.Status.Online {
		return sr, fmt.Errorf("first scan: root offline: %s", sum.Status.Reason)
	}
	sr.Searches = searcher.Searches.Load()
	if err := fillLocalBenchCounts(ctx, db, &sr); err != nil {
		return sr, err
	}
	if sr.Matched == 0 {
		return sr, fmt.Errorf("first scan matched nothing")
	}

	opts.progress("%d files: rescan of the unchanged tree", files)
	start = time.Now()
	sum, err = runner.ScanRoot(ctx, rootID)
	sr.Rescan = time.Since(start)
	if err != nil {
		return sr, fmt.Errorf("rescan: %w", err)
	}
	if sum.Changes != 0 {
		return sr, fmt.Errorf("rescan of an unchanged tree reported %d changes", sum.Changes)
	}

	// Targeted rescan after new files land in one new folder.
	if err := WriteLocalBenchNewFiles(dir, opts.NewFiles); err != nil {
		return sr, err
	}
	opts.progress("%d files: targeted rescan after %d new files", files, opts.NewFiles)
	start = time.Now()
	if _, err := runner.Rescan(ctx, rootID, ProbeShowNewSeasonDir()); err != nil {
		return sr, fmt.Errorf("targeted rescan: %w", err)
	}
	sr.Targeted = time.Since(start)
	probeShow := localmedia.IdentityFromIDs(core.IDs{TMDB: LocalBenchProbeShowTMDB}, "episode")
	if rels, err := svc.LocalReleases(ctx, probeShow, LocalBenchNewSeason, 1); err != nil || len(rels) != 1 {
		return sr, fmt.Errorf("targeted rescan: new episode not offered (%d releases, %v)", len(rels), err)
	}

	// Client paths are measured with the planner statistics the store
	// maintains itself at startup and in daily maintenance
	// (store.RefreshStatistics): a just-scanned database's tables are
	// stale in exactly its terms. Without statistics SQLite sorts
	// whole queues for first pages; with them every path below is an
	// index walk, which is the production steady state.
	if analysed, err := store.RefreshStatistics(ctx, db); err != nil {
		return sr, fmt.Errorf("planner statistics: %w", err)
	} else if len(analysed) > 0 {
		opts.progress("%d files: planner statistics refreshed for %d tables", files, len(analysed))
	}

	sr.DBBytes = fileSize(dbPath) + fileSize(dbPath+"-wal")
	sr.Clients = measureLocalClients(ctx, svc, opts.Iterations)
	// Prove the probes are real: every client row must have found work.
	for _, r := range sr.Clients {
		if r.Results == 0 {
			return sr, fmt.Errorf("client path %q returned nothing at %d files", r.Name, files)
		}
	}
	return sr, nil
}

func fillLocalBenchCounts(ctx context.Context, db *sql.DB, sr *LocalScaleReport) error {
	count := func(q string, dst *int64) error {
		return db.QueryRowContext(ctx, q).Scan(dst)
	}
	for _, c := range []struct {
		q   string
		dst *int64
	}{
		{`SELECT COUNT(*) FROM local_files`, &sr.Rows},
		{`SELECT COUNT(*) FROM local_files WHERE match_state='matched'`, &sr.Matched},
		{`SELECT COUNT(*) FROM local_files WHERE match_state='matched' AND match_source='arr'`, &sr.MatchedArr},
		{`SELECT COUNT(*) FROM local_files WHERE match_state='needs_look'`, &sr.NeedsLook},
		{`SELECT COUNT(*) FROM local_files WHERE match_state='personal'`, &sr.Personal},
		{`SELECT COUNT(*) FROM local_files WHERE match_state='unmatched'`, &sr.Unmatched},
	} {
		if err := count(c.q, c.dst); err != nil {
			return err
		}
	}
	return nil
}

// measureLocalClients runs each client path under fresh query stats.
func measureLocalClients(ctx context.Context, svc *localmedia.Service, iterations int) []LocalClientRow {
	movie := localmedia.IdentityFromIDs(core.IDs{TMDB: LocalBenchProbeMovieTMDB}, "movie")
	show := localmedia.IdentityFromIDs(core.IDs{TMDB: LocalBenchProbeShowTMDB}, "episode")
	ops := []struct {
		name string
		run  func(context.Context) (int, error)
	}{
		{"LocalReleases movie", func(ctx context.Context) (int, error) {
			rels, err := svc.LocalReleases(ctx, movie, -1, 0)
			return len(rels), err
		}},
		{"LocalReleases episode", func(ctx context.Context) (int, error) {
			rels, err := svc.LocalReleases(ctx, show, LocalBenchProbeSeason, LocalBenchProbeEpisode)
			return len(rels), err
		}},
		{"HasLocalFileForSearch movie", func(ctx context.Context) (int, error) {
			ok := svc.HasLocalFileForSearch(ctx, core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{TMDB: LocalBenchProbeMovieTMDB}, Title: "Synth Movie 000001"})
			return boolInt(ok), nil
		}},
		{"HasLocalFileForSearch episode", func(ctx context.Context) (int, error) {
			ok := svc.HasLocalFileForSearch(ctx, core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{TMDB: LocalBenchProbeShowTMDB}, Season: LocalBenchProbeSeason, Episode: LocalBenchProbeEpisode, Title: "Synth Show 00001"})
			return boolInt(ok), nil
		}},
		{"Library browse page 1 (personal)", func(ctx context.Context) (int, error) {
			items, err := svc.ListPersonal(ctx, 7, 50, 0)
			return len(items), err
		}},
		{"Needs a look page 1", func(ctx context.Context) (int, error) {
			items, err := svc.NeedsLook(ctx, 7, 50)
			return len(items), err
		}},
		{"Health", func(ctx context.Context) (int, error) {
			rows, err := svc.Health(ctx, 0)
			return len(rows), err
		}},
	}
	out := make([]LocalClientRow, 0, len(ops))
	for _, op := range ops {
		row := LocalClientRow{Name: op.name, RowsMin: -1, QueriesMin: -1}
		var durs, dbDurs []time.Duration
		for range iterations {
			qctx, stats := store.WithQueryStats(ctx)
			start := time.Now()
			n, err := op.run(qctx)
			dur := time.Since(start)
			if err != nil {
				row.Results = 0
				break
			}
			durs = append(durs, dur)
			dbDurs = append(dbDurs, stats.DBTime())
			row.Results = n
			row.RowsMax = max(row.RowsMax, stats.Rows())
			row.QueriesMax = max(row.QueriesMax, stats.Queries())
			if row.RowsMin < 0 || stats.Rows() < row.RowsMin {
				row.RowsMin = stats.Rows()
			}
			if row.QueriesMin < 0 || stats.Queries() < row.QueriesMin {
				row.QueriesMin = stats.Queries()
			}
		}
		if row.RowsMin < 0 {
			row.RowsMin = 0
		}
		if row.QueriesMin < 0 {
			row.QueriesMin = 0
		}
		row.Samples = len(durs)
		row.P50, row.P95 = percentile50(durs), percentile95(durs)
		row.DBTimeP50 = percentile50(dbDurs)
		out = append(out, row)
	}
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func percentile50(d []time.Duration) time.Duration { return percentile(d, 0.5) }
func percentile95(d []time.Duration) time.Duration { return percentile(d, 0.95) }

// --- write latency ---

func benchWrite(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `INSERT INTO localbench_watch(id, position, at) VALUES(1, 42, 1)
		ON CONFLICT(id) DO UPDATE SET position=position+1, at=at+1`)
	return err
}

func measureWrites(ctx context.Context, db *sql.DB, n int) (LocalWriteLatency, error) {
	var durs []time.Duration
	out := LocalWriteLatency{}
	for range n {
		start := time.Now()
		if err := benchWrite(ctx, db); err != nil {
			return out, err
		}
		d := time.Since(start)
		durs = append(durs, d)
		out.Max = max(out.Max, d)
	}
	out.Writes = len(durs)
	out.P50, out.P95 = percentile50(durs), percentile95(durs)
	return out, nil
}

type writeLoop struct {
	stop chan struct{}
	done chan LocalWriteLatency
}

func startWriteLoop(db *sql.DB) *writeLoop {
	l := &writeLoop{stop: make(chan struct{}), done: make(chan LocalWriteLatency, 1)}
	go func() {
		var durs []time.Duration
		out := LocalWriteLatency{}
		for {
			select {
			case <-l.stop:
				out.Writes = len(durs)
				out.P50, out.P95 = percentile50(durs), percentile95(durs)
				l.done <- out
				return
			default:
			}
			start := time.Now()
			if err := benchWrite(context.Background(), db); err != nil {
				out.Errors++
			} else {
				d := time.Since(start)
				durs = append(durs, d)
				out.Max = max(out.Max, d)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	return l
}

func (l *writeLoop) Stop() LocalWriteLatency {
	close(l.stop)
	return <-l.done
}

// --- memory ---

// heapInuse is the Go heap's live bytes at the last completed GC
// (runtime/metrics /gc/heap/live). Not HeapAlloc: that counts
// not-yet-collected garbage, so on a long scan it grows with
// allocation rate between GCs and reads as retention. A heap
// profile after a 200k-file scan showed the retained set flat
// (releaseparse's bounded memo, the harness's own Arr map, and
// nothing per file), while HeapAlloc peaked several times higher.
func heapInuse() int64 {
	samples := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(samples)
	if samples[0].Value.Kind() == metrics.KindUint64 {
		return int64(samples[0].Value.Uint64())
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

type heapSampler struct {
	stop chan struct{}
	done chan int64
}

func startHeapSampler() *heapSampler {
	s := &heapSampler{stop: make(chan struct{}), done: make(chan int64, 1)}
	go func() {
		peak := heapInuse()
		t := time.NewTicker(10 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				s.done <- peak
				return
			case <-t.C:
				if h := heapInuse(); h > peak {
					peak = h
				}
			}
		}
	}()
	return s
}

func (s *heapSampler) Stop() int64 {
	close(s.stop)
	return <-s.done
}

func fileSize(path string) int64 {
	fi, err := livestat.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// WriteLocalBenchReport renders the report as Markdown.
func WriteLocalBenchReport(w io.Writer, rep *LocalBenchReport) {
	fmt.Fprintln(w, "# Local files at scale (etherperf localbench)")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "A deterministic synthetic tree (Radarr and Sonarr naming, sparse files),")
	fmt.Fprintln(w, "scanned and matched by the real engine with a fake searcher. Memory is")
	fmt.Fprintln(w, "peak live Go heap over the pre-scan baseline, sampled during the first scan;")
	fmt.Fprintln(w, "peak RSS is the process peak after it. Client paths run after the")
	fmt.Fprintln(w, "store's own planner-statistics refresh, as at server startup. Latency")
	fmt.Fprintln(w, "on a shared Mac is skewed by other load: the gate reads rows,")
	fmt.Fprintln(w, "statements and database time.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "| files | dirs | generate | first scan | rescan | targeted +100 | peak heap over base | peak RSS | database |")
	fmt.Fprintln(w, "|---:|---:|---:|---:|---:|---:|---:|---:|---:|")
	for _, s := range rep.Scales {
		fmt.Fprintf(w, "| %d | %d | %s | %s | %s | %s | %s | %s | %s |\n", s.Files, s.Dirs,
			s.Generate.Round(time.Millisecond), s.FirstScan.Round(time.Millisecond),
			s.Rescan.Round(time.Millisecond), s.Targeted.Round(time.Millisecond),
			humanBytes(s.PeakHeap), humanBytes(s.PeakRSS), humanBytes(s.DBBytes))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "| files | stored rows | matched | of those, Arr | needs a look | personal | unmatched | searches |")
	fmt.Fprintln(w, "|---:|---:|---:|---:|---:|---:|---:|---:|")
	for _, s := range rep.Scales {
		fmt.Fprintf(w, "| %d | %d | %d | %d | %d | %d | %d | %d |\n", s.Files, s.Rows, s.Matched, s.MatchedArr, s.NeedsLook, s.Personal, s.Unmatched, s.Searches)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "First-scan database work (statements, driver time, most expensive first):")
	fmt.Fprintln(w)
	for _, s := range rep.Scales {
		fmt.Fprintf(w, "- %d files: %d statements, %s in the driver\n", s.Files, s.ScanQueries, s.ScanDBTime.Round(time.Millisecond))
		for _, st := range s.ScanTop {
			sql := strings.Join(strings.Fields(st.SQL), " ")
			if len(sql) > 110 {
				sql = sql[:110] + "…"
			}
			fmt.Fprintf(w, "  - %s × %d: `%s`\n", st.Time.Round(time.Millisecond), st.Count, sql)
		}
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "## Client paths")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "| files | path | rows min–max | statements min–max | db p50 | p50 | p95 | results |")
	fmt.Fprintln(w, "|---:|---|---:|---:|---:|---:|---:|---:|")
	for _, s := range rep.Scales {
		for _, r := range s.Clients {
			fmt.Fprintf(w, "| %d | %s | %d–%d | %d–%d | %s | %s | %s | %d |\n", s.Files, r.Name,
				r.RowsMin, r.RowsMax, r.QueriesMin, r.QueriesMax,
				durationSample(r.DBTimeP50.Round(time.Microsecond), r.Samples), durationSample(r.P50.Round(time.Microsecond), r.Samples), durationSample(r.P95.Round(time.Microsecond), r.Samples), r.Results)
		}
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "## Writes while a scan runs")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "| files | idle p95 | during scan p95 | during scan max | writes | write errors |")
	fmt.Fprintln(w, "|---:|---:|---:|---:|---:|---:|")
	for _, s := range rep.Scales {
		fmt.Fprintf(w, "| %d | %s | %s | %s | %d | %d |\n", s.Files,
			s.WriteIdle.P95.Round(time.Microsecond), s.WriteScan.P95.Round(time.Microsecond),
			s.WriteScan.Max.Round(time.Microsecond), s.WriteScan.Writes, s.WriteScan.Errors)
	}
	fmt.Fprintln(w)
	if len(rep.Failures) == 0 {
		fmt.Fprintln(w, "Gate: **pass** — no client path's rows, statements or database time grow")
		fmt.Fprintln(w, "with the library; scan memory stays flat; writes during a scan do not")
		fmt.Fprintln(w, "wait behind it.")
	} else {
		fmt.Fprintln(w, "Gate: **fail**")
		fmt.Fprintln(w)
		for _, f := range rep.Failures {
			fmt.Fprintf(w, "- %s\n", f)
		}
	}
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
