// Command plexbench simulates one or more concurrent Plex Direct Play clients
// against a live Ether server over HTTP, measuring decision latency, TTFB,
// MKV head/tail read latency, sustained throughput, stalls, and HTTP errors.
//
// Example:
//
//	go run ./tools/plexbench \
//	  -url https://ether.int.sprooty.com \
//	  -token-file /path/to/plex.token \
//	  -section Radarr \
//	  -concurrency 3 -ramp-step 1 -ramp-interval 5s -duration 15s \
//	  -output plexbench-report.json
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/braedonsaunders/ether/internal/textclip"
)

type benchConfig struct {
	BaseURL        string
	Token          string
	Section        string
	RatingKeys     []string
	DiscoverLimit  int
	Mode           string // "auto", "directplay", or "hls"
	MaxBitrateKbps int
	Concurrency    int
	RampStep       int
	RampInterval   time.Duration
	Duration       time.Duration
	ChunkBytes     int64
	HeadBytes      int64
	Timeout        time.Duration
	Pace           bool
	Seeks          []seekOp
	SeekEvery      time.Duration
	SLO            sloConfig
	Baseline       string
	Output         string
}

type streamReport struct {
	StreamIndex     int         `json:"streamIndex"`
	SessionID       string      `json:"sessionId"`
	Mode            string      `json:"mode"`
	RatingKey       string      `json:"ratingKey"`
	Title           string      `json:"title"`
	Resolution      string      `json:"resolution,omitempty"`
	Container       string      `json:"container,omitempty"`
	FileSizeBytes   int64       `json:"fileSizeBytes,omitempty"`
	DurationMS      int64       `json:"durationMs,omitempty"`
	BitrateKbps     int         `json:"bitrateKbps,omitempty"`
	StartedAt       time.Time   `json:"startedAt"`
	DecisionMS      float64     `json:"decisionMs"`
	ManifestMS      float64     `json:"manifestMs,omitempty"`
	TTFBMS          float64     `json:"ttfbMs"`
	HeadMS          float64     `json:"headMs,omitempty"`
	TailMS          float64     `json:"tailMs,omitempty"`
	ChunksOK        int         `json:"chunksOk"`
	BytesRead       int64       `json:"bytesRead"`
	AvgMbps         float64     `json:"avgMbps"`
	ChunkP50MS      float64     `json:"chunkP50Ms"`
	ChunkP95MS      float64     `json:"chunkP95Ms"`
	ChunkMaxMS      float64     `json:"chunkMaxMs"`
	SeeksOK         int         `json:"seeksOk,omitempty"`
	SeekTTFBP50MS   *float64    `json:"seekTtfbP50Ms,omitempty"`
	SeekTTFBP95MS   *float64    `json:"seekTtfbP95Ms,omitempty"`
	SeekTTFBMaxMS   *float64    `json:"seekTtfbMaxMs,omitempty"`
	SeekTTFBsMS     []float64   `json:"seekTtfbsMs,omitempty"`
	SeekP50MS       *float64    `json:"seekP50Ms,omitempty"`
	SeekP95MS       *float64    `json:"seekP95Ms,omitempty"`
	SeekMaxMS       *float64    `json:"seekMaxMs,omitempty"`
	SeekLatenciesMS []float64   `json:"seekLatenciesMs,omitempty"`
	Stalls          int         `json:"stalls"`
	StallMS         float64     `json:"stallMs"`
	StatusCounts    map[int]int `json:"statusCounts,omitempty"`
	Error           string      `json:"error,omitempty"`
	Passed          bool        `json:"passed"`
}

type summaryReport struct {
	Target          string         `json:"target"`
	Mode            string         `json:"mode"`
	StartedAt       time.Time      `json:"startedAt"`
	FinishedAt      time.Time      `json:"finishedAt"`
	Concurrency     int            `json:"concurrency"`
	RampStep        int            `json:"rampStep"`
	RampIntervalMS  int64          `json:"rampIntervalMs"`
	StreamDurationS float64        `json:"streamDurationSec"`
	PassedStreams   int            `json:"passedStreams"`
	FailedStreams   int            `json:"failedStreams"`
	DecisionP50MS   float64        `json:"decisionP50Ms"`
	DecisionP95MS   float64        `json:"decisionP95Ms"`
	TTFBP50MS       float64        `json:"ttfbP50Ms"`
	TTFBP95MS       float64        `json:"ttfbP95Ms"`
	TotalSeeks      int            `json:"totalSeeks,omitempty"`
	SeekTTFBP50MS   *float64       `json:"seekTtfbP50Ms,omitempty"`
	SeekTTFBP95MS   *float64       `json:"seekTtfbP95Ms,omitempty"`
	SeekP50MS       *float64       `json:"seekP50Ms,omitempty"`
	SeekP95MS       *float64       `json:"seekP95Ms,omitempty"`
	TotalBytesRead  int64          `json:"totalBytesRead"`
	AggregateMbps   float64        `json:"aggregateMbps"`
	TotalStalls     int            `json:"totalStalls"`
	SLOViolations   []sloViolation `json:"sloViolations,omitempty"`
	BaselineDiff    *baselineDiff  `json:"baselineDiff,omitempty"`
	Streams         []streamReport `json:"streams"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "plexbench:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		cfg        benchConfig
		tokenFile  string
		ratingKeys string
		seeksSpec  string
	)
	flag.StringVar(&cfg.BaseURL, "url", "", "Ether base URL (e.g. https://ether.int.sprooty.com)")
	flag.StringVar(&tokenFile, "token-file", "", "path to file containing Plex X-Plex-Token (or use PLEX_TOKEN env)")
	flag.StringVar(&cfg.Section, "section", "", "Plex library section title or key to sample titles from (default first video section)")
	flag.StringVar(&ratingKeys, "rating-keys", "", "comma-separated Plex ratingKeys to stream (overrides section discovery)")
	flag.IntVar(&cfg.DiscoverLimit, "discover-limit", 20, "maximum number of movie entries examined during section discovery")
	flag.StringVar(&cfg.Mode, "mode", "auto", "playback mode: auto (directplay with HLS fallback), directplay, or hls")
	flag.IntVar(&cfg.MaxBitrateKbps, "max-bitrate", 0, "optional maxVideoBitrate in kbps for HLS transcode mode")
	flag.IntVar(&cfg.Concurrency, "concurrency", 1, "total parallel streams to run")
	flag.IntVar(&cfg.RampStep, "ramp-step", 1, "number of streams to start per ramp interval")
	flag.DurationVar(&cfg.RampInterval, "ramp-interval", 3*time.Second, "delay between ramp steps")
	flag.DurationVar(&cfg.Duration, "duration", 15*time.Second, "playback duration per stream")
	flag.Int64Var(&cfg.ChunkBytes, "chunk-bytes", 2<<20, "byte size per sequential HTTP Range read")
	flag.Int64Var(&cfg.HeadBytes, "head-bytes", 512<<10, "byte size for initial head and tail MKV range reads")
	flag.DurationVar(&cfg.Timeout, "timeout", 30*time.Second, "per-HTTP-request timeout")
	flag.BoolVar(&cfg.Pace, "pace", true, "pace range reads at the media's declared bitrate")
	flag.StringVar(&seeksSpec, "seeks", "", "comma-separated seek/skip/rewind ops (e.g. '+5m,+10m,-3m,1800s')")
	flag.DurationVar(&cfg.SeekEvery, "seek-every", 4*time.Second, "playback interval between scripted seek operations")
	flag.Float64Var(&cfg.SLO.MaxDecisionP95MS, "max-decision-p95-ms", 0, "SLO: fail if decision p95 exceeds this ms (0 disables)")
	flag.Float64Var(&cfg.SLO.MaxTTFBP95MS, "max-ttfb-p95-ms", 0, "SLO: fail if TTFB p95 exceeds this ms (0 disables)")
	flag.Float64Var(&cfg.SLO.MaxSeekTTFBP95MS, "max-seek-ttfb-p95-ms", 0, "SLO: fail if seek first-body-byte p95 exceeds this ms (0 disables)")
	flag.Float64Var(&cfg.SLO.MaxSeekP95MS, "max-seek-p95-ms", 0, "SLO: fail if seek full-chunk p95 exceeds this ms (0 disables)")
	flag.IntVar(&cfg.SLO.MaxStalls, "max-stalls", -1, "SLO: fail if total stalls exceeds this count (<0 disables)")
	flag.Float64Var(&cfg.SLO.MinAggregateMbps, "min-aggregate-mbps", 0, "SLO: fail if aggregate Mbps is below this value (0 disables)")
	flag.StringVar(&cfg.Baseline, "baseline", "", "optional path to previous report.json for baseline diffing")
	flag.StringVar(&cfg.Output, "output", "", "optional path to write JSON report")
	flag.Parse()

	cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	if cfg.Mode == "" {
		cfg.Mode = "auto"
	}
	if cfg.Mode != "auto" && cfg.Mode != "directplay" && cfg.Mode != "hls" {
		return fmt.Errorf("invalid -mode %q (want auto, directplay, or hls)", cfg.Mode)
	}
	seeks, err := parseSeekOps(seeksSpec)
	if err != nil {
		return err
	}
	cfg.Seeks = seeks
	if cfg.SeekEvery <= 0 {
		cfg.SeekEvery = 4 * time.Second
	}

	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		return errors.New("-url is required")
	}
	if tokenFile != "" {
		b, err := os.ReadFile(tokenFile)
		if err != nil {
			return fmt.Errorf("read token file: %w", err)
		}
		cfg.Token = strings.TrimSpace(string(b))
	} else {
		cfg.Token = strings.TrimSpace(os.Getenv("PLEX_TOKEN"))
	}
	if cfg.Token == "" {
		return errors.New("supply -token-file or PLEX_TOKEN")
	}
	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	if cfg.RampStep < 1 {
		cfg.RampStep = 1
	}
	if cfg.ChunkBytes < 64<<10 {
		cfg.ChunkBytes = 64 << 10
	}
	if cfg.HeadBytes < 64<<10 {
		cfg.HeadBytes = 64 << 10
	}
	if ratingKeys != "" {
		for _, k := range strings.Split(ratingKeys, ",") {
			if k = strings.TrimSpace(k); k != "" {
				cfg.RatingKeys = append(cfg.RatingKeys, k)
			}
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	httpClient := &http.Client{
		CheckRedirect: originScopedRedirect(cfg.BaseURL),
		Transport: &http.Transport{
			MaxIdleConns:        cfg.Concurrency * 4,
			MaxIdleConnsPerHost: cfg.Concurrency * 4,
			IdleConnTimeout:     60 * time.Second,
		},
	}

	report, err := executeBench(ctx, httpClient, cfg)
	if err != nil {
		return err
	}
	if cfg.Baseline != "" {
		diff, berr := computeBaselineDiff(cfg.Baseline, report)
		if berr != nil {
			return berr
		}
		report.BaselineDiff = diff
	}
	report.SLOViolations = evaluateSLOs(report, cfg.SLO)

	printTable(os.Stdout, report)
	printSLOsAndDiff(os.Stdout, report)
	if cfg.Output != "" {
		b, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal report: %w", err)
		}
		if err := os.WriteFile(cfg.Output, b, 0o600); err != nil {
			return fmt.Errorf("write report: %w", err)
		}
		fmt.Fprintf(os.Stderr, "Wrote JSON report to %s\n", cfg.Output)
	}
	if report.FailedStreams > 0 {
		return fmt.Errorf("%d of %d streams failed", report.FailedStreams, len(report.Streams))
	}
	if len(report.SLOViolations) > 0 {
		return fmt.Errorf("%d SLO violation(s)", len(report.SLOViolations))
	}
	return nil
}

func executeBench(ctx context.Context, client *http.Client, cfg benchConfig) (summaryReport, error) {
	keys := cfg.RatingKeys
	if len(keys) == 0 {
		discovered, err := discoverPlayableKeys(ctx, client, cfg)
		if err != nil {
			return summaryReport{}, fmt.Errorf("discover titles: %w", err)
		}
		if len(discovered) == 0 {
			return summaryReport{}, errors.New("no playable titles found in target Plex section")
		}
		keys = discovered
	}

	started := time.Now().UTC()
	results := make([]streamReport, cfg.Concurrency)
	var wg sync.WaitGroup

	for i := 0; i < cfg.Concurrency; i++ {
		if i > 0 && i%cfg.RampStep == 0 && cfg.RampInterval > 0 {
			select {
			case <-ctx.Done():
				break
			case <-time.After(cfg.RampInterval):
			}
		}
		if ctx.Err() != nil {
			break
		}
		idx := i
		key := keys[idx%len(keys)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[idx] = runStream(ctx, client, cfg, idx, key)
		}()
	}
	wg.Wait()
	finished := time.Now().UTC()

	return aggregateSummary(cfg, started, finished, results), nil
}

func discoverPlayableKeys(ctx context.Context, client *http.Client, cfg benchConfig) ([]string, error) {
	var secResp struct {
		MediaContainer struct {
			Directory []struct {
				Key   string `json:"key"`
				Title string `json:"title"`
				Type  string `json:"type"`
			} `json:"Directory"`
		} `json:"MediaContainer"`
	}
	if err := plexJSON(ctx, client, cfg, "plexbench-discover", "/library/sections", &secResp); err != nil {
		return nil, err
	}
	var chosenKey, chosenType string
	for _, d := range secResp.MediaContainer.Directory {
		if cfg.Section != "" {
			if strings.EqualFold(d.Title, cfg.Section) || d.Key == cfg.Section {
				chosenKey, chosenType = d.Key, d.Type
				break
			}
		} else if d.Type == "movie" {
			chosenKey, chosenType = d.Key, d.Type
			break
		}
	}
	if chosenKey == "" {
		if cfg.Section == "" {
			return nil, errors.New("no movie section found; supply playable items with -rating-keys")
		}
		return nil, fmt.Errorf("section %q not found", cfg.Section)
	}
	if chosenType != "movie" {
		return nil, fmt.Errorf("section %q requires explicit -rating-keys", cfg.Section)
	}

	limit := cfg.DiscoverLimit
	if limit <= 0 {
		limit = defaultDiscoverLimit
	}
	type metaPage struct {
		MediaContainer struct {
			TotalSize int `json:"totalSize"`
			Metadata  []struct {
				RatingKey string `json:"ratingKey"`
				Type      string `json:"type"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	// page fetches one bounded page of a listing; Plex honours the
	// X-Plex-Container-Start/Size query parameters.
	page := func(path string, start, size int) (metaPage, error) {
		var p metaPage
		q := url.Values{
			"X-Plex-Container-Start": {strconv.Itoa(start)},
			"X-Plex-Container-Size":  {strconv.Itoa(size)},
		}
		err := plexJSON(ctx, client, cfg, "plexbench-discover", path+"?"+q.Encode(), &p)
		return p, err
	}
	var keys []string
	for start := 0; start < limit; {
		want := min(discoverPageSize, limit-start)
		p, err := page("/library/sections/"+chosenKey+"/all", start, want)
		if err != nil {
			return nil, err
		}
		items := p.MediaContainer.Metadata
		if len(items) == 0 {
			break
		}
		for _, m := range items[:min(len(items), want)] {
			if m.Type == "movie" && m.RatingKey != "" {
				keys = append(keys, m.RatingKey)
			}
		}
		start += len(items)
		if len(items) < want {
			break // short page: end of listing
		}
		if total := p.MediaContainer.TotalSize; total > 0 && start >= total {
			break
		}
	}
	return keys, nil
}

const (
	defaultDiscoverLimit = 20
	discoverPageSize     = 50
)

type decisionResponse struct {
	MediaContainer struct {
		GeneralDecisionCode    int    `json:"generalDecisionCode"`
		GeneralDecisionText    string `json:"generalDecisionText"`
		DirectPlayDecisionText string `json:"directPlayDecisionText"`
		Metadata               []struct {
			Title    string `json:"title"`
			Duration int64  `json:"duration"`
			Media    []struct {
				VideoResolution string `json:"videoResolution"`
				Container       string `json:"container"`
				Bitrate         int    `json:"bitrate"`
				Part            []struct {
					Key  string `json:"key"`
					Size int64  `json:"size"`
				} `json:"Part"`
			} `json:"Media"`
		} `json:"Metadata"`
	} `json:"MediaContainer"`
}

func runStream(ctx context.Context, client *http.Client, cfg benchConfig, index int, ratingKey string) streamReport {
	mode := cfg.Mode
	if mode == "" {
		mode = "auto"
	}
	if mode == "hls" {
		return runHLSStream(ctx, client, cfg, index, ratingKey, nil)
	}
	return runDirectPlayStream(ctx, client, cfg, index, ratingKey)
}

func runDirectPlayStream(ctx context.Context, client *http.Client, cfg benchConfig, index int, ratingKey string) streamReport {
	sessID := fmt.Sprintf("plexbench-%d-%s", index+1, randHex(6))
	rep := streamReport{
		StreamIndex:  index + 1,
		SessionID:    sessID,
		Mode:         "directplay",
		RatingKey:    ratingKey,
		StartedAt:    time.Now().UTC(),
		StatusCounts: map[int]int{},
	}

	q := url.Values{
		"path":         {"/library/metadata/" + ratingKey},
		"session":      {sessID},
		"protocol":     {"http"},
		"directPlay":   {"1"},
		"directStream": {"1"},
		"mediaIndex":   {"0"},
		"partIndex":    {"0"},
		"offset":       {"0"},
	}
	decStart := time.Now()
	var dec decisionResponse
	decStatus, err := plexJSONStatus(ctx, client, cfg, sessID, "/video/:/transcode/universal/decision?"+q.Encode(), &dec)
	rep.DecisionMS = ms(time.Since(decStart))
	if decStatus > 0 {
		rep.StatusCounts[decStatus]++
	}
	if err != nil {
		rep.Error = fmt.Sprintf("decision: %v", err)
		return rep
	}
	if len(dec.MediaContainer.Metadata) > 0 && dec.MediaContainer.Metadata[0].Title != "" {
		rep.Title = dec.MediaContainer.Metadata[0].Title
	}
	if len(dec.MediaContainer.Metadata) == 0 || len(dec.MediaContainer.Metadata[0].Media) == 0 || len(dec.MediaContainer.Metadata[0].Media[0].Part) == 0 {
		reason := strings.TrimSpace(dec.MediaContainer.GeneralDecisionText)
		if reason == "" {
			reason = strings.TrimSpace(dec.MediaContainer.DirectPlayDecisionText)
		}
		if reason != "" {
			rep.Error = fmt.Sprintf("decision rejected (code %d): %s", dec.MediaContainer.GeneralDecisionCode, reason)
		} else {
			rep.Error = "decision returned no playable media part"
		}
		return rep
	}

	meta := dec.MediaContainer.Metadata[0]
	media := meta.Media[0]
	part := media.Part[0]
	rep.Title = meta.Title
	rep.Resolution = media.VideoResolution
	rep.Container = media.Container
	rep.BitrateKbps = media.Bitrate
	rep.FileSizeBytes = part.Size
	rep.DurationMS = meta.Duration
	if part.Key == "" {
		if cfg.Mode == "" || cfg.Mode == "auto" {
			return runHLSStream(ctx, client, cfg, index, ratingKey, &rep)
		}
		rep.Error = "decision part missing key (server chose remux/transcode)"
		return rep
	}

	// Head MKV probe read.
	headEnd := cfg.HeadBytes - 1
	if part.Size > 0 && headEnd >= part.Size {
		headEnd = part.Size - 1
	}
	headTTFB, headDur, headN, headStatus, err := rangeRead(ctx, client, cfg, sessID, part.Key, 0, headEnd)
	if headStatus > 0 {
		rep.StatusCounts[headStatus]++
	}
	rep.TTFBMS = ms(headTTFB)
	rep.HeadMS = ms(headDur)
	if err != nil {
		rep.Error = fmt.Sprintf("head read: %v", err)
		return rep
	}
	rep.BytesRead += headN

	// Tail MKV probe read (matches Plex's seek-index probe).
	if part.Size > cfg.HeadBytes*2 {
		_, tailDur, tailN, tailStatus, err := rangeRead(ctx, client, cfg, sessID, part.Key, part.Size-cfg.HeadBytes, part.Size-1)
		if tailStatus > 0 {
			rep.StatusCounts[tailStatus]++
		}
		rep.TailMS = ms(tailDur)
		if err != nil {
			rep.Error = fmt.Sprintf("tail read: %v", err)
			return rep
		}
		rep.BytesRead += tailN
	}

	sendTimeline(ctx, client, cfg, sessID, ratingKey, "playing", 0, meta.Duration)
	var curPosMS int64
	defer func() {
		sendTimeline(context.Background(), client, cfg, sessID, ratingKey, "stopped", curPosMS, meta.Duration)
	}()

	// Sequential streaming loop with optional scripted seeks/rewinds.
	bytesPerSec := float64(media.Bitrate) * 1000.0 / 8.0
	if bytesPerSec <= 0 {
		bytesPerSec = 25_000_000.0 / 8.0 // fallback 25 Mbps
	}

	offset := headEnd + 1
	streamStart := time.Now()
	deadline := streamStart.Add(cfg.Duration)
	var chunkLatencies []float64
	var seekTTFBs []float64
	var seekLatencies []float64
	var seqBytes int64
	seekIdx := 0
	seekEvery := cfg.SeekEvery
	if seekEvery <= 0 {
		seekEvery = 4 * time.Second
	}
	nextSeekAt := streamStart.Add(seekEvery)

	for time.Now().Before(deadline) && ctx.Err() == nil {
		if seekIdx < len(cfg.Seeks) && !time.Now().Before(nextSeekAt) {
			op := cfg.Seeks[seekIdx]
			seekIdx++
			nextSeekAt = time.Now().Add(seekEvery)
			targetMS := applySeek(curPosMS, meta.Duration, op)
			newOffset := byteOffsetForTime(targetMS, meta.Duration, part.Size)
			seekEnd := newOffset + cfg.HeadBytes - 1
			if part.Size > 0 && seekEnd >= part.Size {
				seekEnd = part.Size - 1
			}
			seekTTFB, seekDur, sn, st, serr := rangeRead(ctx, client, cfg, sessID, part.Key, newOffset, seekEnd)
			if st > 0 {
				rep.StatusCounts[st]++
			}
			if serr != nil {
				rep.Error = fmt.Sprintf("seek %s at %d: %v", op.Raw, newOffset, serr)
				return rep
			}
			rep.BytesRead += sn
			seqBytes += sn
			offset = newOffset + sn
			curPosMS = targetMS
			seekTTFBs = append(seekTTFBs, ms(seekTTFB))
			seekLatencies = append(seekLatencies, ms(seekDur))
			rep.SeekTTFBsMS = seekTTFBs
			rep.SeekLatenciesMS = seekLatencies
			rep.SeeksOK++
			sendTimeline(ctx, client, cfg, sessID, ratingKey, "playing", curPosMS, meta.Duration)
			continue
		}

		if part.Size > 0 && offset >= part.Size {
			break
		}
		end := offset + cfg.ChunkBytes - 1
		if part.Size > 0 && end >= part.Size {
			end = part.Size - 1
		}
		_, dur, n, status, rerr := rangeRead(ctx, client, cfg, sessID, part.Key, offset, end)
		if status > 0 {
			rep.StatusCounts[status]++
		}
		if rerr != nil {
			rep.Error = fmt.Sprintf("range read at %d: %v", offset, rerr)
			return rep
		}
		rep.ChunksOK++
		rep.BytesRead += n
		seqBytes += n
		offset += n
		chunkLatencies = append(chunkLatencies, ms(dur))

		chunkPlaySec := float64(n) / bytesPerSec
		curPosMS += int64(chunkPlaySec * 1000)
		if dur.Seconds() > chunkPlaySec {
			rep.Stalls++
			rep.StallMS += ms(dur) - chunkPlaySec*1000.0
		} else if cfg.Pace {
			sleepFor := time.Duration((chunkPlaySec - dur.Seconds()) * float64(time.Second))
			remaining := time.Until(deadline)
			if seekIdx < len(cfg.Seeks) {
				untilSeek := time.Until(nextSeekAt)
				if untilSeek < remaining {
					remaining = untilSeek
				}
			}
			if sleepFor > remaining {
				sleepFor = remaining
			}
			if sleepFor > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(sleepFor):
				}
			}
		}
	}

	elapsed := time.Since(streamStart).Seconds()
	if elapsed > 0 && seqBytes > 0 {
		rep.AvgMbps = round2((float64(seqBytes) * 8.0) / elapsed / 1_000_000.0)
	}
	rep.ChunkP50MS = percentile(chunkLatencies, 50)
	rep.ChunkP95MS = percentile(chunkLatencies, 95)
	rep.ChunkMaxMS = percentile(chunkLatencies, 100)
	rep.SeekTTFBP50MS = seekPercentile(seekTTFBs, 50)
	rep.SeekTTFBP95MS = seekPercentile(seekTTFBs, 95)
	rep.SeekTTFBMaxMS = seekPercentile(seekTTFBs, 100)
	rep.SeekP50MS = seekPercentile(seekLatencies, 50)
	rep.SeekP95MS = seekPercentile(seekLatencies, 95)
	rep.SeekMaxMS = seekPercentile(seekLatencies, 100)
	rep.StallMS = round2(rep.StallMS)
	rep.Passed = true
	return rep
}

const directPlayProfileExtra = "add-direct-play-profile(type=videoProfile&container=*&videoCodec=*&audioCodec=*&subtitleCodec=*)"

func plexRequest(ctx context.Context, cfg benchConfig, sessID, path string) (*http.Request, error) {
	return plexRequestWithProfile(ctx, cfg, sessID, path, directPlayProfileExtra)
}

func plexRequestWithProfile(ctx context.Context, cfg benchConfig, sessID, path, profileExtra string) (*http.Request, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, errors.New("Plex request path must start with /")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Plex-Token", cfg.Token)
	req.Header.Set("X-Plex-Client-Identifier", sessID)
	req.Header.Set("X-Plex-Session-Identifier", sessID)
	req.Header.Set("X-Plex-Product", "Plex for Windows")
	req.Header.Set("X-Plex-Platform", "Windows")
	req.Header.Set("X-Plex-Model", "standalone")
	if profileExtra != "" {
		req.Header.Set("X-Plex-Client-Profile-Extra", profileExtra)
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func plexJSON(ctx context.Context, client *http.Client, cfg benchConfig, sessID, path string, out any) error {
	_, err := plexJSONStatus(ctx, client, cfg, sessID, path, out)
	return err
}

func plexJSONStatus(ctx context.Context, client *http.Client, cfg benchConfig, sessID, path string, out any) (int, error) {
	return plexJSONStatusWithProfile(ctx, client, cfg, sessID, path, directPlayProfileExtra, out)
}

func plexJSONStatusWithProfile(ctx context.Context, client *http.Client, cfg benchConfig, sessID, path, profileExtra string, out any) (int, error) {
	rctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	req, err := plexRequestWithProfile(rctx, cfg, sessID, path, profileExtra)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 160 {
			snippet = textclip.Bytes(snippet, 160)
		}
		return resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode JSON: %w", err)
		}
	}
	return resp.StatusCode, nil
}

// readBodyWithTTFB drains r and returns the duration from t0 until the first
// body byte arrives (true first-body-byte TTFB, not just HTTP response headers)
// alongside the total byte count read.
func readBodyWithTTFB(t0 time.Time, r io.Reader) (ttfb time.Duration, n int64, err error) {
	var first [1]byte
	for {
		fn, ferr := r.Read(first[:])
		if fn > 0 {
			ttfb = time.Since(t0)
			n = int64(fn)
			if ferr == io.EOF {
				return ttfb, n, nil
			}
			if ferr != nil {
				return ttfb, n, ferr
			}
			rest, cerr := io.Copy(io.Discard, r)
			return ttfb, n + rest, cerr
		}
		if ferr == io.EOF {
			return 0, 0, nil
		}
		if ferr != nil {
			return 0, 0, ferr
		}
	}
}

func rangeRead(ctx context.Context, client *http.Client, cfg benchConfig, sessID, path string, start, end int64) (ttfb, total time.Duration, n int64, status int, err error) {
	rctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	req, err := plexRequest(rctx, cfg, sessID, path)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	t0 := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, time.Since(t0), 0, 0, err
	}
	defer resp.Body.Close()
	status = resp.StatusCode
	if status != http.StatusPartialContent {
		ttfb = time.Since(t0)
		_, _ = io.Copy(io.Discard, resp.Body)
		if status == http.StatusOK {
			return ttfb, time.Since(t0), 0, status, errors.New("HTTP 200: server ignored Range request (want 206)")
		}
		return ttfb, time.Since(t0), 0, status, fmt.Errorf("HTTP %d", status)
	}
	ttfb, n, err = readBodyWithTTFB(t0, resp.Body)
	total = time.Since(t0)
	if err != nil {
		return ttfb, total, n, status, err
	}
	if verr := verifyRangeResponse(status, resp.Header.Get("Content-Range"), start, end, n); verr != nil {
		return ttfb, total, n, status, verr
	}
	return ttfb, total, n, status, nil
}

// verifyRangeResponse checks that a ranged response really carries the bytes
// that were requested: HTTP 206, a parseable "bytes first-last/size"
// Content-Range starting at the requested offset and not past the requested
// end, and a body length matching that range. A server that ignores Range and
// returns the whole file (200) must not count as a successful seek or read.
func verifyRangeResponse(status int, contentRange string, start, end, got int64) error {
	if status != http.StatusPartialContent {
		return fmt.Errorf("HTTP %d: want 206 for range request", status)
	}
	first, last, size, err := parseContentRange(contentRange)
	if err != nil {
		return err
	}
	if first != start {
		return fmt.Errorf("Content-Range starts at %d, requested %d", first, start)
	}
	if last > end {
		return fmt.Errorf("Content-Range ends at %d, past requested %d", last, end)
	}
	if last < end {
		// A shorter range is only valid when it reaches the end of the file.
		if size < 0 || last != size-1 {
			return fmt.Errorf("Content-Range %q ends at %d, short of requested %d and not at end of file", contentRange, last, end)
		}
	}
	if want := last - first + 1; got != want {
		return fmt.Errorf("body is %d bytes, Content-Range %q covers %d", got, contentRange, want)
	}
	return nil
}

// parseContentRange parses "bytes first-last/size"; size is -1 when "*".
func parseContentRange(v string) (first, last, size int64, err error) {
	bad := func() (int64, int64, int64, error) {
		return 0, 0, 0, fmt.Errorf("missing or invalid Content-Range %q", v)
	}
	v = strings.TrimSpace(v)
	rest, ok := strings.CutPrefix(v, "bytes ")
	if !ok {
		return bad()
	}
	span, sz, ok := strings.Cut(rest, "/")
	if !ok {
		return bad()
	}
	a, b, ok := strings.Cut(span, "-")
	if !ok {
		return bad()
	}
	if first, err = strconv.ParseInt(strings.TrimSpace(a), 10, 64); err != nil {
		return bad()
	}
	if last, err = strconv.ParseInt(strings.TrimSpace(b), 10, 64); err != nil {
		return bad()
	}
	size = -1
	if sz = strings.TrimSpace(sz); sz != "*" {
		if size, err = strconv.ParseInt(sz, 10, 64); err != nil || size <= last {
			return bad()
		}
	}
	if first < 0 || last < first {
		return bad()
	}
	return first, last, size, nil
}

// originScopedRedirect returns a CheckRedirect func that keeps the Plex token
// on the configured origin: on a redirect to a different scheme/host/port it
// removes the X-Plex-Token header and any token query parameter.
func originScopedRedirect(baseURL string) func(*http.Request, []*http.Request) error {
	base, _ := url.Parse(baseURL)
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if base == nil || !sameOrigin(base, req.URL) {
			stripPlexToken(req)
		}
		return nil
	}
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Hostname(), b.Hostname()) &&
		originPort(a) == originPort(b)
}

func originPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func stripPlexToken(req *http.Request) {
	req.Header.Del("X-Plex-Token")
	// Go sets Referer to the previous URL, which may carry the token.
	req.Header.Del("Referer")
	q := req.URL.Query()
	changed := false
	for k := range q {
		if strings.EqualFold(k, "X-Plex-Token") || strings.EqualFold(k, "token") {
			q.Del(k)
			changed = true
		}
	}
	if changed {
		req.URL.RawQuery = q.Encode()
	}
}

func sendTimeline(ctx context.Context, client *http.Client, cfg benchConfig, sessID, ratingKey, state string, posMS, durMS int64) {
	q := url.Values{
		"ratingKey": {ratingKey},
		"key":       {"/library/metadata/" + ratingKey},
		"state":     {state},
		"time":      {strconv.FormatInt(posMS, 10)},
		"duration":  {strconv.FormatInt(durMS, 10)},
		"session":   {sessID},
	}
	_, _ = plexJSONStatus(ctx, client, cfg, sessID, "/:/timeline?"+q.Encode(), nil)
}

func aggregateSummary(cfg benchConfig, started, finished time.Time, streams []streamReport) summaryReport {
	mode := cfg.Mode
	if mode == "" {
		mode = "auto"
	}
	sum := summaryReport{
		Target:          cfg.BaseURL,
		Mode:            mode,
		StartedAt:       started,
		FinishedAt:      finished,
		Concurrency:     cfg.Concurrency,
		RampStep:        cfg.RampStep,
		RampIntervalMS:  cfg.RampInterval.Milliseconds(),
		StreamDurationS: cfg.Duration.Seconds(),
		Streams:         streams,
	}
	var decs, ttfbs, seekTTFBs, seeks []float64
	for _, s := range streams {
		if s.Passed {
			sum.PassedStreams++
			decs = append(decs, s.DecisionMS)
			ttfbs = append(ttfbs, s.TTFBMS)
		} else {
			sum.FailedStreams++
		}
		sum.TotalSeeks += len(s.SeekLatenciesMS)
		seekTTFBs = append(seekTTFBs, s.SeekTTFBsMS...)
		seeks = append(seeks, s.SeekLatenciesMS...)
		sum.TotalBytesRead += s.BytesRead
		sum.TotalStalls += s.Stalls
	}
	sum.DecisionP50MS = percentile(decs, 50)
	sum.DecisionP95MS = percentile(decs, 95)
	sum.TTFBP50MS = percentile(ttfbs, 50)
	sum.TTFBP95MS = percentile(ttfbs, 95)
	sum.SeekTTFBP50MS = seekPercentile(seekTTFBs, 50)
	sum.SeekTTFBP95MS = seekPercentile(seekTTFBs, 95)
	sum.SeekP50MS = seekPercentile(seeks, 50)
	sum.SeekP95MS = seekPercentile(seeks, 95)
	wallSec := finished.Sub(started).Seconds()
	if wallSec > 0 && sum.TotalBytesRead > 0 {
		sum.AggregateMbps = round2((float64(sum.TotalBytesRead) * 8.0) / wallSec / 1_000_000.0)
	}
	return sum
}

func printTable(w io.Writer, s summaryReport) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "STREAM\tSTATUS\tMODE\tTITLE\tRES\tDECISION_MS\tTTFB_MS\tCHUNKS\tAVG_MBPS\tCHUNK_P95_MS\tSEEKS\tSEEK_TTFB_P95_MS\tSEEK_P95_MS\tSTALLS\tERR\n")
	for _, st := range s.Streams {
		status := "PASS"
		if !st.Passed {
			status = "FAIL"
		}
		title := st.Title
		if title == "" {
			title = st.RatingKey
		}
		if len(title) > 26 {
			title = textclip.Bytes(title, 23) + "..."
		}
		mode := st.Mode
		if mode == "" {
			mode = "directplay"
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%.1f\t%.1f\t%d\t%.2f\t%.1f\t%d\t%.1f\t%.1f\t%d\t%s\n",
			st.StreamIndex, status, mode, title, st.Resolution, st.DecisionMS, st.TTFBMS,
			st.ChunksOK, st.AvgMbps, st.ChunkP95MS, st.SeeksOK, seekMetric(st.SeekTTFBP95MS), seekMetric(st.SeekP95MS), st.Stalls, st.Error)
	}
	_ = tw.Flush()
	seekNote := ""
	if s.TotalSeeks > 0 {
		seekNote = fmt.Sprintf(" | seeks=%d ttfb=%.1f/%.1fms full=%.1f/%.1fms", s.TotalSeeks, seekMetric(s.SeekTTFBP50MS), seekMetric(s.SeekTTFBP95MS), seekMetric(s.SeekP50MS), seekMetric(s.SeekP95MS))
	}
	fmt.Fprintf(w, "\nSummary: %d/%d passed | decision p50=%.1fms p95=%.1fms | ttfb p50=%.1fms p95=%.1fms%s | aggregate=%.2f Mbps | total=%.1f MiB | stalls=%d\n",
		s.PassedStreams, len(s.Streams), s.DecisionP50MS, s.DecisionP95MS, s.TTFBP50MS, s.TTFBP95MS,
		seekNote, s.AggregateMbps, float64(s.TotalBytesRead)/(1024*1024), s.TotalStalls)
}

func seekPercentile(samples []float64, p float64) *float64 {
	if len(samples) == 0 {
		return nil
	}
	return new(percentile(samples, p))
}

func seekMetric(value *float64) float64 {
	if value == nil {
		return 0
	}
	return *value
}

func percentile(vals []float64, p float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	if p >= 100 {
		return round2(cp[len(cp)-1])
	}
	idx := int(math.Ceil((p/100.0)*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return round2(cp[idx])
}

func ms(d time.Duration) float64 { return round2(float64(d.Microseconds()) / 1000.0) }
func round2(v float64) float64   { return math.Round(v*100) / 100 }

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
