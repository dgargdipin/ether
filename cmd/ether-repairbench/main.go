// ether-repairbench performs explicitly invoked live experiments; ordinary Go
// tests remain offline. Credentials are read from the owner's existing config.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/par2"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/usenet"
)

type sample struct {
	Number          int     `json:"number"`
	Title           string  `json:"title"`
	Kind            string  `json:"kind"`
	Release         string  `json:"release"`
	NZBSHA256       string  `json:"nzbSHA256"`
	Bytes           int64   `json:"listedBytes"`
	Files           int     `json:"files"`
	Articles        int     `json:"articles"`
	ListingGaps     int     `json:"listingGaps"`
	PlannedReads    int     `json:"plannedReads"`
	CompletedReads  int     `json:"completedReads"`
	BodyOK          int     `json:"bodyOK"`
	Missing         int     `json:"missing"`
	Corrupt         int     `json:"corrupt"`
	Transient       int     `json:"transient"`
	DownloadedBytes int64   `json:"downloadedBytes"`
	SampleBytes     int64   `json:"sampleBytes"`
	MetadataBytes   int64   `json:"metadataBytes"`
	MetadataStatus  string  `json:"metadataStatus"`
	ParFiles        int     `json:"parFiles"`
	SliceBytes      int64   `json:"sliceBytes"`
	ProtectedFiles  int     `json:"protectedFiles"`
	Status          string  `json:"status"`
	Seconds         float64 `json:"seconds"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ether-repairbench", flag.ContinueOnError)
	configDir := fs.String("config-dir", config.DefaultDataDir(), "existing owner config directory (read only)")
	dir := fs.String("dir", "", "private experiment directory (required)")
	count := fs.Int("titles", 12, "random titles to search")
	perTitle := fs.Int("releases", 2, "NZBs to sample per title")
	seed := fs.Int64("seed", 20261021, "reproducible random seed")
	mode := fs.String("mode", "sample", "sample, exercise, download or sab-config")
	sampleNo := fs.Int("sample", 0, "one saved sample number; 0 selects all for exercise")
	maxBytes := fs.Int64("max-bytes", 8<<30, "maximum decoded article bytes per experiment")
	timeout := fs.Duration("timeout", 30*time.Minute, "overall experiment deadline")
	cpuProfile := fs.String("cpu-profile", "", "optional CPU profile output for download diagnosis")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" || *count < 1 || *perTitle < 1 || *maxBytes < 1 {
		return errors.New("invalid experiment bounds")
	}
	if *cpuProfile != "" {
		profile, err := os.OpenFile(*cpuProfile, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer profile.Close()
		if err := pprof.StartCPUProfile(profile); err != nil {
			return err
		}
		defer pprof.StopCPUProfile()
	}
	if err := os.MkdirAll(*dir, 0700); err != nil {
		return err
	}
	cfg, err := config.Read(*configDir)
	if err != nil {
		return errors.New("cannot read owner configuration")
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	providers := append([]config.UsenetProvider(nil), cfg.Usenet.Providers...)
	enabled := 0
	for i := range providers {
		providers[i].Connections = min(4, max(1, providers[i].Connections))
		providers[i].MinIdle = -1
		if providers[i].Enabled {
			enabled++
		}
	}
	if enabled == 0 {
		return errors.New("no enabled Usenet providers")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	fetch := usenet.New(providers, usenet.Options{Logger: log})
	defer fetch.Close()
	if *mode == "exercise" {
		return exercise(ctx, *dir, fetch, *maxBytes, *sampleNo)
	}
	if *mode == "sab-config" {
		return sabConfig(*dir, cfg, *sampleNo)
	}
	if *mode == "download" {
		return downloadSample(ctx, *dir, fetch, *maxBytes, *sampleNo)
	}
	if *mode != "sample" {
		return errors.New("unknown mode")
	}
	if err := os.MkdirAll(filepath.Join(*dir, "state"), 0700); err != nil {
		return err
	}
	db, err := store.Open(ctx, filepath.Join(*dir, "state"))
	if err != nil {
		return err
	}
	defer db.Close()
	indexers := []config.Indexer{}
	for _, v := range cfg.Indexers {
		if v.Enabled {
			indexers = append(indexers, v)
		}
	}
	if len(indexers) == 0 {
		return errors.New("no enabled indexers")
	}
	idx := newznab.NewManager(db, indexers, newznab.Options{Logger: log, MaxParallel: 2})
	client := tmdb.NewFromConfig(cfg.Catalog, log)
	rng := rand.New(rand.NewSource(*seed))
	ledger := &byteBudget{limit: *maxBytes}
	number, err := lastSampleNumber(*dir)
	if err != nil {
		return err
	}
	report, err := os.OpenFile(filepath.Join(*dir, "samples.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer report.Close()
	for t := 0; t < *count && ctx.Err() == nil && ledger.remaining() > 0; t++ {
		req := core.SearchRequest{}
		kind := "movie"
		page := 1 + rng.Intn(10)
		if t%2 == 0 {
			p, err := client.DiscoverMovies(ctx, tmdb.DiscoverParams{Page: page, SortBy: "popularity.desc", VoteCountGTE: 100, ReleaseDateLTE: time.Now().Format("2006-01-02")})
			if err != nil || len(p.Results) == 0 {
				fmt.Println("catalogue movie request failed")
				continue
			}
			v := p.Results[rng.Intn(len(p.Results))]
			req = core.SearchRequest{Type: core.TypeMovie, Title: v.Title, IDs: core.IDs{TMDB: v.ID}}
			if d, e := client.MovieDetails(ctx, v.ID); e == nil {
				req.IDs.IMDB = d.IMDBID
			}
		} else {
			kind = "episode"
			p, err := client.DiscoverTV(ctx, tmdb.DiscoverParams{Page: page, SortBy: "popularity.desc", VoteCountGTE: 100})
			if err != nil || len(p.Results) == 0 {
				fmt.Println("catalogue TV request failed")
				continue
			}
			v := p.Results[rng.Intn(len(p.Results))]
			req = core.SearchRequest{Type: core.TypeEpisode, Title: v.Name, IDs: core.IDs{TMDB: v.ID}, Season: 1, Episode: 1}
			if d, e := client.TVDetails(ctx, v.ID); e == nil && d.ExternalIDs != nil {
				req.IDs.IMDB = d.ExternalIDs.IMDBID
				req.IDs.TVDB = d.ExternalIDs.TVDBID
			}
		}
		results, err := idx.Search(ctx, req)
		if err != nil {
			fmt.Printf("search %d %s failed\n", t, kind)
			continue
		}
		rng.Shuffle(len(results), func(i, j int) { results[i], results[j] = results[j], results[i] })
		used := 0
		for _, rel := range results {
			if used >= *perTitle || ledger.remaining() <= 0 || ctx.Err() != nil {
				break
			}
			if rel.Size > 12<<30 || rel.Size <= 0 {
				continue
			}
			body, err := idx.FetchNZB(ctx, rel)
			if err != nil {
				continue
			}
			doc, err := nzb.Parse(body)
			if err != nil {
				continue
			}
			number, err = saveSample(*dir, number, body)
			if err != nil {
				return err
			}
			used++
			hash := sha256.Sum256(body)
			s := sample{Number: number, Title: req.Title, Kind: kind, Release: rel.Name, NZBSHA256: hex.EncodeToString(hash[:]), Bytes: rel.Size, Files: len(doc.Files)}
			start := time.Now()
			sampleCtx, c := context.WithTimeout(ctx, 90*time.Second)
			inspectWithBudget(sampleCtx, doc, fetch, rng, &s, ledger)
			c()
			s.Seconds = time.Since(start).Seconds()
			if err := json.NewEncoder(report).Encode(s); err != nil {
				return err
			}
			fmt.Printf("sample=%d kind=%s files=%d par=%d slice=%d body=%d missing=%d corrupt=%d transient=%d bytes=%d\n", number, kind, s.Files, s.ParFiles, s.SliceBytes, s.BodyOK, s.Missing, s.Corrupt, s.Transient, s.DownloadedBytes)
		}
	}
	fmt.Printf("sample batch complete: downloaded=%d\n", *maxBytes-ledger.remaining())
	return ctx.Err()
}
func lastSampleNumber(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	var highest int
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), "sample-")
		suffix, nzbName := strings.CutSuffix(suffix, ".nzb")
		if ok && nzbName {
			if n, err := strconv.Atoi(suffix); err == nil {
				highest = max(highest, n)
			}
		}
	}
	return highest, nil
}

func saveSample(dir string, number int, body []byte) (int, error) {
	for number < int(^uint(0)>>1) {
		number++
		path := filepath.Join(dir, fmt.Sprintf("sample-%03d.nzb", number))
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		_, writeErr := file.Write(body)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return 0, errors.Join(err, os.Remove(path))
		}
		return number, nil
	}
	return 0, errors.New("no sample numbers left")
}

func inspectWithBudget(ctx context.Context, doc *nzb.NZB, fetch core.ArticleFetcher, rng *rand.Rand, s *sample, ledger *byteBudget) {
	const maxPAR2Listed = 4 << 20
	const maxPAR2Decoded = 8 << 20
	type article struct {
		file *nzb.File
		seg  nzb.Segment
	}
	var all []article
	var parity []*nzb.File
	for _, f := range doc.Files {
		s.Articles += len(f.Segments)
		s.ListingGaps += f.SegmentCount() - len(f.Segments)
		if f.Info.Kind == nzb.KindPar2 {
			s.ParFiles++
			if f.Bytes() <= maxPAR2Listed {
				parity = append(parity, f)
			}
		}
		for _, a := range f.Segments {
			all = append(all, article{f, a})
		}
	}
	rng.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	s.PlannedReads = min(32, len(all))
	reader := newBudgetFetcher(fetch, ledger, ledger.limit, doc)
	type cachedPart struct {
		data []byte
		err  error
	}
	sampled := make(map[articleKey]cachedPart)
	for _, a := range all[:s.PlannedReads] {
		b, _, err := reader.BodyPart(ctx, a.seg.MessageID, a.file.Groups, core.PriorityPrefetch)
		damaged := errors.Is(err, core.ErrArticleMissing) || errors.Is(err, core.ErrArticleCorrupt)
		if !damaged && experimentFailure(ctx, err, false) != "" {
			break
		}
		s.CompletedReads++
		switch {
		case err == nil:
			s.BodyOK++
		case errors.Is(err, core.ErrArticleMissing):
			s.Missing++
		case errors.Is(err, core.ErrArticleCorrupt):
			s.Corrupt++
		default:
			s.Transient++
		}
		if a.file.Info.Kind == nzb.KindPar2 && a.file.Bytes() <= maxPAR2Listed {
			sampled[articleKey{a.file, a.seg.Number}] = cachedPart{b, err}
		}
	}
	s.SampleBytes = reader.bytes.Load()
	if s.ParFiles == 0 {
		s.MetadataStatus = "not-listed"
	} else if len(parity) == 0 {
		s.MetadataStatus = "skipped"
	} else {
		s.MetadataStatus = "unavailable"
	}
	sort.SliceStable(parity, func(i, j int) bool { return parity[i].Bytes() < parity[j].Bytes() })
	for _, f := range parity {
		var data []byte
		incomplete := f.SegmentCount() != len(f.Segments)
		for _, a := range f.Segments {
			if ctx.Err() != nil {
				incomplete = true
				break
			}
			part, ok := sampled[articleKey{f, a.Number}]
			if !ok {
				part.data, _, part.err = reader.BodyPart(ctx, a.MessageID, f.Groups, core.PriorityPrefetch)
			}
			if part.err != nil {
				incomplete = true
				if experimentFailure(ctx, part.err, false) != "" {
					break
				}
				continue
			}
			if len(part.data) > maxPAR2Decoded-len(data) {
				incomplete = true
				break
			}
			data = append(data, part.data...)
		}
		if set, err := par2.ParseContext(ctx, data); err == nil {
			if m, ok := set.FirstProtectedMain(); ok {
				s.SliceBytes = m.SliceSize
				s.ProtectedFiles = len(m.Files)
				s.MetadataStatus = "available"
				break
			}
			incomplete = true
		}
		if incomplete {
			s.MetadataStatus = "incomplete"
		}
		if ctx.Err() != nil {
			break
		}
	}
	s.DownloadedBytes = reader.bytes.Load()
	s.MetadataBytes = s.DownloadedBytes - s.SampleBytes
	s.Status = core.ArticleSampleVerdict(ctx, s.PlannedReads, s.BodyOK+s.Missing+s.Corrupt, s.Missing+s.Corrupt+s.ListingGaps)
}

type articleKey struct {
	file *nzb.File
	part int
}
