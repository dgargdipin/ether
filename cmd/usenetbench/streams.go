package main

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"github.com/braedonsaunders/ether/internal/nzb"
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
	Failed          int            `json:"failed"`
	TTFBSamples     int            `json:"ttfbSamples"`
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

type verifiedStreamFixture struct {
	file     streamFile
	expected [sha256.Size]byte
	nzb      []byte
}

func verifyStreamFixtures(m manifest, mainDigest [sha256.Size]byte, count int) ([]verifiedStreamFixture, error) {
	files := streamFiles(m)
	if count > len(files) {
		return nil, fmt.Errorf("-streams %d needs a fixture served with -files >= %d (it has %d)", count, count, len(files))
	}
	fixtures := make([]verifiedStreamFixture, count)
	identities := make(map[[sha256.Size]byte]int, count)
	for i, file := range files {
		digest := mainDigest
		if len(m.Streams) > 0 {
			var ok bool
			digest, ok = parseFixtureDigest(file.SHA256)
			if !ok || file.NZB == "" || file.Size <= 0 {
				return nil, errors.New("invalid fixture stream entry")
			}
		}
		if i >= count {
			continue
		}
		raw, err := os.ReadFile(file.NZB)
		if err != nil {
			return nil, err
		}
		identity, ok := nzb.ContentSumBytes(raw)
		if !ok {
			return nil, fmt.Errorf("stream %d has an invalid NZB", i+1)
		}
		if prior, exists := identities[identity]; exists {
			return nil, fmt.Errorf("streams %d and %d use the same NZB articles", prior+1, i+1)
		}
		identities[identity] = i
		fixtures[i] = verifiedStreamFixture{file: file, expected: digest, nzb: raw}
	}
	return fixtures, nil
}

func runStreams(ctx context.Context, m manifest, mainDigest [sha256.Size]byte, fetcher *usenet.Fetcher, logger *slog.Logger, cfg streamsConfig) (*streamsReport, error) {
	fixtures, err := verifyStreamFixtures(m, mainDigest, cfg.Streams)
	if err != nil {
		return nil, err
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
	for i, fixture := range fixtures {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reports[i] = readStream(ctx, engine, i, fixture, cfg)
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

func readStream(ctx context.Context, engine *stream.Engine, index int, fixture verifiedStreamFixture, cfg streamsConfig) (r streamReport) {
	f := fixture.file
	r = streamReport{Index: index, File: f.File}
	start := time.Now()
	defer func() {
		r.Seconds = time.Since(start).Seconds()
		r.MBPerSecond = float64(r.Bytes) / 1e6 / max(r.Seconds, 1e-9)
	}()
	source, err := engine.Open(ctx, fmt.Sprintf("benchmark-stream-%02d", index), fixture.nzb)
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
	var playStart time.Time // playhead origin; moves later on each rebuffer
	bufferBytes := pace * cfg.Buffer.Seconds()
	unbuffered := pace > 0 && bufferBytes < 1
	if unbuffered {
		playStart = time.Now()
	}
	readSize := int64(cfg.ReadSize)
	if pace > 0 && bufferBytes >= 1 {
		// Refill at most half the window at once so filling the buffer
		// leaves time for the next read before the playhead reaches it.
		readSize = int64(min(float64(readSize), max(1, math.Floor(bufferBytes/2))))
	}
	buf := make([]byte, min(readSize, size))
	for off := int64(0); off < size; {
		if err := ctx.Err(); err != nil {
			r.Error = err.Error()
			return r
		}
		chunk := min(readSize, size-off)
		dueOffset := off
		if unbuffered {
			// With no room to buffer a byte, wait until the entire chunk is due.
			dueOffset += chunk
		}
		if pace > 0 && !playStart.IsZero() {
			ready := max(0, float64(off+chunk)-bufferBytes)
			if unbuffered {
				ready = float64(dueOffset)
			}
			waitSeconds := ready/pace - time.Since(playStart).Seconds()
			if waitSeconds > 0 {
				wait := time.Duration(min(waitSeconds*float64(time.Second), float64(1<<62)))
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					r.Error = ctx.Err().Error()
					return r
				case <-timer.C:
				}
			}
		}
		readStart := time.Now()
		n, readErr := source.ReadAt(buf[:chunk], off)
		done := time.Now()
		took := done.Sub(readStart)
		r.MaxReadSeconds = max(r.MaxReadSeconds, took.Seconds())
		if pace == 0 && took > cfg.Buffer {
			r.Stalls++
			r.StallSeconds += (took - cfg.Buffer).Seconds()
		}
		if n > 0 {
			hash.Write(buf[:n])
			if off == 0 {
				r.TTFBSeconds = done.Sub(start).Seconds()
				playStart = done
				if unbuffered {
					playStart = done.Add(-time.Duration(float64(dueOffset) / pace * float64(time.Second)))
				}
			} else if pace > 0 {
				// The read completed after the player needed it.
				late := done.Sub(playStart).Seconds() - float64(dueOffset)/pace
				if late > 0 {
					r.Stalls++
					r.StallSeconds += late
					playStart = playStart.Add(time.Duration(late * float64(time.Second)))
				}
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
	r.Verified = bytes.Equal(hash.Sum(nil), fixture.expected[:])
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
		if !r.Verified {
			s.Failed++
		}
		if r.Bytes > 0 {
			ttfb = append(ttfb, r.TTFBSeconds)
		}
	}
	if len(reports) == 0 {
		s.SlowestMBps = 0
	}
	s.AggregateMBps = float64(s.Bytes) / 1e6 / max(s.WallSeconds, 1e-9)
	s.P50TTFBSeconds, s.P95TTFBSeconds = percentile(ttfb, 0.50), percentile(ttfb, 0.95)
	s.TTFBSamples = len(ttfb)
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
