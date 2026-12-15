package ebml

import (
	"strconv"
	"strings"
)

const (
	MatroskaTags        = 0x1254c367
	MatroskaTrackUID    = 0x73c5
	MatroskaTagsMaxSize = 4 << 20
)

// SubtitleIndexVerdict describes the block counts available for one track.
type SubtitleIndexVerdict struct {
	DeclaredCount *uint64
	IndexedCount  int
	Fallback      SubtitleIndexFallback
}

type SubtitleIndexFallback uint8

const (
	SubtitleIndexUsable SubtitleIndexFallback = iota
	SubtitleIndexMissing
	SubtitleIndexCountMismatch
)

// CheckSubtitleIndex allows an index without a frame-count declaration, but
// an explicit count must agree with the number of usable indexed blocks.
func CheckSubtitleIndex(counts map[uint64]uint64, uid uint64, indexed int) SubtitleIndexVerdict {
	v := SubtitleIndexVerdict{IndexedCount: indexed}
	if count, ok := counts[uid]; ok {
		v.DeclaredCount = &count
		if count != uint64(indexed) {
			v.Fallback = SubtitleIndexCountMismatch
			return v
		}
	}
	if indexed == 0 {
		v.Fallback = SubtitleIndexMissing
	}
	return v
}

// TrackFrameCounts reads mkvmerge's NUMBER_OF_FRAMES statistics by TrackUID.
func TrackFrameCounts(tags []byte) map[uint64]uint64 {
	counts := make(map[uint64]uint64)
	for len(tags) > 0 {
		id, body, rest := nextElement(tags)
		tags = rest
		if id != 0x7373 { // Tag
			continue
		}
		var uids []uint64
		var frames string
		for len(body) > 0 {
			id, field, rest := nextElement(body)
			body = rest
			switch id {
			case 0x63c0: // Targets
				for len(field) > 0 {
					id, value, rest := nextElement(field)
					field = rest
					if id == 0x63c5 && len(value) <= 8 { // TagTrackUID
						var uid uint64
						for _, b := range value {
							uid = uid<<8 | uint64(b)
						}
						if uid != 0 {
							uids = append(uids, uid)
						}
					}
				}
			case 0x67c8: // SimpleTag
				var name string
				var value []byte
				for len(field) > 0 {
					id, data, rest := nextElement(field)
					field = rest
					switch id {
					case 0x45a3: // TagName
						name = string(data)
					case 0x4487: // TagString
						value = data
					}
				}
				if name == "NUMBER_OF_FRAMES" {
					frames = string(value)
				}
			}
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(frames), 10, 64); err == nil {
			for _, uid := range uids {
				if _, exists := counts[uid]; !exists {
					counts[uid] = n
				}
			}
		}
	}
	return counts
}

func nextElement(b []byte) (id uint64, body, rest []byte) {
	id, ni := Vint(b, true)
	if ni == 0 || ni > 4 {
		return 0, nil, nil
	}
	size, ns := Vint(b[ni:], false)
	if ns == 0 || size > uint64(len(b)-ni-ns) {
		return 0, nil, nil
	}
	end := ni + ns + int(size)
	return id, b[ni+ns : end], b[end:]
}
