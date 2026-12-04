package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet"
)

// streamsConfig drives download -streams: N sequential readers, one per
// fixture file, sharing one stream.Engine and one fetcher, as concurrent
// players share a production Ether instance.
type streamsConfig struct {
	Streams            int
	PaceBytesPerSecond float64 // 0 = unpaced
	Buffer             time.Duration
	ReadSize           int
	Options            stream.Options
}

// streamReport is one reader's result. A stall is a player buffer underrun:
// when paced, the playhead (advancing at the pace from the first byte)
// reached data the reader did not have yet; the playhead then waits for the
// read, as a player rebuffers. Unpaced, a stall is a read that blocked
// longer than the player buffer.
type streamReport struct {
	Index          int     `json:"index"`
	File           string  `json:"file"`
	Bytes          int64   `json:"bytes"`
	TTFBSeconds    float64 `json:"ttfbSeconds"`
	Seconds        float64 `json:"seconds"`
	MBPerSecond    float64 `json:"mbPerSecond"` // decimal MB/s, open to last byte
	Stalls         int     `json:"stalls"`
	StallSeconds   float64 `json:"stallSeconds"`
	MaxReadSeconds float64 `json:"maxReadSeconds"`
	Verified       bool    `json:"verified"`
	Error          string  `json:"error,omitempty"`
}

type streamsReport struct {
	Count           int            `json:"count"`
	PaceMBPerSecond float64        `json:"paceMBPerSecond"`
	BufferSeconds   float64        `json:"bufferSeconds"`
	Bytes           int64          `json:"bytes"`
	WallSeconds     float64        `json:"wallSeconds"`
	AggregateMBps   float64        `json:"aggregateMBPerSecond"`
	SlowestMBps     float64        `json:"slowestMBPerSecond"`
	Stalls          int            `json:"stalls"`
	StallSeconds    float64        `json:"stallSeconds"`
	P50TTFBSeconds  float64        `json:"p50TTFBSeconds"`
	P95TTFBSeconds  float64        `json:"p95TTFBSeconds"`
	MaxTTFBSeconds  float64        `json:"maxTTFBSeconds"`
	Verified        bool           `json:"verified"`
	PerStream       []streamReport `json:"perStream"`
	engine          *stream.Stats
}

// streamFiles returns the fixture files: Streams when the fixture has them,
// otherwise the single main file.
func streamFiles(m manifest) []streamFile {
	if len(m.Streams) > 0 {
		return m.Streams
	}
	return []streamFile{{File: m.File, NZB: m.NZB, Size: m.Size, SHA256: m.SHA256}}
}

func runStreams(ctx context.Context, m manifest, fetcher *usenet.Fetcher, logger *slog.Logger, cfg streamsConfig) (*streamsReport, error) {
	files := streamFiles(m)
	if cfg.Streams > len(files) {
		return nil, fmt.Errorf("-streams %d needs a fixture served with -files >= %d (it has %d)", cfg.Streams, cfg.Streams, len(files))
	}
	nzbs := make([][]byte, cfg.Streams)
	for i := range nzbs {
		raw, err := os.ReadFile(files[i].NZB)
		if err != nil {
			return nil, err
		}
		nzbs[i] = raw
	}
	var segCache core.SegmentCache
	if cfg.Options.PlaybackReadAhead > 0 {
		cacheDir, err := os.MkdirTemp("", "usenetbench-segcache-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(cacheDir)
		budget := max(int64(cfg.Streams)*(64<<20), 256<<20)
		c, err := segcache.Open(cacheDir, budget, logger)
		if err != nil {
			return nil, err
		}
		defer c.Close()
		segCache = c
	}
	engine := stream.New(fetcher, segCache, cfg.Options, logger)
	defer engine.Close()
	stop := context.AfterFunc(ctx, func() { engine.Close() })
	defer stop()

	reports := make([]streamReport, cfg.Streams)
	var wg sync.WaitGroup
	start := time.Now()
	for i := range cfg.Streams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reports[i] = readStream(ctx, engine, i, files[i], nzbs[i], cfg)
		}()
	}
	wg.Wait()
	wall := time.Since(start)
	if err := engine.Close(); err != nil {
		return nil, err
	}
	stats := engine.Stats()
	return summarizeStreams(reports, wall, cfg, &stats), nil
}

func readStream(ctx context.Context, engine *stream.Engine, index int, f streamFile, nzb []byte, cfg streamsConfig) (r streamReport) {
	r = streamReport{Index: index, File: f.File}
	start := time.Now()
	defer func() {
		r.Seconds = time.Since(start).Seconds()
		r.MBPerSecond = float64(r.Bytes) / 1e6 / max(r.Seconds, 1e-9)
	}()
	source, err := engine.Open(ctx, fmt.Sprintf("benchmark-stream-%02d", index), nzb)
	if err != nil {
		r.Error = err.Error()
		return r
	}
	defer source.Close()
	size := source.Size()
	if size != f.Size {
		r.Error = fmt.Sprintf("engine size %d, expected %d", size, f.Size)
		return r
	}
	pace := cfg.PaceBytesPerSecond
	if hinter, ok := source.(interface{ SetPlaybackDuration(time.Duration) }); ok && pace > 0 {
		// Production sets this from the probed duration; it lets the engine
		// size read-ahead to the bitrate.
		hinter.SetPlaybackDuration(time.Duration(float64(size) / pace * float64(time.Second)))
	}
	hash := sha256.New()
	buf := make([]byte, cfg.ReadSize)
	var playStart time.Time // playhead origin; moves later on each rebuffer
	bufferBytes := pace * cfg.Buffer.Seconds()
	for off := int64(0); off < size; {
		if pace > 0 && !playStart.IsZero() {
			playhead := time.Since(playStart).Seconds() * pace
			if ahead := float64(off) - playhead; ahead > bufferBytes {
				wait := time.Duration((ahead - bufferBytes) / pace * float64(time.Second))
				select {
				case <-ctx.Done():
					r.Error = ctx.Err().Error()
					return r
				case <-time.After(wait):
				}
			}
		}
		readStart := time.Now()
		n, readErr := source.ReadAt(buf[:min(int64(len(buf)), size-off)], off)
		done := time.Now()
		took := done.Sub(readStart)
		r.MaxReadSeconds = max(r.MaxReadSeconds, took.Seconds())
		if n > 0 {
			hash.Write(buf[:n])
			if playStart.IsZero() {
				r.TTFBSeconds = done.Sub(start).Seconds()
				playStart = done
			} else if pace > 0 {
				// The player needed byte off at due; it waited until done.
				due := playStart.Add(time.Duration(float64(off) / pace * float64(time.Second)))
				if late := done.Sub(due); late > 0 {
					r.Stalls++
					r.StallSeconds += late.Seconds()
					playStart = playStart.Add(late)
				}
			} else if took > cfg.Buffer {
				r.Stalls++
				r.StallSeconds += (took - cfg.Buffer).Seconds()
			}
			off += int64(n)
			r.Bytes = off
		}
		if readErr != nil && !(errors.Is(readErr, io.EOF) && off == size) {
			r.Error = readErr.Error()
			return r
		}
		if n == 0 {
			r.Error = io.ErrNoProgress.Error()
			return r
		}
	}
	r.Verified = hex.EncodeToString(hash.Sum(nil)) == f.SHA256
	if !r.Verified {
		r.Error = "checksum mismatch"
	}
	return r
}

func summarizeStreams(reports []streamReport, wall time.Duration, cfg streamsConfig, stats *stream.Stats) *streamsReport {
	s := &streamsReport{Count: len(reports), PaceMBPerSecond: cfg.PaceBytesPerSecond / 1e6, BufferSeconds: cfg.Buffer.Seconds(), WallSeconds: wall.Seconds(), Verified: true, PerStream: reports, SlowestMBps: math.Inf(1), engine: stats}
	ttfb := make([]float64, 0, len(reports))
	for _, r := range reports {
		s.Bytes += r.Bytes
		s.Stalls += r.Stalls
		s.StallSeconds += r.StallSeconds
		s.SlowestMBps = min(s.SlowestMBps, r.MBPerSecond)
		s.Verified = s.Verified && r.Verified
		ttfb = append(ttfb, r.TTFBSeconds)
	}
	if len(reports) == 0 {
		s.SlowestMBps = 0
	}
	s.AggregateMBps = float64(s.Bytes) / 1e6 / max(s.WallSeconds, 1e-9)
	s.P50TTFBSeconds, s.P95TTFBSeconds = percentile(ttfb, 0.50), percentile(ttfb, 0.95)
	if len(ttfb) > 0 {
		s.MaxTTFBSeconds = slices.Max(ttfb)
	}
	return s
}

// percentile is the nearest-rank percentile of values (0 when empty).
func percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	rank := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[min(max(rank, 0), len(sorted)-1)]
}
