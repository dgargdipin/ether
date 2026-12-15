package transcode

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/container/ebml"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

// The cached reader holds immutable seek metadata. Each window supplies its
// own leased source and context, so one session can never close another's
// source or leave the cache holding a playback generation alive.
type pgsIndexCache struct {
	mu      sync.Mutex
	ready   *lru.Cache[string, *pgsIndex]
	loading map[string]chan struct{}
}

func (c *pgsIndexCache) read(ctx context.Context, source string, src io.ReaderAt, size int64, track core.StreamInfo, info core.MediaInfo) (*pgsIndex, error) {
	if source == "" {
		return readPGSIndex(ctx, src, size, track, info)
	}
	key := subtitleCacheKey(source, "pgs-index", track.Index)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.ready == nil {
			c.ready = lru.New(lru.Options[string, *pgsIndex]{MaxEntries: 64, MaxCost: 32 << 20, Cost: func(_ string, p *pgsIndex) int64 {
				return int64(len(p.head) + len(p.frame.prefix) + 32*len(p.lines) + 16*len(p.clusters))
			}})
			c.loading = make(map[string]chan struct{})
		}
		if index, ok := c.ready.Get(key); ok {
			c.mu.Unlock()
			return index, nil
		}
		if done := c.loading[key]; done != nil {
			c.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		c.loading[key] = done
		c.mu.Unlock()

		index, err := readPGSIndex(ctx, src, size, track, info)
		c.mu.Lock()
		if err == nil && ctx.Err() == nil {
			c.ready.Add(key, index)
		}
		delete(c.loading, key)
		close(done)
		c.mu.Unlock()
		return index, err
	}
}

type pgsIndex struct {
	head         []byte
	frame        frameDecoding
	track, scale uint64
	start, end   int64
	firstCluster int64
	lines        []indexedLine
	clusters     []core.KeyframePoint
}

// Prefer exact subtitle-block offsets when their completeness can be
// checked. Video cues still provide a seek index for other Matroska muxers.
func readPGSIndex(ctx context.Context, src io.ReaderAt, size int64, track core.StreamInfo, info core.MediaInfo) (*pgsIndex, error) {
	var videoCues []core.KeyframePoint
	if info.KeyframesSource == core.KeyframeIndexMKVCues {
		videoCues = info.Keyframes
	}
	layout, err := readSubtitleLayout(ctx, src, size, subtitleIndexMaxCues, len(videoCues) != 0)
	if err != nil {
		return nil, err
	}
	entry, frame, err := indexedSubtitleTrack(layout.tracks, track.Index, "pgs")
	if err != nil {
		return nil, err
	}
	p := &pgsIndex{
		head: layout.source.head, frame: frame, track: entry.number, scale: layout.scale,
		start: layout.segmentStart, end: layout.segmentEnd, firstCluster: layout.firstCluster, clusters: videoCues,
	}
	if len(layout.cues) > 0 {
		p.lines = completePGSLines(layout, entry)
		if len(p.lines) == 0 && len(p.clusters) == 0 {
			p.clusters = pgsClusterCues(layout)
		}
	}
	if len(p.lines) == 0 && len(p.clusters) == 0 {
		return nil, errNoSubtitleIndex
	}
	// ContentEncoding settings can alias the entire Tracks element.
	p.frame.prefix = append([]byte(nil), p.frame.prefix...)
	return p, nil
}

func completePGSLines(layout subtitleIndexLayout, track mkvTrack) []indexedLine {
	lines, err := indexedLines(layout.cues, track.number)
	if err != nil {
		return nil
	}
	verdict, err := layout.subtitleIndexVerdict(track.uid, len(lines))
	if err != nil || verdict.DeclaredCount == nil || verdict.Fallback != ebml.SubtitleIndexUsable {
		return nil
	}
	if lines[len(lines)-1].at > uint64(1<<63-1)/layout.scale {
		return nil
	}
	return lines
}

func pgsClusterCues(layout subtitleIndexLayout) []core.KeyframePoint {
	points, ok := mkvNodes(layout.cues)
	if !ok {
		return nil
	}
	var index []core.KeyframePoint
	for _, point := range points {
		if point.id != mkvCuePoint {
			continue
		}
		fields, ok := mkvNodes(point.body)
		if !ok {
			return nil
		}
		var at uint64
		hasTime := false
		for _, field := range fields {
			if field.id == mkvCueTime {
				at, hasTime = mkvUint(field.body), true
			}
		}
		if !hasTime || at > uint64(1<<63-1)/layout.scale {
			continue
		}
		for _, field := range fields {
			if field.id != mkvCueTrackPos {
				continue
			}
			fields, ok := mkvNodes(field.body)
			if !ok {
				return nil
			}
			for _, position := range fields {
				rel := mkvUint(position.body)
				if position.id != mkvCueClusterPos || rel >= uint64(layout.segmentEnd-layout.segmentStart) {
					continue
				}
				point := core.KeyframePoint{Offset: layout.segmentStart + int64(rel), Time: time.Duration(at * layout.scale)}
				if len(index) == 0 || point.Offset > index[len(index)-1].Offset && point.Time >= index[len(index)-1].Time {
					index = append(index, point)
				}
			}
		}
	}
	return index
}
