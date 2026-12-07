package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestParseAndApplySeeks(t *testing.T) {
	ops, err := parseSeekOps("+5m,+10m,-3m,1800s,90")
	if err != nil {
		t.Fatalf("parseSeekOps: %v", err)
	}
	if len(ops) != 5 {
		t.Fatalf("expected 5 ops, got %d", len(ops))
	}
	const durMS = int64(3600_000) // 60m
	pos := int64(0)
	pos = applySeek(pos, durMS, ops[0]) // +5m -> 300s
	if pos != 300_000 {
		t.Fatalf("after +5m got %d, want 300000", pos)
	}
	pos = applySeek(pos, durMS, ops[1]) // +10m -> 900s
	if pos != 900_000 {
		t.Fatalf("after +10m got %d, want 900000", pos)
	}
	pos = applySeek(pos, durMS, ops[2]) // -3m -> 720s
	if pos != 720_000 {
		t.Fatalf("after -3m got %d, want 720000", pos)
	}
	pos = applySeek(pos, durMS, ops[3]) // abs 1800s
	if pos != 1800_000 {
		t.Fatalf("after 1800s got %d, want 1800000", pos)
	}
	pos = applySeek(pos, durMS, ops[4]) // abs 90s
	if pos != 90_000 {
		t.Fatalf("after 90 got %d, want 90000", pos)
	}
	if off := byteOffsetForTime(1800_000, durMS, 100<<20); off <= 0 || off >= 100<<20 {
		t.Fatalf("unexpected byte offset %d", off)
	}
}

type benchTransport http.HandlerFunc

func (h benchTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	h(w, r)
	return w.Result(), nil
}

func TestExecuteBenchDirectPlayWithSeeks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const fileSize = 64 << 20
		var rangeCalls atomic.Int64

		client := &http.Client{Transport: benchTransport(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/video/:/transcode/universal/decision":
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"title":"Seek Movie","duration":3600000,"Media":[{"videoResolution":"4k","container":"mkv","bitrate":20000,"Part":[{"key":"/library/parts/1/file.mkv","size":%d}]}]}]}}`, fileSize)
			case "/library/parts/1/file.mkv":
				rangeCalls.Add(1)
				var first, last int64
				if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &first, &last); err != nil {
					http.Error(w, "range required", http.StatusBadRequest)
					return
				}
				if last >= fileSize {
					last = fileSize - 1
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, int64(fileSize)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(make([]byte, last-first+1))
			case "/:/timeline":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			default:
				http.NotFound(w, r)
			}
		})}

		ops, err := parseSeekOps("+5m,-2m")
		if err != nil {
			t.Fatal(err)
		}
		cfg := benchConfig{
			BaseURL:     "http://plex.test",
			Token:       "tok",
			RatingKeys:  []string{"1001"},
			Mode:        "directplay",
			Concurrency: 1,
			RampStep:    1,
			Duration:    250 * time.Millisecond,
			ChunkBytes:  64 << 10,
			HeadBytes:   64 << 10,
			Timeout:     5 * time.Second,
			Pace:        true,
			Seeks:       ops,
			SeekEvery:   40 * time.Millisecond,
		}
		rep, err := executeBench(t.Context(), client, cfg)
		if err != nil {
			t.Fatalf("executeBench: %v", err)
		}
		if rep.PassedStreams != 1 || rep.FailedStreams != 0 {
			t.Fatalf("expected 1/1 passed, got %+v", rep)
		}
		if rep.Streams[0].SeeksOK != 2 {
			t.Fatalf("expected 2 seeks, got %d (err=%q)", rep.Streams[0].SeeksOK, rep.Streams[0].Error)
		}
		if rep.TotalSeeks != 2 || rangeCalls.Load() < 4 {
			t.Fatalf("expected 2 total seeks and >=4 range calls, got seeks=%d calls=%d", rep.TotalSeeks, rangeCalls.Load())
		}
		stream := rep.Streams[0]
		if len(stream.SeekTTFBsMS) != 2 || len(stream.SeekLatenciesMS) != 2 {
			t.Fatalf("expected two samples for each seek metric: %+v", stream)
		}
		if rep.SeekTTFBP95MS == nil || *rep.SeekTTFBP95MS != 0 || rep.SeekP95MS == nil || *rep.SeekP95MS != 0 {
			t.Fatalf("expected sampled zero percentiles: %+v", rep)
		}
	})
}

func TestDirectPlaySeekTTFBSeparatedFromTail(t *testing.T) {
	const fileSize = 64 << 20
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/video/:/transcode/universal/decision":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"title":"Prefix Seek Movie","duration":3600000,"Media":[{"videoResolution":"4k","container":"mkv","bitrate":20000,"Part":[{"key":"/library/parts/1/file.mkv","size":%d}]}]}]}}`, fileSize)
		case "/library/parts/1/file.mkv":
			rng := r.Header.Get("Range")
			var start, end int64
			_, _ = fmt.Sscanf(rng, "bytes=%d-%d", &start, &end)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, fileSize))
			flusher, _ := w.(http.Flusher)
			w.WriteHeader(http.StatusPartialContent)
			if flusher != nil {
				flusher.Flush()
			}
			// Simulate early-prefix serving: headers flush immediately, first body
			// prefix arrives after 25ms, remainder arrives after another 110ms.
			if strings.HasPrefix(rng, "bytes=0-") || strings.Contains(rng, "670") {
				_, _ = w.Write(make([]byte, end-start+1))
				return
			}
			time.Sleep(25 * time.Millisecond)
			_, _ = w.Write(make([]byte, 32<<10))
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(110 * time.Millisecond)
			_, _ = w.Write(make([]byte, (end-start+1)-(32<<10)))
		case "/:/timeline":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ops, err := parseSeekOps("+10m")
	if err != nil {
		t.Fatal(err)
	}
	cfg := benchConfig{
		BaseURL:     srv.URL,
		Token:       "tok",
		RatingKeys:  []string{"1002"},
		Mode:        "directplay",
		Concurrency: 1,
		RampStep:    1,
		Duration:    350 * time.Millisecond,
		ChunkBytes:  64 << 10,
		HeadBytes:   64 << 10,
		Timeout:     5 * time.Second,
		Pace:        true,
		Seeks:       ops,
		SeekEvery:   30 * time.Millisecond,
	}
	rep, err := executeBench(context.Background(), srv.Client(), cfg)
	if err != nil {
		t.Fatalf("executeBench: %v", err)
	}
	if rep.PassedStreams != 1 || rep.TotalSeeks != 1 {
		t.Fatalf("expected 1 passed stream and 1 seek, got %+v", rep)
	}
	// Seek TTFB must include the 25ms wait for the first body byte (not 0ms header flush),
	// and stay well below the 135ms+ full-chunk completion time.
	if rep.SeekTTFBP95MS == nil || *rep.SeekTTFBP95MS < 20 {
		t.Fatalf("SeekTTFBP95MS=%.1fms too low; did not wait for first body byte", seekMetric(rep.SeekTTFBP95MS))
	}
	if rep.SeekP95MS == nil || *rep.SeekP95MS < 120 {
		t.Fatalf("SeekP95MS=%.1fms too low; did not include tail transfer", seekMetric(rep.SeekP95MS))
	}
	if *rep.SeekTTFBP95MS >= *rep.SeekP95MS-50 {
		t.Fatalf("expected SeekTTFBP95MS (%.1fms) well below SeekP95MS (%.1fms)", *rep.SeekTTFBP95MS, *rep.SeekP95MS)
	}
}

func TestExecuteBenchHLSAutoFallbackAndSeeks(t *testing.T) {
	var stops, segReads atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/video/:/transcode/universal/decision":
			w.Header().Set("Content-Type", "application/json")
			// Omit Part.key so Mode="auto" automatically switches to HLS!
			_, _ = w.Write([]byte(`{"MediaContainer":{"generalDecisionCode":1001,"Metadata":[{"title":"HLS Movie","duration":3600000,"Media":[{"videoResolution":"1080","container":"mkv","bitrate":12000,"Part":[{"size":1000000000}]}]}]}}`))
		case r.URL.Path == "/video/:/transcode/universal/start.m3u8":
			off := r.URL.Query().Get("offset")
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=12000000\n/video/:/transcode/universal/session/s1/index.m3u8?offset=%s\n", off)
		case strings.HasSuffix(r.URL.Path, "/index.m3u8"):
			off := r.URL.Query().Get("offset")
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-MAP:URI=\"init-%s.mp4\"\n#EXTINF:2.0,\nseg-%s-0.m4s\n#EXTINF:2.0,\nseg-%s-1.m4s\n#EXT-X-ENDLIST\n", off, off, off)
		case strings.Contains(r.URL.Path, "init-") || strings.Contains(r.URL.Path, "seg-"):
			segReads.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(make([]byte, 32<<10))
		case r.URL.Path == "/video/:/transcode/universal/stop":
			stops.Add(1)
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/:/timeline":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ops, err := parseSeekOps("+10m,-5m")
	if err != nil {
		t.Fatal(err)
	}
	cfg := benchConfig{
		BaseURL:     srv.URL,
		Token:       "tok",
		RatingKeys:  []string{"2002"},
		Mode:        "auto",
		Concurrency: 1,
		RampStep:    1,
		Duration:    300 * time.Millisecond,
		ChunkBytes:  64 << 10,
		HeadBytes:   64 << 10,
		Timeout:     5 * time.Second,
		Pace:        true,
		Seeks:       ops,
		SeekEvery:   40 * time.Millisecond,
	}
	rep, err := executeBench(context.Background(), srv.Client(), cfg)
	if err != nil {
		t.Fatalf("executeBench: %v", err)
	}
	if rep.PassedStreams != 1 || rep.FailedStreams != 0 {
		t.Fatalf("expected 1/1 passed, got %+v", rep)
	}
	st := rep.Streams[0]
	if st.Mode != "hls" {
		t.Fatalf("expected auto mode to fall back to hls, got %q", st.Mode)
	}
	if st.SeeksOK != 2 {
		t.Fatalf("expected 2 HLS seeks, got %d (err=%q)", st.SeeksOK, st.Error)
	}
	if stops.Load() != 1 {
		t.Fatalf("expected 1 HLS stop call, got %d", stops.Load())
	}
	if segReads.Load() < 3 {
		t.Fatalf("expected >=3 init/segment reads, got %d", segReads.Load())
	}
}

func TestHLSSeekRequiresMedia(t *testing.T) {
	cases := []struct {
		name      string
		playlist  string
		wantError string
	}{
		{"empty playlist", "#EXTM3U\n#EXT-X-ENDLIST\n", "no media segments"},
		{"empty segment", "#EXTM3U\n#EXTINF:2.0,\nempty.m4s\n#EXT-X-ENDLIST\n", "empty media segment"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/video/:/transcode/universal/decision":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"MediaContainer":{"generalDecisionCode":1001,"Metadata":[{"title":"HLS Movie","duration":3600000,"Media":[{"videoResolution":"1080","container":"mkv","bitrate":12000,"Part":[{"size":1000000000}]}]}]}}`))
				case r.URL.Path == "/video/:/transcode/universal/start.m3u8":
					fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=12000000\n/video/:/transcode/universal/session/s1/index.m3u8?offset=%s\n", r.URL.Query().Get("offset"))
				case strings.HasSuffix(r.URL.Path, "/index.m3u8"):
					if off := r.URL.Query().Get("offset"); off != "" && off != "0" && off != "0.0" {
						fmt.Fprint(w, tc.playlist)
						return
					}
					var b strings.Builder
					b.WriteString("#EXTM3U\n")
					for i := 0; i < 200; i++ {
						fmt.Fprintf(&b, "#EXTINF:2.0,\nseg-%d.m4s\n", i)
					}
					b.WriteString("#EXT-X-ENDLIST\n")
					fmt.Fprint(w, b.String())
				case strings.HasSuffix(r.URL.Path, "/empty.m4s"):
					return
				case strings.Contains(r.URL.Path, "seg-"):
					_, _ = w.Write(make([]byte, 32<<10))
				default:
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{}`))
				}
			}))
			defer srv.Close()
			ops, _ := parseSeekOps("+10m")
			cfg := benchConfig{
				BaseURL: srv.URL, Token: "tok", RatingKeys: []string{"1"}, Mode: "hls",
				Concurrency: 1, RampStep: 1, Duration: 300 * time.Millisecond,
				HeadBytes: 64 << 10, ChunkBytes: 64 << 10, Timeout: 5 * time.Second,
				Seeks: ops, SeekEvery: 5 * time.Millisecond,
			}
			rep, err := executeBench(context.Background(), srv.Client(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			st := rep.Streams[0]
			if st.Passed || st.SeeksOK != 0 || len(st.SeekLatenciesMS) != 0 || !strings.Contains(st.Error, tc.wantError) {
				t.Fatalf("seek without media must fail: passed=%v seeksOk=%d samples=%v err=%q", st.Passed, st.SeeksOK, st.SeekLatenciesMS, st.Error)
			}
		})
	}
}

func TestFetchBytesRejectsEmptySegment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	cfg := benchConfig{BaseURL: srv.URL, Timeout: time.Second}
	ttfb, _, n, status, err := fetchBytes(t.Context(), srv.Client(), cfg, "session", "/segment.m4s", "")
	if err == nil || ttfb != 0 || n != 0 || status != http.StatusOK {
		t.Fatalf("empty segment: first byte=%s, bytes=%d, status=%d, error=%v", ttfb, n, status, err)
	}
}
