//go:build splicelab

package transcode

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/hlstest"
)

type spliceLabRunner struct {
	dir      string
	mu       sync.Mutex
	seq      int
	readRate float64
}

func (r *spliceLabRunner) Run(ctx context.Context, c Command) error {
	return (ExecRunner{}).Run(ctx, c)
}
func (r *spliceLabRunner) Start(c Command) (Process, error) {
	a := append([]string(nil), c.Args...)
	if r.readRate > 0 {
		for i, x := range a {
			if x == "-i" {
				a = append(a[:i], append([]string{"-readrate", strconv.FormatFloat(r.readRate, 'f', -1, 64)}, a[i:]...)...)
				break
			}
		}
	}
	c.Args = a
	p, e := (ExecRunner{}).Start(c)
	if e != nil {
		return p, e
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	first := 0
	for i, x := range a {
		if x == "-start_number" {
			first, _ = strconv.Atoi(a[i+1])
		}
	}
	b, _ := json.Marshal(map[string]any{"PID": p.(*execProcess).PID(), "First": first, "Run": r.seq, "Time": time.Now().UnixNano(), "Args": a})
	os.WriteFile(filepath.Join(r.dir, fmt.Sprintf("process-%d.json", r.seq)), b, 0600)
	tmp := filepath.Join(r.dir, "process.json.tmp")
	os.WriteFile(tmp, b, 0600)
	os.Rename(tmp, filepath.Join(r.dir, "process.json"))
	return p, nil
}

// SpliceFastLab drives the shipping manager, including automatic ramp-to-steady
// run changes. Only this lab wrapper optionally throttles input and records PIDs.
func SpliceFastLab(ctx context.Context, ff, input, dir string, info core.MediaInfo, container string, first int, resume bool, limit int, fastStart, copyAudio bool, o SpliceLabOptions) error {
	scratch, e := os.MkdirTemp("", "splice-fast-manager-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(scratch)
	m, e := New(config.Transcode{FFmpegPath: ff, FFprobePath: filepath.Join(filepath.Dir(ff), "ffprobe"), TempDir: scratch, FastStart: fastStart}, slog.Default(), WithoutHWDetection(), WithRunner(&spliceLabRunner{dir: dir, readRate: o.ReadRate}), WithBuffering(24*time.Second, 0, 0))
	if e != nil {
		return e
	}
	defer m.Close()
	req := core.HLSRequest{SessionID: "fast-lab", InputURL: input, Info: info, Decision: spliceLabDecision(container, false, copyAudio, o), SegmentDuration: 4 * time.Second, Protocol: core.ProtocolHLS}
	if resume {
		admissionFirst := first
		if o.ResumeFirst >= 0 {
			admissionFirst = o.ResumeFirst
		}
		req.Resume = &core.HLSResume{FirstSegment: admissionFirst, Generation: 2}
	}
	started := time.Now()
	hs, e := m.StartHLS(ctx, req)
	if e != nil {
		return e
	}
	defer hs.Close()
	s := hs.(*Session)
	timeline := make([]time.Duration, s.total+1)
	for i := range timeline {
		timeline[i] = s.segStart(i)
	}
	b, _ := json.Marshal(timeline)
	os.WriteFile(filepath.Join(dir, "timeline.json"), b, 0600)
	playlist := httptest.NewRecorder()
	playlistReq := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://example.com/index.m3u8", nil)
	hs.ServePlaylist(playlist, playlistReq)
	if playlist.Code != http.StatusOK {
		return fmt.Errorf("playlist HTTP %d", playlist.Code)
	}
	media, e := hlstest.ParsePlaylist(playlistReq.URL, playlist.Body.Bytes())
	if e != nil {
		return e
	}
	if e := os.WriteFile(filepath.Join(dir, "index.m3u8"), playlist.Body.Bytes(), 0600); e != nil {
		return e
	}
	next := first
	mapURI := ""
	for _, seg := range media.Segments {
		if seg.Sequence < first || (limit > 0 && seg.Sequence >= limit) {
			continue
		}
		if seg.Gap || seg.Sequence != next {
			return fmt.Errorf("playlist gap at segment %d", next)
		}
		if seg.Map != "" && seg.Map != mapURI {
			w := httptest.NewRecorder()
			hs.ServeSegment(w, httptest.NewRequestWithContext(ctx, http.MethodGet, seg.Map, nil), InitSegment)
			if w.Code != http.StatusOK || w.Body.Len() == 0 {
				return fmt.Errorf("init HTTP %d bytes %d", w.Code, w.Body.Len())
			}
			name := "init.mp4"
			if mapURI != "" {
				name = fmt.Sprintf("init-%05d.mp4", seg.Sequence)
			}
			if e := os.WriteFile(filepath.Join(dir, name), w.Body.Bytes(), 0600); e != nil {
				return e
			}
			mapURI = seg.Map
		}
		u, _ := url.Parse(seg.URI) // validated by the playlist reader
		n, ok := ParseSegmentName(u.Path)
		if !ok || n != seg.Sequence {
			return fmt.Errorf("invalid media URI for segment %d", seg.Sequence)
		}
		if e := ctx.Err(); e != nil {
			return e
		}
		w := httptest.NewRecorder()
		hs.ServeSegment(w, httptest.NewRequestWithContext(ctx, http.MethodGet, seg.URI, nil), n)
		if e := ctx.Err(); e != nil {
			return e
		}
		if w.Code != 200 || w.Body.Len() == 0 {
			return fmt.Errorf("segment%d HTTP%d bytes%d", n, w.Code, w.Body.Len())
		}
		if n == 0 {
			b, _ := json.Marshal(map[string]any{"TTFFSeconds": time.Since(started).Seconds()})
			os.WriteFile(filepath.Join(dir, "metrics.json"), b, 0600)
		}
		if e := os.WriteFile(filepath.Join(dir, segmentFile(n, segmentExt(container))), w.Body.Bytes(), 0600); e != nil {
			return e
		}
		next++
	}
	end := s.total
	if limit > 0 {
		end = min(end, limit)
	}
	if next < end {
		return fmt.Errorf("playlist is missing segment %d", next)
	}
	return nil
}
