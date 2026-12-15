package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math"
	"sort"
	"time"

	"golang.org/x/sync/errgroup"
)

// clusterWindow uses container cues when there is no complete PGS packet
// index. Only headers and matching PGS payloads are read between cue offsets.
func (p *pgsIndex) clusterWindow(ctx context.Context, src io.ReaderAt, size int64, seek, end, origin time.Duration) ([]byte, error) {
	if len(p.clusters) == 0 || p.scale > uint64(math.MaxInt64)/65536 ||
		origin > time.Duration(math.MaxInt64)-end || origin < -end {
		return nil, errNoSubtitleIndex
	}
	blockLead := time.Duration(32768 * p.scale) // Block timestamps are signed 16-bit offsets.
	from, until := seek+origin, end+origin
	first := sort.Search(len(p.clusters), func(i int) bool {
		return p.clusters[i].Time > from || from-p.clusters[i].Time < 2*blockLead
	})
	last := sort.Search(len(p.clusters), func(i int) bool {
		return p.clusters[i].Time > until && p.clusters[i].Time-until > 2*blockLead
	})
	// Inspect independent runs of clusters in parallel to avoid serial cold
	// reads. Split at cue offsets, which always start at a Cluster header.
	var boundaries []int64
	start := p.firstCluster
	if first > 0 {
		start = p.clusters[first-1].Offset
	}
	stop := p.end
	if last < len(p.clusters) {
		stop = p.clusters[last].Offset
	}
	boundaries = append(boundaries, start)
	for i := first; i < last; i++ {
		if off := p.clusters[i].Offset; off > start && off < stop {
			boundaries = append(boundaries, off)
		}
	}
	boundaries = append(boundaries, stop)
	if start < p.start || stop > size || start >= stop {
		return nil, errNoSubtitleIndex
	}
	runs := min(4, len(boundaries)-1)
	output := make([][]byte, runs)
	group, readCtx := errgroup.WithContext(ctx)
	for i := range runs {
		a := boundaries[i*(len(boundaries)-1)/runs]
		b := boundaries[(i+1)*(len(boundaries)-1)/runs]
		group.Go(func() error {
			data, err := p.readClusterRun(readCtx, src, size, a, b, from, until, origin)
			output[i] = data
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	var result bytes.Buffer
	writer := boundedImageSubtitle{buf: &result}
	for _, data := range output {
		if _, err := writer.Write(data); err != nil {
			return nil, err
		}
	}
	return result.Bytes(), nil
}

func (p *pgsIndex) readClusterRun(ctx context.Context, src io.ReaderAt, size, start, end int64, from, until, origin time.Duration) ([]byte, error) {
	s := nativeSource{ctx: ctx, src: src, size: size, head: p.head, left: nativeReadBudget / 4}
	reader := blockReader{ctx: ctx, src: src, size: size, head: p.head, track: p.track, frame: p.frame}
	reader.rawLeft.Store(nativeReadBudget / 4)
	var sup bytes.Buffer
	for off := start; off < end; {
		id, body, length, err := ebmlElement(pgsHeaderReader{source: &s}, off, end)
		if err != nil {
			return nil, err
		}
		if (off == start && id != mkvCluster) || length < 0 || length > end-body {
			return nil, errNoSubtitleIndex
		}
		stop := body + length
		if id == mkvCluster {
			if err := p.readCluster(&s, &reader, body, stop, from, until, origin, &sup); err != nil {
				return nil, err
			}
		}
		off = stop
	}
	return sup.Bytes(), nil
}

func (p *pgsIndex) readCluster(s *nativeSource, reader *blockReader, start, end int64, from, until, origin time.Duration, sup *bytes.Buffer) error {
	var hasTimestamp bool
	var stamp int64
	for off := start; off < end; {
		id, body, stop, err := s.header(off, end)
		if err != nil {
			return err
		}
		switch id {
		case mkvTimestamp:
			if stop-body < 1 || stop-body > 8 || hasTimestamp {
				return errNoSubtitleIndex
			}
			raw, err := s.read(body, int(stop-body))
			if err != nil {
				return err
			}
			stamp, hasTimestamp = int64(mkvUint(raw)), true
			if stamp < 0 || uint64(stamp) > uint64(math.MaxInt64)/p.scale-32768 {
				return errNoSubtitleIndex
			}
			clock := time.Duration(stamp * int64(p.scale))
			lead := time.Duration(32768 * p.scale)
			if from > clock && from-clock > lead || clock-until >= lead {
				return nil
			}
		case mkvBlockGroup, mkvSimpleBlock:
			if !hasTimestamp {
				return errNoSubtitleIndex
			}
			rel, matches, err := p.clusterBlockTrack(s, id, body, stop)
			if err != nil {
				return err
			}
			at := time.Duration((stamp + rel) * int64(p.scale))
			if matches && at >= from && at < until {
				packet, _, err := reader.block(off)
				if err != nil {
					return err
				}
				if err := appendSUPPacket(sup, packet, at-origin); err != nil {
					return err
				}
			}
		case mkvCluster:
			return errNoSubtitleIndex // An unknown-size Cluster has no safe boundary here.
		}
		off = stop
	}
	if !hasTimestamp {
		return errNoSubtitleIndex
	}
	return nil
}

func (p *pgsIndex) clusterBlockTrack(s *nativeSource, id uint64, body, end int64) (int64, bool, error) {
	if id == mkvBlockGroup {
		found := false
		for off := body; off < end; {
			id, start, stop, err := s.header(off, end)
			if err != nil {
				return 0, false, err
			}
			if id == mkvBlock {
				body, end, found = start, stop, true
				break
			}
			off = stop
		}
		if !found {
			return 0, false, errNoSubtitleIndex
		}
	}
	raw, err := s.read(body, int(min(end-body, 11)))
	if err != nil {
		return 0, false, err
	}
	track, n, ok := mkvVint(raw, false)
	if !ok || len(raw) < n+3 {
		return 0, false, errNoSubtitleIndex
	}
	return int64(int16(binary.BigEndian.Uint16(raw[n:]))), track == p.track, nil
}

type pgsHeaderReader struct {
	source *nativeSource
}

func (r pgsHeaderReader) ReadAt(dst []byte, off int64) (int, error) {
	raw, err := r.source.read(off, len(dst))
	return copy(dst, raw), err
}
