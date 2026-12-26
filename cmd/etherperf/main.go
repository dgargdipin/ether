// Command etherperf measures Ether the way clients use it: it copies a real
// data directory, starts a real Ether process on it with outbound network
// blocked, replays each client's request sequence (Plex, Jellyfin and Emby
// apps including Infuse, Silo, Stremio and the owner console) cold, warm,
// under concurrent viewers and beside a busy catalogue writer, and reports
// every endpoint against its latency budget together with the database work
// the server did for it. It then runs EXPLAIN QUERY PLAN on every statement
// those requests executed and ranks them.
//
//	go run ./cmd/etherperf real -source ~/path/to/data
//
// See docs/performance.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/perfharness"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	var err error
	code := 0
	switch os.Args[1] {
	case "real":
		code, err = runReal(ctx, os.Args[2:])
	case "audit":
		err = runAudit(ctx, os.Args[2:])
	case "episodes":
		err = runEpisodes(ctx, os.Args[2:])

	case "fixture":
		err = runFixture(ctx, os.Args[2:])
	case "longtail":
		err = runLongTail(ctx, os.Args[2:])
	case "sizes":
		err = runSizes(ctx, os.Args[2:])
	case "localbench":
		code, err = runLocalBench(ctx, os.Args[2:])
	case "syncbench":
		err = runSyncBench(ctx, os.Args[2:])
	case "rankbench":
		err = runRankBench(ctx, os.Args[2:])
	case "tailbench":
		err = runTailBench(ctx, os.Args[2:])
	case "pgcopy":
		err = runPGCopy(ctx, os.Args[2:])
	case "baseline-fixture":
		err = runBaselineFixture(ctx, os.Args[2:])
	case "baseline":
		err = runBaseline(ctx, os.Args[2:])
	case "compare":
		err = runCompare(os.Args[2:])
	case "dropcache":
		err = runDropCache(os.Args[2:])

	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "etherperf:", err)
		os.Exit(2)
	}
	os.Exit(code)
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: etherperf real -source DATA_DIR [flags] | etherperf audit -trace FILE (-db FILE | -pg URL) [-allow-partial-trace] | etherperf fixture -scale NAME -out DIR | etherperf longtail (-out FILE | -pg URL) [-titles N] [-hide-obscure] | etherperf sizes (-db FILE | -pg URL) | etherperf syncbench (-db FILE | -pg URL) [-titles N] [-details N] | etherperf localbench -out DIR [-scales 1000,100000,1000000] [-keep] | etherperf pgcopy -db FILE -pg URL")
	fmt.Fprintln(os.Stderr, "       etherperf episodes -data DIR [-seed] [-repeat N] [-cpuprofile FILE]")
	fmt.Fprintln(os.Stderr, "       etherperf baseline-fixture -scale small|large -out DIR [-from DATA_DIR] | etherperf baseline -url URL -container NAME -out DIR [flags] | etherperf compare [-client NAME] baseline.json... | etherperf dropcache PATH...")

	os.Exit(2)
}

func runReal(ctx context.Context, args []string) (int, error) {
	f := flag.NewFlagSet("real", flag.ExitOnError)
	source := f.String("source", "", "data directory to copy (config.json, .credentials-key, ether.db)")
	out := f.String("out", "", "output directory (default a new directory under the system temp dir)")
	port := f.Int("port", 32990, "base port: Plex/console on port, Jellyfin +1, Emby +2, Silo +3")
	bin := f.String("bin", "", "prebuilt ether binary (default: build ./cmd/ether)")
	viewerCount := f.Int("viewers", 2, "active viewers to sign in as (owner first)")
	rounds := f.Int("rounds", 5, "warm rounds")
	conc := f.Int("concurrency", 8, "concurrent viewers in the concurrent phase")
	concRounds := f.Int("concurrent-rounds", 2, "rounds per concurrent viewer")
	background := f.Bool("background", true, "run a phase beside a catalogue-shaped background writer")
	backgroundSync := f.Int("background-sync", 0, "also run a phase beside a real catalogue sync of this many new titles (etherperf syncbench's list phases, from this process)")
	only := f.String("clients", "", "comma-separated client names (default all)")
	stepNames := f.String("steps", "", "comma-separated substrings of step names to replay (default all)")
	casesFile := f.String("plex-cases", "", "JSON file of named local Plex metadata/postplay paths to replay")
	allowPartialTrace := f.Bool("allow-partial-trace", false, "report available measurements with a warning if trace records are missing or damaged")
	strict := f.Bool("strict", false, "fail if a gated endpoint misses its budget or errors, the trace is incomplete, or the writer did no work")
	pgURL := f.String("pg", "", "run the copy on this empty PostgreSQL database (copied in as `ether cluster init` does); implies -background=false")
	bodies := f.Bool("bodies", false, "save the last warm response of each viewer, client and step under OUT/bodies")
	keepProviders := f.Bool("keep-providers", false, "keep the copy's Usenet, debrid and indexer settings (outbound stays blocked), so availability work runs as in production")
	readyTimeout := f.Duration("ready-timeout", defaultReadyTimeout, "maximum time to wait for Ether to be ready")
	_ = f.Parse(args)
	if *readyTimeout <= 0 {
		return 2, fmt.Errorf("-ready-timeout must be positive")
	}
	if *source == "" {
		return 2, fmt.Errorf("-source is required")
	}
	var names []string
	if *only != "" {
		names = strings.Split(*only, ",")
	}
	cs := perfharness.Only(perfharness.Clients(), names)
	selectedClients := cs
	if *stepNames != "" {
		cs = perfharness.OnlySteps(cs, strings.Split(*stepNames, ","))
	}
	if *casesFile != "" {
		b, err := os.ReadFile(*casesFile)
		if err != nil {
			return 2, err
		}
		var cases []struct {
			Name string `json:"name"`
			Path string `json:"path"`
		}
		if err := json.Unmarshal(b, &cases); err != nil {
			return 2, err
		}
		if len(cases) > 100 {
			return 2, fmt.Errorf("too many Plex cases")
		}
		valid := regexp.MustCompile(`^/(?:library/metadata/[0-9]+|hubs/metadata/[0-9]+/postplay)$`)
		// Custom cases are explicit selections and can be used on their own.
		if len(cases) > 0 {
			hasPlex := false
			for _, c := range cs {
				hasPlex = hasPlex || c.Surface == "plex"
			}
			if !hasPlex {
				for _, c := range selectedClients {
					if c.Surface == "plex" {
						c.Steps = nil
						cs = append(cs, c)
					}
				}
			}
		}
		for _, c := range cases {
			if c.Name == "" || len(c.Name) > 80 || !valid.MatchString(c.Path) {
				return 2, fmt.Errorf("invalid Plex case")
			}
			path := c.Path
			if strings.HasPrefix(path, "/library/") {
				path += "?includeExtras=1&includeRelated=1&includeOnDeck=1&includeChapters=1&includeGuids=1&includeMarkers=1&includeConcerts=1&includePreferences=1&includeReviews=1&asyncAugmentMetadata=1"
			}
			for i := range cs {
				if cs[i].Surface == "plex" {
					cs[i].Steps = append(cs[i].Steps, perfharness.Step{Name: c.Name, Class: "detail", Path: path})
				}
			}
		}
	}
	if len(cs) == 0 {
		return 2, fmt.Errorf("no replay steps selected")
	}
	dir := *out
	if dir == "" {
		var err error
		if dir, err = os.MkdirTemp("", "etherperf-"); err != nil {
			return 2, err
		}
	}
	dir = absPath(dir)
	data := filepath.Join(dir, "data")
	if fileExists(data) {
		return 2, fmt.Errorf("%s already exists; choose a fresh -out", data)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 2, err
	}
	log := func(format string, a ...any) { fmt.Fprintf(os.Stderr, "etherperf: "+format+"\n", a...) }
	server := *bin
	if server == "" {
		server = filepath.Join(dir, "ether")
		log("building ./cmd/ether")
		if err := buildServer(ctx, server); err != nil {
			return 2, fmt.Errorf("build: %w", err)
		}
	}
	log("copying %s", *source)
	if err := copyDataDir(ctx, *source, data); err != nil {
		return 2, err
	}
	if err := sanitizeConfig(filepath.Join(data, "config.json"), *port, *keepProviders); err != nil {
		return 2, fmt.Errorf("sanitize settings: %w", err)
	}
	// The measured build migrates its own copy: this tool's migrations may
	// be newer than a baseline build's, and must not reach its schema.
	log("migrating the copy with the measured build")
	migrated, err := migrateCopy(ctx, server, data, *port, dir, *readyTimeout)
	if err != nil {
		return 2, fmt.Errorf("migrate: %w", err)
	}
	viewers, err := mintCopy(ctx, data, *viewerCount)
	if err != nil {
		return 2, fmt.Errorf("credentials: %w", err)
	}
	var pgCopied time.Duration
	if *pgURL != "" {
		*background = false
		log("copying the database to PostgreSQL with the measured build")
		start := time.Now()
		if err := clusterInit(ctx, server, data, *pgURL, filepath.Join(dir, "cluster-init.log")); err != nil {
			return 2, fmt.Errorf("postgres: %w", err)
		}
		pgCopied = time.Since(start)
		log("copied in %s", pgCopied.Round(time.Millisecond))
	}
	trace := filepath.Join(dir, "trace.jsonl")
	log("starting server on 127.0.0.1:%d (outbound network blocked)", *port)
	srv, err := startServer(ctx, server, data, *port, trace, filepath.Join(dir, "server.log"), *readyTimeout)
	if err != nil {
		return 2, err
	}
	defer srv.stop()
	log("ready after %s", srv.ready.Round(time.Millisecond))
	r := perfharness.NewRunner(*port, false, viewers)
	if *bodies {
		if err := os.MkdirAll(filepath.Join(dir, "bodies"), 0o700); err != nil {
			return 2, err
		}
		r.SaveBodies(filepath.Join(dir, "bodies"))
	}
	consoleOnlyOwner := func(cs []perfharness.Client) []perfharness.Client {
		var out []perfharness.Client
		for _, c := range cs {
			if c.Surface != "console" {
				out = append(out, c)
			}
		}
		return out
	}
	meta := []string{
		fmt.Sprintf("source: %s (copied to %s)", *source, data),
		fmt.Sprintf("database: %s; the build migrated its copy in %s", databaseLabel(*pgURL, pgCopied), migrated.Round(time.Millisecond)),
		fmt.Sprintf("server ready %s after exec (cold start)", srv.ready.Round(time.Millisecond)),
		fmt.Sprintf("viewers: %s", viewerNames(viewers)),
	}
	log("cold: owner, every client once")
	r.Sequential(ctx, "cold", viewers[:1], cs)
	if len(viewers) > 1 {
		log("first: other viewers, every client once")
		r.Sequential(ctx, "first", viewers[1:], consoleOnlyOwner(cs))
	}
	log("warm: %d rounds", *rounds)
	for range *rounds {
		r.Sequential(ctx, "warm", viewers[:1], cs)
		if len(viewers) > 1 {
			r.Sequential(ctx, "warm", viewers[1:], consoleOnlyOwner(cs))
		}
	}
	log("concurrent: %d viewers × %d rounds", *conc, *concRounds)
	start := time.Now()
	r.Concurrent(ctx, "concurrent", *conc, *concRounds, consoleOnlyOwner(cs))
	meta = append(meta, fmt.Sprintf("concurrent phase: %d workers × %d rounds in %s", *conc, *concRounds, time.Since(start).Round(time.Millisecond)))
	var noWriterLoad bool
	if *background {
		log("background: warm rounds beside a catalogue writer")
		w, err := perfharness.StartBackgroundWriter(filepath.Join(data, "ether.db"))
		if err != nil {
			return 2, fmt.Errorf("background writer: %w", err)
		}
		for range 2 {
			r.Sequential(ctx, "background", viewers, consoleOnlyOwner(cs))
		}
		writer := w.Close()
		meta = append(meta, "busy-writer phase: "+writer.String())
		noWriterLoad = writer.Rows == 0
		if noWriterLoad {
			log("busy-writer phase delivered no writer load")
		}
	}
	if *backgroundSync > 0 && *pgURL == "" {
		log("sync: warm rounds beside a catalogue sync of %d titles", *backgroundSync)
		report, err := runBackgroundSync(ctx, filepath.Join(data, "ether.db"), *backgroundSync, func(ctx context.Context) {
			for ctx.Err() == nil {
				r.Sequential(ctx, "sync", viewers, consoleOnlyOwner(cs))
			}
		})
		if err != nil {
			return 2, fmt.Errorf("background sync: %w", err)
		}
		meta = append(meta, "catalogue-sync phase: "+report)
	}
	srv.stop()
	byTag, _, readErr := perfharness.ReadTrace(trace)
	if readErr != nil && !canUsePartialTrace(readErr, *allowPartialTrace) {
		return 2, fmt.Errorf("trace: %w", readErr)
	}
	results := r.Results()
	missingErr := perfharness.MissingTrace(results, byTag)
	if missingErr != nil && !*allowPartialTrace {
		return 2, missingErr
	}
	traceIssue := errors.Join(readErr, missingErr)
	if traceIssue != nil {
		log("measurement incomplete: %v", traceIssue)
		meta = append(meta, "Measurement incomplete. Trace-based totals use the available records only.", strings.ReplaceAll(traceIssue.Error(), "\n", "; "))
	}
	rows := perfharness.Summarize(results, byTag, cs)
	report, err := os.Create(filepath.Join(dir, "report.md"))
	if err != nil {
		return 2, err
	}
	if ctx.Err() != nil {
		meta = append(meta, "Incomplete replay: "+ctx.Err().Error())
	}
	failed := perfharness.WriteReport(report, "Ether performance — real data", meta, rows)
	report.Close()
	if b, err := json.MarshalIndent(r.Results(), "", " "); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "results.json"), b, 0o600)
	}
	auditFile, err := os.Create(filepath.Join(dir, "audit.md"))
	if err != nil {
		return 2, err
	}
	if traceIssue != nil {
		fmt.Fprintf(auditFile, "> Incomplete measurement. This audit uses the available trace records only.\n> %s\n\n", strings.ReplaceAll(traceIssue.Error(), "\n", "\n> "))
	}
	var auditErr error
	if *pgURL != "" {
		auditErr = perfharness.AuditPostgres(ctx, *pgURL, byTag, auditFile)
	} else {
		auditErr = perfharness.Audit(ctx, filepath.Join(data, "ether.db"), byTag, auditFile)
	}
	if auditErr != nil {
		log("audit: %v", auditErr)
	}
	auditFile.Close()
	log("report: %s", filepath.Join(dir, "report.md"))
	log("audit:  %s", filepath.Join(dir, "audit.md"))
	log("%d endpoints over budget or failing", failed)
	if *strict && (failed > 0 || ctx.Err() != nil || traceIssue != nil || noWriterLoad) {
		return 1, nil
	}
	return 0, nil
}

func runAudit(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("audit", flag.ExitOnError)
	trace := f.String("trace", "", "trace.jsonl from a run")
	db := f.String("db", "", "the run's copied ether.db")
	pg := f.String("pg", "", "audit against this PostgreSQL URL instead (EXPLAIN (GENERIC_PLAN), PostgreSQL 16+)")
	allowPartialTrace := f.Bool("allow-partial-trace", false, "audit available trace records and show any trace problems")
	_ = f.Parse(args)
	byTag, _, err := perfharness.ReadTrace(*trace)
	if err != nil {
		if !canUsePartialTrace(err, *allowPartialTrace) {
			return err
		}
		fmt.Fprintf(os.Stdout, "> Incomplete trace. This audit uses the available records only.\n> %s\n\n", strings.ReplaceAll(err.Error(), "\n", "\n> "))
	}
	if *pg != "" {
		return perfharness.AuditPostgres(ctx, *pg, byTag, os.Stdout)
	}
	return perfharness.Audit(ctx, *db, byTag, os.Stdout)
}

func canUsePartialTrace(err error, allow bool) bool {
	var incomplete *perfharness.IncompleteTraceError
	return allow && errors.As(err, &incomplete)
}

func databaseLabel(pg string, copied time.Duration) string {
	if pg == "" {
		return "SQLite"
	}
	return fmt.Sprintf("PostgreSQL (copied in %s)", copied.Round(time.Millisecond))
}

func viewerNames(vs []perfharness.Viewer) string {
	var names []string
	for _, v := range vs {
		n := v.Username
		if v.Owner {
			n += " (owner)"
		}
		if v.Restricted {
			n += " (restricted)"
		}
		names = append(names, n)
	}
	return strings.Join(names, ", ")
}
