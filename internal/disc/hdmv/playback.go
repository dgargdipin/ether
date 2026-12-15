package hdmv

import (
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/iso"
)

const ticksPerSecond = 45000

type timeline struct {
	playlist *iso.MPLSPlayList
	starts   []int64 // final entry is the end of the playlist
	chapters []int64
}

func newTimeline(playlist *iso.MPLSPlayList) timeline {
	t := timeline{playlist: playlist, starts: make([]int64, len(playlist.PlayItems)+1)}
	for i, it := range playlist.PlayItems {
		t.starts[i+1] = t.starts[i] + int64(max(it.OutTime, it.InTime)-it.InTime)
	}
	for _, mark := range playlist.Marks {
		if mark.Type == 1 {
			if at, err := t.markTicks(mark); err == nil && at < t.length() {
				t.chapters = append(t.chapters, at)
			}
		}
	}
	slices.Sort(t.chapters)
	t.chapters = slices.Compact(t.chapters)
	return t
}

func (t timeline) length() int64 { return t.starts[len(t.starts)-1] }

func (t timeline) markTicks(mark iso.MPLSMark) (int64, error) {
	if int(mark.PlayItem) >= len(t.playlist.PlayItems) {
		return 0, fmt.Errorf("hdmv: mark references missing PlayItem %d", mark.PlayItem)
	}
	it := t.playlist.PlayItems[mark.PlayItem]
	if mark.Time < it.InTime || mark.Time > it.OutTime {
		return 0, fmt.Errorf("hdmv: mark time outside PlayItem %d", mark.PlayItem)
	}
	return t.starts[mark.PlayItem] + int64(mark.Time-it.InTime), nil
}

func (t timeline) locate(s Playback) (item int, ticks int64, err error) {
	if len(t.playlist.PlayItems) == 0 {
		return 0, 0, fmt.Errorf("hdmv: empty playlist %d", s.Playlist)
	}
	switch s.Kind {
	case PlayItemStart:
		if s.Index >= uint32(len(t.playlist.PlayItems)) {
			return 0, 0, fmt.Errorf("hdmv: PlayItem %d out of range", s.Index)
		}
		ticks = t.starts[s.Index]
	case MarkStart:
		if s.Index >= uint32(len(t.playlist.Marks)) {
			return 0, 0, fmt.Errorf("hdmv: mark %d out of range", s.Index)
		}
		mark := t.playlist.Marks[s.Index]
		ticks, err = t.markTicks(mark)
		if err != nil {
			return 0, 0, err
		}
	case ResumeStart:
		ticks = min(max(s.Ticks, 0), t.length())
	}
	return t.itemAt(ticks), ticks, nil
}

func (t timeline) itemAt(ticks int64) int {
	for i := range t.playlist.PlayItems {
		if ticks < t.starts[i+1] {
			return i
		}
	}
	return len(t.playlist.PlayItems) - 1
}

func (t timeline) updateStatus(v *VM, item int, ticks int64) {
	v.PSR[psrItem] = uint32(item)
	v.PSR[psrTime] = t.playlist.PlayItems[item].InTime + uint32(max(ticks-t.starts[item], 0))
	chapter, found := slices.BinarySearch(t.chapters, ticks)
	if found {
		chapter++
	}
	v.PSR[psrChapter] = uint32(chapter)
}

func (t timeline) secondsToTicks(seconds float64) int64 {
	if math.IsNaN(seconds) || seconds <= 0 {
		return 0
	}
	return int64(min(seconds*ticksPerSecond, float64(t.length())))
}

// wireChapters uses the ordinary Vela PlaybackPlan chapter shape.
func (t timeline) wireChapters() []map[string]any {
	chapters := make([]map[string]any, len(t.chapters))
	for i, start := range t.chapters {
		end := t.length()
		if i+1 < len(t.chapters) {
			end = t.chapters[i+1]
		}
		chapters[i] = map[string]any{
			"id": strconv.Itoa(i + 1), "name": fmt.Sprintf("Chapter %d", i+1),
			"startSeconds": float64(start) / ticksPerSecond, "endSeconds": float64(end) / ticksPerSecond,
		}
	}
	return chapters
}
