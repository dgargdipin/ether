package iso

import (
	"context"
	"strings"
	"time"
)

// BluRayPlaylist holds the resolved stream family and ordered authored ranges.
type BluRayPlaylist struct {
	Path, Family string
	Items        []BluRayInterval
	Ticks        int64
	UniqueBytes  uint64
	UniqueClips  int
}

type BluRayInterval struct {
	MPLSPlayItem
	Path string
}

// BluRayDuration converts authored ticks without overflowing on long playlists.
func BluRayDuration(ticks int64) time.Duration {
	return time.Duration(ticks/45000)*time.Second + time.Duration(ticks%45000)*time.Second/45000
}

// ResolveBluRayPlaylist requires a complete M2TS or SSIF family. lookup returns
// the member size and extent count, or a zero size for unavailable members.
func ResolveBluRayPlaylist(ctx context.Context, name string, items []MPLSPlayItem, lookup func(string) (uint64, int)) (BluRayPlaylist, bool) {
	if len(items) == 0 {
		return BluRayPlaylist{}, false
	}
	for _, item := range items {
		if len(item.ClipName) != 5 || strings.ContainsAny(item.ClipName, "/\\") || item.OutTime <= item.InTime {
			return BluRayPlaylist{}, false
		}
	}
	for _, family := range []struct{ kind, dir, ext string }{
		{"m2ts", "BDMV/STREAM/", ".M2TS"},
		{"ssif", "BDMV/STREAM/SSIF/", ".SSIF"},
	} {
		out := BluRayPlaylist{Path: name, Family: family.kind}
		type member struct {
			size    uint64
			extents int
		}
		seen := make(map[string]member)
		left := MaxPlaybackExtents
		for _, item := range items {
			if ctx.Err() != nil {
				return BluRayPlaylist{}, false
			}
			path := family.dir + strings.ToUpper(item.ClipName) + family.ext
			m, exists := seen[path]
			if !exists {
				m.size, m.extents = lookup(path)
				seen[path] = m
				out.UniqueBytes += m.size
			}
			if m.size == 0 || m.extents > left {
				break
			}
			left -= m.extents
			out.Items = append(out.Items, BluRayInterval{MPLSPlayItem: item, Path: path})
			out.Ticks += int64(item.OutTime - item.InTime)
		}
		if len(out.Items) == len(items) {
			out.UniqueClips = len(seen)
			return out, true
		}
	}
	return BluRayPlaylist{}, false
}

// CoalesceBluRayIntervals joins adjacent ranges of the same clip and clock
// sequence. Overlaps and repeats keep their separate playback occurrences.
func CoalesceBluRayIntervals(items []BluRayInterval) []BluRayInterval {
	out := make([]BluRayInterval, 0, len(items))
	for _, item := range items {
		if n := len(out); n > 0 {
			last := &out[n-1]
			if last.Path == item.Path && last.STCID == item.STCID && last.OutTime == item.InTime {
				last.OutTime = item.OutTime
				continue
			}
		}
		out = append(out, item)
	}
	return out
}
