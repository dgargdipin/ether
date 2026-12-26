package transcode

import (
	"encoding/binary"
	"slices"
	"sort"
	"time"
)

const mp4InterleavePoints = 64

func mp4PoorlyInterleaved(b []byte, video mp4Box, audio []mp4Box, movieScale uint32, size int64, duration time.Duration) bool {
	if len(audio) == 0 || size <= 0 || duration <= 0 {
		return false
	}
	// Allow ordinary muxing jitter and keyframe-sized chunks. A 15-second
	// gap at the file's average bitrate is large enough to make alternating
	// range reads expensive even when the connection can sustain playback.
	limit := float64(size) / duration.Seconds() * 15
	videoOffsets := mp4SampledChunkOffsets(b, video, movieScale, duration, size)
	var maxDistance uint64
	for _, track := range audio {
		audioOffsets := mp4SampledChunkOffsets(b, track, movieScale, duration, size)
		for i, v := range videoOffsets {
			a := audioOffsets[i]
			if v != 0 && a != 0 {
				maxDistance = max(maxDistance, max(a, v)-min(a, v))
			}
		}
	}
	return float64(maxDistance) > limit
}

// mp4SampledChunkOffsets walks the timing and chunk runs, consulting the
// offset table only at the sampled movie times. Offsets of zero are unknown.
func mp4SampledChunkOffsets(b []byte, track mp4Box, movieScale uint32, duration time.Duration, size int64) (offsets [mp4InterleavePoints]uint64) {
	mdhd, ok := path(b, track, "mdia", "mdhd")
	if !ok {
		return offsets
	}
	scale, _ := fullBoxTime(mdhd.payload(b))
	table, ok := path(b, track, "mdia", "minf", "stbl")
	if !ok || scale == 0 {
		return offsets
	}
	stts, _ := child(b, table, "stts")
	stsc, _ := child(b, table, "stsc")
	offsetBox, width := mp4ChunkOffsetBox(b, table)
	timing := mp4InterleaveTable(stts, b, 8, 0)
	chunks := mp4InterleaveTable(stsc, b, 12, 0)
	chunkOffsets := mp4InterleaveTable(offsetBox, b, width, 0)
	if len(timing) == 0 || len(chunks) == 0 || len(chunkOffsets) == 0 {
		return offsets
	}

	var composition []byte
	var signed bool
	if box, ok := child(b, table, "ctts"); ok {
		composition = mp4InterleaveTable(box, b, 8, 1)
		if len(composition) == 0 {
			return offsets
		}
		signed = box.payload(b)[0] == 1
	}
	var shift int64
	if box, ok := path(b, track, "edts", "elst"); ok {
		p := box.payload(b)
		at, version, _, err := mediaEdit(p)
		// Support a single normal-rate media edit, optionally preceded by
		// empty edits. An arbitrary edit sequence has no constant shift.
		mediaWidth := 4 + int(version)*4
		if err != nil || at+mediaWidth+4 != len(p) || binary.BigEndian.Uint32(p[at+mediaWidth:]) != 0x10000 {
			return offsets
		}
		shift, err = editShift(p, movieScale, scale)
		if err != nil {
			return offsets
		}
	}

	var points [mp4InterleavePoints]float64
	for i := range points {
		points[i] = (float64(i) + 0.5) / mp4InterleavePoints * duration.Seconds() * float64(scale)
	}
	samples := mp4SamplesAtPoints(points, timing, composition, signed, shift)
	slices.SortFunc(samples, func(a, b mp4SamplePoint) int {
		if a.sample < b.sample {
			return -1
		}
		if a.sample > b.sample {
			return 1
		}
		return 0
	})

	chunkCount := uint64(len(chunkOffsets) / width)
	var firstSample uint64
	for i := 0; i < len(chunks) && len(samples) > 0; i += 12 {
		firstChunk := uint64(binary.BigEndian.Uint32(chunks[i:]))
		samplesPerChunk := uint64(binary.BigEndian.Uint32(chunks[i+4:]))
		nextChunk := chunkCount + 1
		if i+12 < len(chunks) {
			nextChunk = uint64(binary.BigEndian.Uint32(chunks[i+12:]))
		}
		if firstChunk == 0 || (i == 0 && firstChunk != 1) || nextChunk <= firstChunk || nextChunk > chunkCount+1 || samplesPerChunk == 0 {
			return [mp4InterleavePoints]uint64{}
		}
		lastSample := firstSample + (nextChunk-firstChunk)*samplesPerChunk
		for len(samples) > 0 && samples[0].sample < lastSample {
			point := samples[0]
			samples = samples[1:]
			chunk := firstChunk - 1 + (point.sample-firstSample)/samplesPerChunk
			p := chunkOffsets[int(chunk)*width:]
			offset := uint64(binary.BigEndian.Uint32(p))
			if width == 8 {
				offset = binary.BigEndian.Uint64(p)
			}
			if offset < uint64(size) {
				offsets[point.index] = offset
			}
		}
		firstSample = lastSample
	}
	return offsets
}

type mp4SamplePoint struct {
	sample uint64
	index  int
}

// Intersect stts and ctts runs. Inside each intersection, sample PTS is
// linear. Look up the fixed movie-time points without expanding the runs.
func mp4SamplesAtPoints(points [mp4InterleavePoints]float64, timing, composition []byte, signed bool, shift int64) []mp4SamplePoint {
	var matches []mp4SamplePoint
	var found [mp4InterleavePoints]bool
	var sample, timingLeft, compositionLeft uint64
	hasComposition := len(composition) > 0
	var decodeTime float64
	var delta uint32
	var compositionOffset int64
	for len(matches) < len(points) {
		if timingLeft == 0 {
			if len(timing) == 0 {
				break
			}
			timingLeft = uint64(binary.BigEndian.Uint32(timing))
			delta = binary.BigEndian.Uint32(timing[4:])
			timing = timing[8:]
			if timingLeft == 0 || delta == 0 {
				return nil
			}
		}
		count := timingLeft
		if hasComposition {
			if compositionLeft == 0 {
				if len(composition) == 0 {
					return nil
				}
				compositionLeft = uint64(binary.BigEndian.Uint32(composition))
				raw := binary.BigEndian.Uint32(composition[4:])
				composition = composition[8:]
				compositionOffset = int64(raw)
				if signed {
					compositionOffset = int64(int32(raw))
				}
				if compositionLeft == 0 {
					return nil
				}
			}
			count = min(count, compositionLeft)
			compositionLeft -= count
		}
		start := decodeTime + float64(compositionOffset) - float64(shift)
		span := float64(count) * float64(delta)
		first := sort.Search(len(points), func(i int) bool { return points[i] >= start })
		for i := first; i < len(points) && points[i] < start+span; i++ {
			if !found[i] {
				index := uint64((points[i] - start) / float64(delta))
				matches = append(matches, mp4SamplePoint{sample + min(index, count-1), i})
				found[i] = true
			}
		}
		decodeTime += span
		sample += count
		timingLeft -= count
	}
	return matches
}

func mp4ChunkOffsetBox(b []byte, table mp4Box) (mp4Box, int) {
	if box, ok := child(b, table, "co64"); ok {
		return box, 8
	}
	box, _ := child(b, table, "stco")
	return box, 4
}

func mp4InterleaveTable(box mp4Box, b []byte, width int, maxVersion byte) []byte {
	p := box.payload(b)
	if len(p) < 8 || binary.BigEndian.Uint32(p[:4]) > uint32(maxVersion)<<24 ||
		uint64(binary.BigEndian.Uint32(p[4:]))*uint64(width) != uint64(len(p)-8) {
		return nil
	}
	return p[8:]
}
