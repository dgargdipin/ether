// Command transcodechaos runs destructive-input experiments against an isolated
// transcode.Manager and loopback HTTP source. It never contacts real servers.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hlstest"
	"github.com/braedonsaunders/ether/internal/mediaproc"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type scenario struct {
	Name, Container, HW, Fault string
	Copy                       bool
}
type result struct {
	Scenario, Path, Status, Detail string
	Milliseconds                   int64
}

func main() {
	ff := flag.String("ffmpeg", "ffmpeg", "ffmpeg executable")
	fp := flag.String("ffprobe", "ffprobe", "ffprobe executable")
	only := flag.String("only", "", "run scenarios whose name contains this text")
	fixtures := flag.String("fixture-dir", "", "optional directory for generated fixtures (default: temporary)")
	corpus := flag.Bool("corpus", false, "download a curated public corpus into the local cache")
	cacheDefault, _ := os.UserCacheDir()
	cache := flag.String("cache-dir", filepath.Join(cacheDefault, "ether", "transcodechaos"), "public corpus cache, outside the repository (10 GB maximum)")
	mode := flag.String("mode", "short", "short or full scenario matrix")
	serverURL := flag.String("server-url", "", "explicit Ether lab server URL")
	mediaKey := flag.String("media-key", "", "comma-separated rating keys of staged test titles on the lab server")
	report := flag.String("report", "transcodechaos-report.json", "output JSON report")
	live := flag.String("live", "", "run the live TV acceptance matrix instead: quick or full")
	liveOnly := flag.String("live-only", "", "comma-separated substrings of live row IDs (scenario/mode) to run")
	livePreset := flag.String("live-preset", "balanced", "stability preset to apply and judge against: fastest, balanced or rocksolid")
	livePlayer := flag.String("live-player", "auto", "AVFoundation judge: auto (macOS), on or off")
	liveParallel := flag.Int("live-parallel", 3, "live rows run concurrently")
	liveFixtureFF := flag.String("live-fixture-ffmpeg", "", "ffmpeg used to generate live fixtures (default: -ffmpeg)")
	liveMarkdown := flag.String("live-markdown", "", "also write a Markdown summary here")
	liveBaseline := flag.String("live-baseline", "", "baseline JSON report to compare against in the Markdown summary")
	liveKeep := flag.String("live-keep", "", "keep each row's work directory (Ether log, captured segments) under this directory")
	liveLabel := flag.String("live-label", "", "label for the live report")
	liveObserve := flag.Duration("live-observe", liveObserve, "how long each live row is watched after the tune")
	liveClient := flag.String("live-client", "plex-appletv", "client identity to tune as: plex-appletv (AVPlayer judge) or plex-firetv (ExoPlayer stuck rule, protocol judge)")
	liveRender := flag.Bool("live-render", false, "rewrite -live-markdown from the existing -report JSON (with -live-baseline) and exit")
	liveRescore := flag.Bool("live-rescore", false, "re-judge the existing -report JSON with the current pass criteria, rewrite it (and -live-markdown) and exit")
	vodAV := flag.Bool("vod-avplayer", false, "play the corpus client sequences in AVPlayer next to ffmpeg -xerror (macOS; needs -fixture-dir with a staged corpus)")
	vodPlayerOnly := flag.Bool("vod-player-only", false, "with -vod-avplayer: skip the ffmpeg comparison corpus for a focused player verification")
	vodOnly := flag.String("vod-only", "", "substring of asset/path/scenario cases to run with -vod-avplayer")
	vodKeep := flag.String("vod-keep", "", "keep the media segments the player fetched under this directory")
	vodMarkdown := flag.String("vod-markdown", "", "also write a Markdown summary of -vod-avplayer here")
	vodTranscode := flag.Bool("vod-transcode", false, "with -vod-avplayer: only the sustained full-transcode case per asset (live-priority row)")
	flag.Parse()
	if *vodAV {
		root, _ := os.Getwd()
		if err := runVODAVPlayer(vodOptions{FF: *ff, FP: *fp, Fixtures: *fixtures, Cache: *cache, Report: *report, Markdown: *vodMarkdown, Only: *vodOnly, Keep: *vodKeep, RepoRoot: root, Label: *liveLabel, Transcode: *vodTranscode, PlayerOnly: *vodPlayerOnly}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *liveRescore {
		if err := rescoreLive(*report, *liveMarkdown, *liveBaseline); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *liveRender {
		if err := renderLive(*report, *liveMarkdown, *liveBaseline); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *live != "" {
		if *live != "quick" && *live != "full" {
			fmt.Fprintln(os.Stderr, "-live must be quick or full")
			os.Exit(2)
		}
		root, _ := os.Getwd()
		fixtureFF := *liveFixtureFF
		if fixtureFF == "" {
			fixtureFF = *ff
		}
		label := *liveLabel
		if label == "" {
			label = *live
		}
		if err := runLive(liveOptions{FF: *ff, FP: *fp, FixtureFF: fixtureFF, Subset: *live, Only: *liveOnly, Preset: *livePreset, Player: *livePlayer, Parallel: *liveParallel, CacheDir: *cache, Report: *report, Markdown: *liveMarkdown, Baseline: *liveBaseline, Keep: *liveKeep, Label: label, Observe: *liveObserve, Client: *liveClient, RepoRoot: root}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := run(*ff, *fp, *report, *only, *fixtures, *cache, *mode, *corpus, *serverURL, *mediaKey); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func command(ctx context.Context, exe string, args ...string) error {
	out, err := mediaproc.CommandContext(ctx, mediaproc.EncodeTimeout, exe, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w: %s", filepath.Base(exe), err, strings.TrimSpace(string(out)))
	}
	return nil
}

var errNoScenarioMatch = errors.New("no scenarios match")

func resolveExecutable(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("find executable %q: %w", name, err)
	}
	return filepath.Abs(path)
}

func resolveChaosTools(ff, fp string) (string, string, error) {
	ff, err := resolveExecutable(ff)
	if err != nil {
		return "", "", err
	}
	fp, err = resolveExecutable(fp)
	if err != nil {
		return "", "", err
	}
	return ff, fp, nil
}

func run(ff, fp, report, only, fixtures, cache, mode string, useCorpus bool, serverURL, mediaKey string) error {
	if mode != "short" && mode != "full" {
		return fmt.Errorf("-mode must be short or full")
	}
	cases := []scenario{{"healthy", "mpegts", "none", "", true}, {"healthy", "mpegts", "none", "", false}, {"healthy", "fmp4", "none", "", false}, {"seek", "mpegts", "none", "", false}, {"corrupt-ts", "mpegts", "none", "corrupt", false}, {"truncated", "mpegts", "none", "truncate", false}, {"source-503", "mpegts", "none", "503", false}, {"transient-503", "mpegts", "none", "once-503", false}, {"transient-416", "mpegts", "none", "once-416", false}, {"slow-first-byte", "mpegts", "none", "slow-first", false}, {"midrange-stall", "mpegts", "none", "stall", false}, {"persistent-stall-then-recover", "mpegts", "none", "long-stall", false}, {"connection-drop", "mpegts", "none", "drop", false}, {"short-reads", "mpegts", "none", "short-writes", false}, {"changing-source", "mpegts", "none", "changing", false}, {"live-corrupt", "mpegts", "none", "corrupt", false}, {"hardware-failure", "mpegts", "videotoolbox", "hwfail", false}, {"hardware-failure-fmp4", "fmp4", "videotoolbox", "hwfail", false}, {"hardware-failure-dash", "dash", "videotoolbox", "hwfail", false}, {"healthy", "mpegts", "videotoolbox", "", false}}
	for _, name := range []string{"input-backward-dts", "input-timestamp-jump", "input-corrupt-mkv", "input-corrupt-mp4", "input-text-subtitle", "input-ass-subtitle", "input-broken-text", "input-broken-ass", "input-pgs", "input-dolby-vision", "input-missing-keyframe", "input-open-gop", "input-long-gop", "input-pts-wrap", "input-resolution-change", "input-samplerate-change", "input-audio-late", "input-audio-early-end", "input-vfr", "input-interlaced", "input-hevc10-hdr", "input-multi-audio"} {
		cases = append(cases, scenario{name, "mpegts", "none", "", false})
	}
	if only != "" {
		selected := cases[:0]
		for _, sc := range cases {
			if strings.Contains(sc.Name, only) {
				selected = append(selected, sc)
			}
		}
		if len(selected) == 0 {
			return fmt.Errorf("%w %q", errNoScenarioMatch, only)
		}
		cases = selected
	}
	ff, fp, err := resolveChaosTools(ff, fp)
	if err != nil {
		return err
	}
	root, err := os.MkdirTemp("", "ether-chaos-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	if fixtures == "" {
		fixtures = filepath.Join(root, "fixtures")
	}
	if useCorpus {
		if err := outsideRepo(fixtures); err != nil {
			return err
		}
	}
	fixture := filepath.Join(root, "input.ts")
	if err = command(ctx, ff, "-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24", "-f", "lavfi", "-i", "sine=sample_rate=48000", "-t", "12", "-c:v", "libx264", "-preset", "ultrafast", "-threads", "2", "-g", "48", "-c:a", "aac", "-f", "mpegts", fixture); err != nil {
		return err
	}
	data, err := os.ReadFile(fixture)
	if err != nil {
		return err
	}
	if fixtures != "" {
		if err := os.MkdirAll(fixtures, 0700); err != nil {
			return err
		}
	}
	results := make([]result, 0, len(cases))
	failures := 0
	for _, sc := range cases {
		if only == "" && mode == "short" && sc.Name != "healthy" && sc.Name != "seek" && sc.Name != "corrupt-ts" && sc.Name != "input-multi-audio" {
			continue
		}
		start := time.Now()
		fixture, fixtureErr := makeFixture(ctx, ff, root, sc.Name, data)
		detail := ""
		status := "PASS"
		if fixtureErr != nil {
			status = "SKIP"
			detail = "fixture unavailable: " + fixtureErr.Error()
		} else {
			if fixtures != "" && strings.HasPrefix(sc.Name, "input-") {
				altered, e := mutateFixture(fixture, sc)
				if e != nil {
					return e
				}
				if e = os.WriteFile(filepath.Join(fixtures, sc.Name+".good"), fixture, 0600); e != nil {
					return e
				}
				if e = os.WriteFile(filepath.Join(fixtures, sc.Name+".media"), altered, 0600); e != nil {
					return e
				}
			}
			detail = exercise(ctx, ff, fp, root, fixture, sc)
		}
		if detail != "" && status != "SKIP" {
			status = "FAIL"
			// With no alternate input, permanently unavailable bytes cannot
			// produce playable media. Assert a prompt explicit error and clean
			// cleanup, rather than treating a successful rejection as a hang.
			want := map[string]string{"source-503": "segment 0 HTTP 502", "truncated": "segment 2 HTTP 502"}[sc.Name]
			if want != "" && strings.HasPrefix(detail, want) && !strings.Contains(detail, "cleanup:") && time.Since(start) < 15*time.Second {
				status, detail = "EXPECTED_ERROR", "source has no recoverable bytes or alternate; "+detail
			} else {
				failures++
			}
		}
		r := result{sc.Name, sc.Container + "/" + sc.HW, status, detail, time.Since(start).Milliseconds()}
		results = append(results, r)
		fmt.Printf("%-14s %-20s %-4s %6dms %s\n", r.Scenario, r.Path, r.Status, r.Milliseconds, r.Detail)
	}
	if useCorpus {
		files, downloads, err := downloadCorpus(ctx, cache, mode, ff)
		if err != nil {
			return err
		}
		results = append(results, downloads...)
		for _, item := range downloads {
			if item.Status == "FAIL" {
				failures++
			}
		}
		for _, asset := range publicAssets {
			path, ok := files[asset.name]
			if !ok {
				continue
			}
			if strings.HasPrefix(asset.name, "dashif-") {
				original, e := os.ReadFile(filepath.Join(cache, asset.name))
				if e != nil {
					return e
				}
				if e = os.WriteFile(filepath.Join(fixtures, asset.name+".relay"), original, 0600); e != nil {
					return e
				}
				if asset.name == "dashif-audio.mp4" {
					continue
				} // paired with video in the relay vector
			}
			start := time.Now()
			raw, err := os.ReadFile(path)
			detail := ""
			status := "PASS"
			if err != nil {
				status = "FAIL"
				detail = "cache read failed"
			} else if err = command(ctx, ff, "-v", "error", "-threads", "2", "-i", path, "-t", "12", "-f", "null", "-"); err != nil {
				reason, listErr := expectedCorpusFailure(asset)
				if listErr != nil {
					return fmt.Errorf("invalid expected-failures list: %w", listErr)
				}
				if reason != "" {
					status = "XFAIL"
					detail = reason
					rejectStart := time.Now()
					rejection := exercise(ctx, ff, fp, root, raw, scenario{"undecodable-" + asset.name, "mpegts", "none", "", false})
					if rejection == "" || time.Since(rejectStart) > 10*time.Second || strings.Contains(rejection, "cleanup:") {
						status, detail = "FAIL", "unsupported source was not rejected promptly with clean resource cleanup"
					}
				} else {
					status = "FAIL"
					detail = "stock ffmpeg failed; needs triage"
				}
			} else {
				reason, listErr := expectedCorpusFailure(asset)
				if listErr != nil {
					return fmt.Errorf("invalid expected-failures list: %w", listErr)
				}
				if reason != "" {
					status = "FAIL"
					detail = "stock ffmpeg now decodes an expected failure; review the list"
				} else {
					detail = exercise(ctx, ff, fp, root, raw, scenario{"corpus-" + asset.name, "mpegts", "none", "", false})
					if detail != "" {
						status = "FAIL"
					}
				}
			}
			// Exercise the real endpoints even when this manager scenario
			// fails, provided stock FFmpeg could open the source.
			if fixtures != "" && err == nil && status != "XFAIL" {
				name := "corpus-" + asset.name
				if err := os.WriteFile(filepath.Join(fixtures, name+".good"), raw, 0600); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(fixtures, name+".media"), raw, 0600); err != nil {
					return err
				}
			}
			if status == "FAIL" {
				failures++
			}
			item := result{asset.name, "corpus/hls-ts", status, detail, time.Since(start).Milliseconds()}
			results = append(results, item)
			fmt.Printf("%-32s %-20s %-4s %6dms %s\n", item.Scenario, item.Path, item.Status, item.Milliseconds, item.Detail)
		}
	}
	if only == "" {
		var plexResults []result
		var err error
		if serverURL != "" {
			plexResults, err = runLabServer(ctx, serverURL, mediaKey, os.Getenv("ETHER_CHAOS_TOKEN"), ff, fp, root, mode)
		} else {
			plexResults, err = runPlex(ctx, ff, fp, fixtures, mode)
		}
		if err != nil {
			return err
		}
		for _, item := range plexResults {
			if item.Status == "FAIL" {
				failures++
			}
		}
		results = append(results, plexResults...)
	}
	passes, skips, expected := 0, 0, 0
	for _, item := range results {
		if item.Status == "PASS" {
			passes++
		}
		if item.Status == "SKIP" {
			skips++
		}
		if item.Status == "XFAIL" || item.Status == "EXPECTED_ERROR" {
			expected++
		}
	}
	fmt.Printf("score: %d passed, %d failed, %d expected errors, %d skipped\n", passes, failures, expected, skips)
	b, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		return err
	}
	if err = os.WriteFile(report, append(b, '\n'), 0644); err != nil {
		return err
	}
	if failures > 0 {
		return fmt.Errorf("%d scenarios failed; report: %s", failures, report)
	}
	return nil
}
func mutateFixture(good []byte, sc scenario) ([]byte, error) {
	data := bytes.Clone(good)
	if sc.Name == "input-broken-text" || sc.Name == "input-broken-ass" {
		at := bytes.Index(data, []byte("First subtitle"))
		if at < 0 {
			return nil, fmt.Errorf("subtitle packet payload not found")
		}
		for i := at; i < at+8; i++ {
			data[i] = 0xff
		}
	}
	if sc.Name == "input-corrupt-mkv" || sc.Name == "input-corrupt-mp4" {
		for i := len(data) / 2; i < len(data)/2+4096 && i < len(data); i++ {
			data[i] = 0xff
		}
	}
	if sc.Fault == "corrupt" { // destroy 30 consecutive packets, preserving the TS sync byte
		for i := len(data) / 2 / 188 * 188; i < len(data)/2/188*188+30*188 && i < len(data); i++ {
			if i%188 != 0 {
				data[i] = 0xff
			}
		}
	}
	if sc.Fault == "changing" {
		for i := len(data) / 2 / 188 * 188; i < len(data)/2/188*188+30*188 && i < len(data); i++ {
			if i%188 != 0 {
				data[i] = 0xff
			}
		}
	}
	if sc.Fault == "truncate" {
		data = data[:len(data)/2]
	}
	return data, nil
}
func exercise(parent context.Context, ff, fp, root string, good []byte, sc scenario) (detail string) {
	baseline := takeBaseline()
	ctx, cancel := context.WithTimeout(parent, 40*time.Second)
	defer cancel()
	data, err := mutateFixture(good, sc)
	if err != nil {
		return err.Error()
	}
	source := &faultSource{good: good, altered: data, fault: sc.Fault}
	srv := httptest.NewServer(source)
	defer srv.Close()
	dir, err := os.MkdirTemp(root, "session-")
	if err != nil {
		return err.Error()
	}
	defer os.RemoveAll(dir)
	var injector *hardwareFaultRunner
	var inner transcode.Runner = transcode.ExecRunner{}
	opts := []transcode.Option{transcode.WithSegmentTimeout(12 * time.Second)}
	if sc.Fault == "long-stall" {
		opts = []transcode.Option{transcode.WithSegmentTimeout(5 * time.Second), transcode.WithStallTimeout(1500 * time.Millisecond)}
	}
	if sc.Fault == "hwfail" {
		injector = &hardwareFaultRunner{}
		inner = injector
	}
	runner := &trackingRunner{inner: inner}
	opts = append(opts, transcode.WithRunner(runner))
	transcodeDir := filepath.Join(dir, "transcodes")
	m, err := transcode.New(config.Transcode{FFmpegPath: ff, FFprobePath: fp, HWAccel: sc.HW, TempDir: transcodeDir}, slog.New(slog.NewTextHandler(io.Discard, nil)), opts...)
	if err != nil {
		return err.Error()
	}
	defer func() {
		_ = m.Close()
		srv.Close()
		if err := baseline.check(transcodeDir, runner); err != nil {
			if detail != "" {
				detail += "; "
			}
			detail += "cleanup: " + err.Error()
		}
	}()
	if sc.HW == "videotoolbox" && m.HWAccel().Name != "videotoolbox" {
		return "VideoToolbox not detected"
	}
	info, err := m.Probe(ctx, srv.URL+"/fixture.ts")
	if err != nil {
		return "probe: " + err.Error()
	}
	d := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "h264", AudioCodec: "aac", Container: sc.Container, AudioStream: -1, SubtitleStream: -1}
	if sc.Name == "input-text-subtitle" || sc.Name == "input-ass-subtitle" || sc.Name == "input-broken-text" || sc.Name == "input-broken-ass" {
		for _, st := range info.Streams {
			if st.Type == "subtitle" {
				d.SubtitleStream = st.Index
				d.BurnSubtitles = true
				break
			}
		}
		if !d.BurnSubtitles {
			return "subtitle stream missing from probe"
		}
	}
	if sc.Copy {
		d.Kind = core.DecisionRemux
		d.VideoCopy = true
		d.AudioCopy = true
	}
	source.armed.Store(true)
	live := sc.Name == "live-corrupt"
	if live {
		info.Duration = 0
	}
	protocol := core.ProtocolHLS
	if sc.Container == "dash" {
		protocol = core.ProtocolDASH
		d.Container = "fmp4"
	}
	s, err := m.StartHLS(ctx, core.HLSRequest{SessionID: "chaos", LiveInput: live, InputURL: srv.URL + "/fixture.ts", Info: *info, Decision: d, SegmentDuration: 4 * time.Second, Protocol: protocol})
	if err != nil {
		return "start: " + err.Error()
	}
	defer s.Close()
	var init, audioInit []byte
	var playlist hlstest.Playlist
	base := &url.URL{Scheme: "http", Host: "example.com", Path: "/index.m3u8"}
	growing := live || info.Duration <= 0
	if protocol == core.ProtocolDASH {
		manifest := httptest.NewRecorder()
		s.ServePlaylist(manifest, httptest.NewRequestWithContext(ctx, "GET", "/index.m3u8", nil))
		if manifest.Code != 200 || !strings.Contains(manifest.Body.String(), "<MPD") {
			return fmt.Sprintf("manifest HTTP %d", manifest.Code)
		}
		dash := s.(core.DASHSession)
		for track, dst := range []*[]byte{&init, &audioInit} {
			w := httptest.NewRecorder()
			dash.ServeInit(w, httptest.NewRequestWithContext(ctx, "GET", "/init", nil), track)
			if w.Code != 200 || w.Body.Len() == 0 {
				return fmt.Sprintf("track %d init HTTP %d", track, w.Code)
			}
			*dst = w.Body.Bytes()
		}
	}
	order := []int{0, 1, 2}
	if strings.HasPrefix(sc.Name, "corpus-") && info.Duration > 0 {
		order = nil
		for n := 0; n < 3 && time.Duration(n)*4*time.Second < info.Duration; n++ {
			order = append(order, n)
		}
	}
	if sc.Name == "seek" {
		order = []int{0, 2, 1, 2, 0}
	}
	timeline := timelineCheck{discontinuities: map[int]bool{}}
	nextSequence := 0
	lastMap := ""
	var lastDiscontinuity int
	for _, n := range order {
		w := httptest.NewRecorder()
		start := time.Now()
		if sc.Container == "dash" {
			s.(core.DASHSession).ServeMedia(w, httptest.NewRequestWithContext(ctx, "GET", "/segment", nil), 0, n)
		} else {
			if !growing {
				nextSequence = n
			}
			entry, found, err := nextChaosMedia(ctx, s, base, &playlist, nextSequence, growing)
			if err != nil {
				return err.Error()
			}
			if !found {
				if growing && nextSequence > 0 {
					break
				}
				return fmt.Sprintf("segment %d is missing from the playlist", nextSequence)
			}
			n, found = transcode.ParseSegmentName(entry.Path)
			if !found || n == transcode.InitSegment {
				return fmt.Sprintf("invalid media URI for segment %d", entry.Sequence)
			}
			timeline.discontinuities[n] = entry.Discontinuity || entry.DiscontinuityNumber != lastDiscontinuity
			lastDiscontinuity = entry.DiscontinuityNumber
			nextSequence = entry.Sequence + 1
			if entry.Map == "" {
				init, lastMap = nil, ""
			} else if mapURL := entry.Map; mapURL != lastMap {
				rec := httptest.NewRecorder()
				s.ServeSegment(rec, httptest.NewRequestWithContext(ctx, "GET", mapURL, nil), transcode.InitSegment)
				if rec.Code != 200 || rec.Body.Len() == 0 {
					return fmt.Sprintf("init HTTP %d", rec.Code)
				}
				init, lastMap = rec.Body.Bytes(), mapURL
			}
			r := httptest.NewRequestWithContext(ctx, "GET", entry.URI, nil)
			if sc.Name == "source-503" || sc.Name == "truncated" {
				// A full byte range leaves the status uncommitted while the
				// encoder retries, so the fault cases can verify its final 502.
				r.Header.Set("Range", "bytes=0-")
			}
			if err := serveChaosSegment(s, w, r, n); err != nil {
				return err.Error()
			}
		}
		if w.Code != http.StatusOK && w.Code != http.StatusPartialContent {
			return fmt.Sprintf("segment %d HTTP %d after %s", n, w.Code, time.Since(start).Round(time.Millisecond))
		}
		if w.Body.Len() == 0 {
			return fmt.Sprintf("segment %d empty", n)
		}
		p := filepath.Join(dir, fmt.Sprintf("check-%d.%s", n, map[bool]string{true: "mp4", false: "ts"}[len(init) > 0]))
		out := append(bytes.Clone(init), w.Body.Bytes()...)
		if err := os.WriteFile(p, out, 0600); err != nil {
			return err.Error()
		}
		if err := command(ctx, fp, "-v", "error", "-show_streams", p); err != nil {
			return fmt.Sprintf("segment %d probe: %v", n, err)
		}
		if err := command(ctx, ff, "-v", "error", "-xerror", "-i", p, "-f", "null", "-"); err != nil {
			return fmt.Sprintf("segment %d decode: %v", n, err)
		}
		if size, err := diskBytes(transcodeDir); err != nil {
			return err.Error()
		} else if size > 128<<20 {
			return fmt.Sprintf("transcode disk usage %d exceeds 128 MiB", size)
		}
		if err := timeline.check(ctx, fp, p, n); err != nil {
			return err.Error()
		}
		if sc.Container == "dash" {
			audio := httptest.NewRecorder()
			s.(core.DASHSession).ServeMedia(audio, httptest.NewRequestWithContext(ctx, "GET", "/audio", nil), 1, n)
			if audio.Code != 200 || audio.Body.Len() == 0 {
				return fmt.Sprintf("audio segment %d HTTP %d", n, audio.Code)
			}
			p := filepath.Join(dir, fmt.Sprintf("audio-%d.mp4", n))
			if err := os.WriteFile(p, append(bytes.Clone(audioInit), audio.Body.Bytes()...), 0600); err != nil {
				return err.Error()
			}
			if err := command(ctx, fp, "-v", "error", "-show_streams", p); err != nil {
				return fmt.Sprintf("audio segment %d probe: %v", n, err)
			}
			if err := command(ctx, ff, "-v", "error", "-xerror", "-i", p, "-f", "null", "-"); err != nil {
				return fmt.Sprintf("audio segment %d decode: %v", n, err)
			}
		}
		if n == 0 && injector != nil {
			if err := injector.fail(); err != nil {
				return err.Error()
			}
		}
		if n == 0 && sc.Fault == "changing" {
			if err := s.SwapInput(ctx, srv.URL+"/fixture.ts", *info, 4*time.Second); err != nil {
				return "restart on changed source: " + err.Error()
			}
		}
	}
	if sc.Fault == "changing" && source.requests.Load() < 2 {
		return "content change was not exercised: fewer than two source requests"
	}
	if injector != nil && !injector.software() {
		return "software fallback did not start"
	}
	m.Stop("chaos")
	if _, ok := m.Session("chaos"); ok {
		return "session survived stop"
	}
	return ""
}

// The in-process recorder bypasses net/http's handling of an aborted
// streaming response. Treat that response as a failed segment fetch.
func serveChaosSegment(s core.HLSSession, w http.ResponseWriter, r *http.Request, n int) (err error) {
	defer func() {
		if cause := recover(); cause != nil {
			if cause != http.ErrAbortHandler {
				panic(cause)
			}
			err = fmt.Errorf("segment %d download interrupted", n)
		}
	}()
	s.ServeSegment(w, r, n)
	return nil
}

// nextChaosMedia waits for a requested segment or the next available entry in
// a sliding window. For VOD the caller supplies the sequence in seek order.
func nextChaosMedia(ctx context.Context, s core.HLSSession, base *url.URL, playlist *hlstest.Playlist, seq int, growing bool) (hlstest.Segment, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	for {
		if growing || playlist.Segments == nil {
			w := httptest.NewRecorder()
			s.ServePlaylist(w, httptest.NewRequestWithContext(ctx, "GET", base.String(), nil))
			if w.Code != 200 {
				return hlstest.Segment{}, false, fmt.Errorf("playlist HTTP %d", w.Code)
			}
			p, err := hlstest.ParsePlaylist(base, w.Body.Bytes())
			if err != nil {
				return hlstest.Segment{}, false, err
			}
			*playlist = p
		}
		if growing {
			seq = max(seq, playlist.MediaSequence)
		}
		for i := seq - playlist.MediaSequence; i >= 0 && i < len(playlist.Segments); i++ {
			entry := playlist.Segments[i]
			if !entry.Gap {
				return entry, true, nil
			}
			if !growing {
				break
			}
		}
		if !growing || playlist.Ended {
			return hlstest.Segment{}, false, nil
		}
		select {
		case <-ctx.Done():
			return hlstest.Segment{}, false, fmt.Errorf("playlist did not list segment %d: %w", seq, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}
