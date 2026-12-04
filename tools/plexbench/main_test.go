package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestExecuteBenchDirectPlayAndRampUp(t *testing.T) {
	payload := make([]byte, 4<<20) // 4 MiB fake MKV
	var decisions, timelines atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Token") != "secret-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/library/sections":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[{"key":"4","title":"Radarr","type":"movie"}]}}`))
		case r.URL.Path == "/library/sections/4/all":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"10001","type":"movie"},{"ratingKey":"10002","type":"movie"}]}}`))
		case r.URL.Path == "/video/:/transcode/universal/decision":
			decisions.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{{
						"title":    "Test Movie",
						"duration": 6000000,
						"Media": []map[string]any{{
							"videoResolution": "4k",
							"container":       "mkv",
							"bitrate":         20000,
							"Part": []map[string]any{{
								"key":  "/library/parts/10001/1/file.mkv",
								"size": len(payload),
							}},
						}},
					}},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/library/parts/"):
			w.Header().Set("Accept-Ranges", "bytes")
			http.ServeContent(w, r, "file.mkv", time.Now(), strings.NewReader(string(payload)))
		case r.URL.Path == "/:/timeline":
			timelines.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := benchConfig{
		BaseURL:      srv.URL,
		Token:        "secret-token",
		Section:      "Radarr",
		Concurrency:  2,
		RampStep:     1,
		RampInterval: 20 * time.Millisecond,
		Duration:     150 * time.Millisecond,
		ChunkBytes:   256 << 10,
		HeadBytes:    64 << 10,
		Timeout:      5 * time.Second,
		Pace:         false,
	}

	rep, err := executeBench(context.Background(), srv.Client(), cfg)
	if err != nil {
		t.Fatalf("executeBench: %v", err)
	}
	if rep.PassedStreams != 2 || rep.FailedStreams != 0 {
		t.Fatalf("passed=%d failed=%d, want 2/0 (streams=%+v)", rep.PassedStreams, rep.FailedStreams, rep.Streams)
	}
	if decisions.Load() != 2 {
		t.Fatalf("decisions = %d, want 2", decisions.Load())
	}
	if timelines.Load() < 4 {
		t.Fatalf("timelines = %d, want >= 4 (playing+stopped per stream)", timelines.Load())
	}
	if rep.TotalBytesRead == 0 {
		t.Fatalf("TotalBytesRead = 0, want > 0")
	}
	var sb strings.Builder
	printTable(&sb, rep)
	if !strings.Contains(sb.String(), "Summary: 2/2 passed") {
		t.Fatalf("unexpected table output:\n%s", fmt.Sprint(sb.String()))
	}
}
