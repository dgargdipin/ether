package app

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"iter"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

type routeSweepShard struct {
	index     int
	total     int
	partition string
	// only narrows a local, unsharded run to matching requests. It is
	// matched against "surface method pattern client variant".
	only *regexp.Regexp
}

const (
	routeSweepPGBalancedPartition = "pg-balanced-v2"
	routeSweepPGSplitPartition    = "pg-balanced-v3"
	routeSweepPGBuckets           = 12
)

func readRouteSweepShard(t *testing.T) routeSweepShard {
	t.Helper()
	raw := os.Getenv("ETHER_ROUTE_SWEEP_SHARD")
	partition := os.Getenv("ETHER_ROUTE_SWEEP_PARTITION")
	merge := os.Getenv("ETHER_ROUTE_SWEEP_MERGE") != ""
	if partition != "" {
		if (partition != routeSweepPGBalancedPartition && partition != routeSweepPGSplitPartition) || raw == "" {
			t.Fatal("ETHER_ROUTE_SWEEP_PARTITION requires a known partition and ETHER_ROUTE_SWEEP_SHARD")
		}
		// The report job has the fixture digest but does not run PostgreSQL.
		if (!merge && os.Getenv(PerfGatePGEnv) == "") || (merge && os.Getenv(routeSweepPGFixtureDigestEnv) == "") ||
			os.Getenv(routeSweepSQLiteFixtureDigestEnv) != "" {
			t.Fatal("ETHER_ROUTE_SWEEP_PARTITION requires a PostgreSQL sweep")
		}
	}
	if only := os.Getenv("ETHER_ROUTE_SWEEP_ONLY"); only != "" {
		// A narrowed run is for local investigation. Its report is not a
		// shard of the full sweep and must never be merged as one.
		if raw != "" || merge {
			t.Fatal("ETHER_ROUTE_SWEEP_ONLY cannot be combined with a sharded or merged sweep")
		}
		pattern, err := regexp.Compile(only)
		if err != nil {
			t.Fatalf("ETHER_ROUTE_SWEEP_ONLY: %v", err)
		}
		return routeSweepShard{total: 1, only: pattern}
	}
	if raw == "" {
		return routeSweepShard{total: 1}
	}
	index, total, ok := strings.Cut(raw, "/")
	i, indexErr := strconv.Atoi(index)
	n, totalErr := strconv.Atoi(total)
	if !ok || indexErr != nil || totalErr != nil || n < 1 || i < 0 || i >= n {
		t.Fatalf("ETHER_ROUTE_SWEEP_SHARD must be a zero-based index and shard count, for example 0/12")
	}
	if partition == routeSweepPGBalancedPartition && n != routeSweepPGBuckets {
		t.Fatalf("%s requires exactly %d route sweep shards", partition, routeSweepPGBuckets)
	}
	if partition == routeSweepPGSplitPartition && n != 2*routeSweepPGBuckets {
		t.Fatalf("%s requires exactly %d route sweep shards", partition, 2*routeSweepPGBuckets)
	}
	return routeSweepShard{index: i, total: n, partition: partition}
}

func routeSweepWorkerCount(t *testing.T, shard routeSweepShard) int {
	t.Helper()
	raw := os.Getenv("ETHER_ROUTE_SWEEP_WORKERS")
	if raw == "" {
		// The standalone SQLite sweep can use more cores without sharing a
		// PostgreSQL service. Both scales run alongside each other.
		if shard.total == 1 && os.Getenv(PerfGatePGEnv) == "" {
			return min(4, max(2, runtime.GOMAXPROCS(0)/2))
		}
		return 2
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 16 {
		t.Fatal("ETHER_ROUTE_SWEEP_WORKERS must be between 1 and 16 per scale")
	}
	return n
}

// Split request shapes across runners, keeping cold and warm on the same
// worker and the same shape on the same shard at both scales.
func (shard routeSweepShard) includes(key perfharness.SweepKey) bool {
	if shard.only != nil {
		return shard.only.MatchString(strings.Join([]string{key.Surface, key.Method, key.Pattern, key.Client, key.Variant}, " "))
	}
	if shard.total == 1 {
		return true
	}
	pattern := perfharness.RedactSweepReportText(key.Pattern)
	hash := fnv.New64a()
	fmt.Fprintln(hash, key.Surface, key.Method, pattern, key.Client, key.Variant)
	value := hash.Sum64()
	buckets := shard.total
	if shard.partition == routeSweepPGSplitPartition {
		buckets = routeSweepPGBuckets
	}
	owner := int(value % uint64(buckets))
	// Hosted PG buckets 10 and 11 timed out after 27 and 24 small-scale
	// database recreations. Redistribute groups of commands that caused
	// those resets to buckets with measured replay headroom. Bucket 4 had
	// the shortest completed replay and takes the largest share.
	if shard.partition != "" && key.Method != http.MethodGet && key.Method != http.MethodHead {
		switch {
		case owner == 10 && key.Surface == "emby" && strings.HasPrefix(pattern, "/emby/Users/"):
			owner = 0
		case owner == 10 && key.Surface == "jellyfin" && strings.HasPrefix(key.Client, "Capture "):
			owner = 1
		case owner == 10 && (key.Surface == "emby" || key.Surface == "jellyfin"):
			owner = 4
		case owner == 11 && key.Surface == "emby":
			owner = 4
		case owner == 11 && key.Surface == "vela":
			owner = 8
		}
	}
	// Keep each request in one half of its previous bucket, including both
	// phases and scales. The next bit of the bucket quotient splits that work.
	if shard.partition == routeSweepPGSplitPartition && value/uint64(buckets)%2 != 0 {
		owner += buckets
	}
	return owner == shard.index
}

type routeSweepShardRow struct {
	Key    perfharness.SweepKey
	Sample perfharness.SweepSample
}

type routeSweepShardReport struct {
	Index, Total  int
	Partition     string `json:",omitempty"`
	FixtureDigest string
	PlannedKeys   [2]string
	Small, Large  []routeSweepShardRow
}

func routeSweepKeyDigest(keys iter.Seq[perfharness.SweepKey]) string {
	var rows []string
	for key := range keys {
		rows = append(rows, fmt.Sprintf("%q %q %q %q %q %q\n", key.Surface, key.Method,
			perfharness.RedactSweepReportText(key.Pattern), key.Client, key.Variant, key.Phase))
	}
	slices.Sort(rows)
	hash := sha256.New()
	for _, row := range rows {
		hash.Write([]byte(row))
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

func routeSweepFixtureDigest() string {
	if digest := os.Getenv(routeSweepSQLiteFixtureDigestEnv); digest != "" {
		return digest
	}
	return os.Getenv(routeSweepPGFixtureDigestEnv)
}

func writeRouteSweepShard(t *testing.T, path string, shard routeSweepShard, small, large perfharness.SweepResults, planned [2]string) {
	t.Helper()
	entries := func(results perfharness.SweepResults) []routeSweepShardRow {
		rows := make([]routeSweepShardRow, 0, len(results))
		for key, sample := range results {
			key.Pattern = perfharness.RedactSweepReportText(key.Pattern)
			sample.Shape = perfharness.RedactSweepReportText(sample.Shape)
			sample.Issue = perfharness.RedactSweepReportText(strings.Join(strings.Fields(sample.Issue), " "))
			sample.WarmRepeatIssue = perfharness.RedactSweepReportText(strings.Join(strings.Fields(sample.WarmRepeatIssue), " "))
			// The comparison only needs to know whether a trace was recorded.
			if sample.Trace.Tag != "" {
				sample.Trace.Tag = "measured"
			}
			sample.Trace.Registration = ""
			rows = append(rows, routeSweepShardRow{Key: key, Sample: sample})
		}
		slices.SortFunc(rows, func(a, b routeSweepShardRow) int {
			return cmp.Or(
				cmp.Compare(a.Key.Surface, b.Key.Surface),
				cmp.Compare(a.Key.Method, b.Key.Method),
				cmp.Compare(a.Key.Pattern, b.Key.Pattern),
				cmp.Compare(a.Key.Client, b.Key.Client),
				cmp.Compare(a.Key.Variant, b.Key.Variant),
				cmp.Compare(a.Key.Phase, b.Key.Phase),
			)
		})
		return rows
	}
	report := routeSweepShardReport{
		Index: shard.index, Total: shard.total,
		Partition:     shard.partition,
		FixtureDigest: routeSweepFixtureDigest(),
		PlannedKeys:   planned,
		Small:         entries(small), Large: entries(large),
	}
	data, err := json.Marshal(report)
	if err == nil {
		err = finishRouteSweepReport(path+".json", data)
	}
	if err != nil {
		t.Errorf("writing route sweep shard %d: %v", shard.index, err)
	}
}

func mergeRouteSweepShards(t *testing.T, dir string, shard routeSweepShard) (perfharness.SweepResults, perfharness.SweepResults) {
	t.Helper()
	path := os.Getenv("ETHER_ROUTE_SWEEP_REPORT")
	if path == "" {
		t.Fatal("ETHER_ROUTE_SWEEP_REPORT is required when merging route sweep shards")
	}
	expectedDigest := routeSweepFixtureDigest()
	small, large := perfharness.SweepResults{}, perfharness.SweepResults{}
	var planned [2]string
	for index := range shard.total {
		shard.index = index
		file := filepath.Join(dir, fmt.Sprintf("shard-%d", index), filepath.Base(path)+".json")
		data, err := os.ReadFile(file)
		var report routeSweepShardReport
		if err == nil {
			err = json.Unmarshal(data, &report)
		}
		if err != nil {
			t.Errorf("missing or invalid route sweep shard %d: %v", index, err)
			continue
		}
		if report.Index != index || report.Total != shard.total {
			t.Errorf("route sweep shard %d has the wrong index or shard count", index)
			continue
		}
		if report.Partition != shard.partition {
			t.Errorf("route sweep shard %d has the wrong partition: got %q, expected %q", index, report.Partition, shard.partition)
			continue
		}
		if report.FixtureDigest != expectedDigest {
			t.Errorf("route sweep shard %d fixture digest mismatch: got %q, expected %q", index, report.FixtureDigest, expectedDigest)
			continue
		}
		if shard.partition == routeSweepPGSplitPartition {
			if report.PlannedKeys[0] == "" || report.PlannedKeys[1] == "" {
				t.Errorf("route sweep shard %d is missing full-plan digests", index)
				continue
			}
			if planned == [2]string{} {
				planned = report.PlannedKeys
			}
			if report.PlannedKeys != planned {
				t.Errorf("route sweep shard %d has a different request plan", index)
				continue
			}
		}
		for _, scale := range []struct {
			name string
			rows []routeSweepShardRow
			dst  perfharness.SweepResults
		}{
			{"small", report.Small, small},
			{"large", report.Large, large},
		} {
			if len(scale.rows) == 0 {
				t.Errorf("route sweep shard %d has no %s rows", index, scale.name)
			}
			for _, row := range scale.rows {
				if !shard.includes(row.Key) {
					t.Errorf("route sweep shard %d has a %s row assigned to another shard", index, scale.name)
					continue
				}
				if _, exists := scale.dst[row.Key]; exists {
					t.Errorf("route sweep shard %d repeats a %s row", index, scale.name)
					continue
				}
				scale.dst[row.Key] = row.Sample
			}
		}
	}
	if shard.partition == routeSweepPGSplitPartition {
		got := [2]string{routeSweepKeyDigest(maps.Keys(small)), routeSweepKeyDigest(maps.Keys(large))}
		if got != planned {
			t.Errorf("merged PostgreSQL route samples do not match the unpartitioned plan: got %v, want %v", got, planned)
		} else {
			t.Logf("PostgreSQL route sweep covers the unpartitioned plan: small %d (%s), large %d (%s)", len(small), got[0], len(large), got[1])
		}
	}
	return small, large
}

func TestRouteSweepPartitionOwnershipAndSnapshots(t *testing.T) {
	key := func(surface, method, pattern, client, variant string) perfharness.SweepKey {
		return perfharness.SweepKey{
			MatrixRouteKey: perfharness.MatrixRouteKey{Surface: surface, Method: method, Pattern: pattern},
			Client:         client, Variant: variant,
		}
	}
	variantForBody := func(body string) string {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(body+"\n\n")))
	}
	commands := []struct {
		key              perfharness.SweepKey
		savedOwner       int
		owner10, owner11 int
	}{
		{key("emby", http.MethodPost, "/emby/Users/{userId}/Configuration", "emby-sdk",
			variantForBody(`{"SubtitleMode":"Always","SubtitleLanguagePreference":"en"}`)), 10, 0, 4},
		{key("jellyfin", http.MethodPost, "/jellyfin/Users/{userId}/PlayedItems/{movieId}", "Capture swiftfin", ""), -1, 1, 11},
		{key("jellyfin", http.MethodPost, "/jellyfin/Users/{userId}/PlayedItems/{movieId}", "infuse-jellyfin", ""), 10, 4, 11},
		{key("emby", http.MethodDelete, "/emby/Auth/Keys/{mbScratchKey}", "emby-sdk", ""), 10, 4, 4},
		{key("emby", http.MethodDelete, "/emby/Playlists/{matrixPlaylist}", "emby-sdk", ""), 11, 4, 4},
		{key("vela", http.MethodPut, "/vela/v0/surfaces/matrixsports.scorebug/setting", "vela",
			variantForBody(`{"enabled":true}`)), 11, 10, 8},
		{key("jellyfin", http.MethodPost, "/jellyfin/Sessions/Capabilities?PlayableMediaTypes=Video&SupportsMediaControl=true", "infuse-jellyfin", ""), 11, 4, 11},
	}
	restricted := key("vela", http.MethodHead, "/vela/v0/bootstrap", "vela restricted", "")
	credential := key("plex", http.MethodGet, "/hubs?X-Plex-Token=example-fixture-token", "plex-appletv restricted", "fixture-variant")
	requests := []perfharness.SweepKey{restricted, credential}
	for n := range 128 {
		variant := restricted
		variant.Variant = strconv.Itoa(n)
		requests = append(requests, variant)
	}
	// Populate every legacy bucket, including the original residents of the
	// receiving shards and variants of each command outside its old bucket.
	for _, command := range commands {
		requests = append(requests, command.key)
		for n := range 128 {
			variant := command.key
			variant.Variant = strconv.Itoa(n)
			requests = append(requests, variant)
		}
	}
	for _, partition := range []string{"", routeSweepPGBalancedPartition, routeSweepPGSplitPartition} {
		name := "legacy SQLite"
		if partition != "" {
			name = partition
		}
		t.Run(name, func(t *testing.T) {
			total := routeSweepPGBuckets
			if partition == routeSweepPGSplitPartition {
				total *= 2
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "routes.md")
			t.Setenv("ETHER_ROUTE_SWEEP_REPORT", path)
			t.Setenv("ETHER_ROUTE_SWEEP_ONLY", "")
			t.Setenv("ETHER_ROUTE_SWEEP_MERGE", "")
			t.Setenv("ETHER_ROUTE_SWEEP_PARTITION", partition)
			t.Setenv(PerfGatePGEnv, "")
			t.Setenv(routeSweepPGFixtureDigestEnv, "")
			t.Setenv(routeSweepSQLiteFixtureDigestEnv, "fixture")
			if partition != "" {
				t.Setenv(PerfGatePGEnv, "fixture")
				t.Setenv(routeSweepPGFixtureDigestEnv, "fixture")
				t.Setenv(routeSweepSQLiteFixtureDigestEnv, "")
			}
			shards := make([]routeSweepShard, total)
			small, large := make([]perfharness.SweepResults, total), make([]perfharness.SweepResults, total)
			for index := range total {
				t.Setenv("ETHER_ROUTE_SWEEP_SHARD", fmt.Sprintf("%d/%d", index, total))
				shards[index] = readRouteSweepShard(t)
				small[index], large[index] = perfharness.SweepResults{}, perfharness.SweepResults{}
			}
			expected := make(map[perfharness.SweepKey]struct{})
			for _, request := range requests {
				legacy := slices.IndexFunc(shards[:routeSweepPGBuckets], func(shard routeSweepShard) bool {
					shard.partition = ""
					shard.total = routeSweepPGBuckets
					return shard.includes(request)
				})
				want := legacy
				for _, command := range commands {
					if request.MatrixRouteKey != command.key.MatrixRouteKey || request.Client != command.key.Client {
						continue
					}
					if command.savedOwner >= 0 && request == command.key && legacy != command.savedOwner {
						t.Fatalf("saved request %v had legacy shard %d, want %d", request, legacy, command.savedOwner)
					}
					if partition != "" {
						switch legacy {
						case 10:
							want = command.owner10
						case 11:
							want = command.owner11
						}
					}
					break
				}
				if partition == routeSweepPGSplitPartition {
					child := slices.IndexFunc(shards, func(shard routeSweepShard) bool { return shard.includes(request) })
					if child < 0 || child%routeSweepPGBuckets != want {
						t.Fatalf("request %v moved from prior bucket %d to shard %d", request, want, child)
					}
					want = child
				}
				phases := []string{"cold"}
				if request.Method == http.MethodGet || request.Method == http.MethodHead {
					phases = append(phases, "warm")
				}
				for _, phase := range phases {
					request.Phase = phase
					stored := request
					stored.Pattern = perfharness.RedactSweepReportText(stored.Pattern)
					for index, shard := range shards {
						if shard.includes(request) != (index == want) || shard.includes(stored) != (index == want) {
							t.Fatalf("request %v must belong only to shard %d, before and after redaction", request, want)
						}
					}
					small[want][request] = perfharness.SweepSample{Status: http.StatusOK}
					large[want][request] = perfharness.SweepSample{Status: http.StatusAccepted}
					expected[stored] = struct{}{}
				}
			}
			digest := routeSweepKeyDigest(maps.Keys(expected))
			for index, shard := range shards {
				part := filepath.Join(dir, fmt.Sprintf("shard-%d", index), filepath.Base(path))
				if err := os.Mkdir(filepath.Dir(part), 0o700); err != nil {
					t.Fatal(err)
				}
				writeRouteSweepShard(t, part, shard, small[index], large[index], [2]string{digest, digest})
			}
			t.Setenv(PerfGatePGEnv, "")
			t.Setenv("ETHER_ROUTE_SWEEP_MERGE", dir)
			t.Setenv("ETHER_ROUTE_SWEEP_SHARD", fmt.Sprintf("0/%d", total))
			mergedSmall, mergedLarge := mergeRouteSweepShards(t, dir, readRouteSweepShard(t))
			if len(mergedSmall) != len(expected) || len(mergedLarge) != len(expected) {
				t.Fatalf("merged %d small and %d large rows, want %d of each", len(mergedSmall), len(mergedLarge), len(expected))
			}
			for stored := range expected {
				if mergedSmall[stored].Status != http.StatusOK || mergedLarge[stored].Status != http.StatusAccepted {
					t.Errorf("merged snapshot lost a scale for %v", stored)
				}
			}
		})
	}
}

func TestRouteSweepHTTPFailureEvidenceSurvivesShardMerge(t *testing.T) {
	dir := t.TempDir()
	report := filepath.Join(dir, "routes.md")
	t.Setenv("ETHER_ROUTE_SWEEP_REPORT", report)
	shardPath := filepath.Join(dir, "shard-0", filepath.Base(report))
	if err := os.Mkdir(filepath.Dir(shardPath), 0o700); err != nil {
		t.Fatal(err)
	}
	const private = "private_response_value"
	key := perfharness.SweepKey{MatrixRouteKey: perfharness.MatrixRouteKey{
		Surface: "plex", Method: "GET", Pattern: "/hubs/sections/{movieSection}",
	}, Phase: "cold", Client: "plex-web restricted"}
	statement, _ := store.FingerprintStatement("SELECT id FROM catalog_titles WHERE title='"+private+"'", store.Postgres)
	small := perfharness.SweepSample{Shape: "/hubs/sections/movies", Status: http.StatusOK, OutputRows: 1,
		Trace: perfharness.TraceRecord{Tag: "request", Status: http.StatusOK, Queries: 1, DBTime: time.Second},
		Work: perfharness.SweepWork{ReadSteps: 1, Statements: map[string]perfharness.SweepStatementWork{
			statement: {Count: 1, ReadSteps: 1},
		}},
	}
	small.Trace.SetSweepFailureTiming(private, "section_hubs_response", nil)
	large := small
	large.Status = http.StatusServiceUnavailable
	large.Trace.Status = http.StatusServiceUnavailable
	large.Issue = "request failed (HTTP 503)"
	large.Trace.SetSweepFailureTiming(private, private, map[string]time.Duration{private: time.Second})
	masked, err := json.Marshal(large.Trace)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(masked), private) {
		t.Fatal("trace exported an unrecognized reason or phase")
	}
	large.Trace.SetSweepFailureTiming("handler_unavailable", "section_hubs_recently_added", map[string]time.Duration{
		"section_hubs_scope": time.Millisecond, "section_hubs_recently_added": 2 * time.Second, private: time.Second,
	})
	writeRouteSweepShard(t, shardPath, routeSweepShard{total: 1}, perfharness.SweepResults{key: small}, perfharness.SweepResults{key: large}, [2]string{})
	shard, err := os.ReadFile(shardPath + ".json")
	if err != nil {
		t.Fatal(err)
	}
	mergedSmall, mergedLarge := mergeRouteSweepShards(t, dir, routeSweepShard{total: 1})
	var markdown strings.Builder
	failures := perfharness.CompareRouteSweep(&markdown, mergedSmall, mergedLarge)
	if len(failures) != 1 || !slices.Equal(failures[0].Verdicts, []string{"large: request failed (HTTP 503)"}) {
		t.Fatalf("want only the large HTTP failure, got %+v", failures)
	}
	data, err := json.Marshal(failures[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, artifact := range []string{string(shard), string(data), markdown.String()} {
		for _, value := range []string{"handler_unavailable", "section_hubs_recently_added", "section_hubs_scope", statement} {
			if !strings.Contains(artifact, value) {
				t.Errorf("artifact lost %q", value)
			}
		}
		if strings.Contains(artifact, private) || strings.Contains(artifact, "section_hubs_response") {
			t.Error("artifact published private input or timing from the successful side")
		}
	}
	for _, evidence := range []string{`"large_failure":{"status":503`, `"cataloguePhases"`, `"count":{"small":1,"large":1}`} {
		if !strings.Contains(string(data), evidence) {
			t.Errorf("failure JSON lost %s", evidence)
		}
	}
	if !strings.Contains(markdown.String(), "large HTTP 503") {
		t.Error("merged report omitted the failing side")
	}
}
