package adapters

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Only chapter expansion and chapter-key lookup ask for cached probe facts.
func (c *KindCatalog) withCachedAudioChapters(parent core.Title) core.Title {
	if c.cachedAudioProbe == nil || !needsAudioChapterProbe(parent) {
		return parent
	}
	info, _ := c.cachedAudioProbe(parent.Key)
	return withAudioChapterProbe(parent, info)
}

func needsAudioChapterProbe(parent core.Title) bool {
	return (parent.Audio == nil || len(parent.Audio.Chapters) == 0) && parent.ChildCount <= 1 &&
		(parent.MediaClass == core.MediaClassAudiobook || parent.MediaClass == core.MediaClassPodcast)
}

func withAudioChapterProbe(parent core.Title, info core.MediaInfo) core.Title {
	if !info.Estimated && len(info.Chapters) > 0 {
		audio := core.TitleAudio{Chapters: info.Chapters}
		if parent.Audio != nil {
			audio.Chapter = parent.Audio.Chapter
		}
		parent.Audio = &audio
		if info.Duration > 0 {
			parent.Runtime = info.Duration
		}
	}
	return parent
}

// chapterTracks only splits a single file when the declared chapter intervals
// are usable. Otherwise its normal whole-file child retains the markers.
func chapterTracks(parent core.Title) []core.Title {
	if parent.Audio == nil || len(parent.Audio.Chapters) == 0 || parent.ChildCount > 1 {
		return nil
	}
	chapters := parent.Audio.Chapters
	if len(chapters) == 1 && chapters[0].End <= chapters[0].Start && chapters[0].Start == 0 {
		return nil
	}
	var previous time.Duration
	tracks := make([]core.Title, 0, len(chapters))
	for i, marker := range chapters {
		if marker.End <= marker.Start {
			if i+1 < len(chapters) {
				marker.End = chapters[i+1].Start
			} else {
				marker.End = parent.Runtime
			}
		}
		if marker.Start < previous || marker.End <= marker.Start ||
			parent.Runtime > 0 && marker.End > parent.Runtime+2*time.Second {
			return nil
		}
		if parent.Runtime > 0 {
			marker.End = min(marker.End, parent.Runtime)
			if marker.End <= marker.Start {
				return nil
			}
		}
		key, ok := core.PluginChapterKey(parent.Key, i)
		if !ok {
			return nil
		}
		t := parent
		t.Key, t.Type, t.MediaRole = key, core.TypeEpisode, core.MediaRolePart
		t.Title, t.SortTitle, t.Runtime = marker.Title, marker.Title, marker.End-marker.Start
		t.ParentKey, t.ParentTitle = parent.Key, parent.Title
		t.ShowKey, t.ShowTitle = 0, ""
		t.ItemIndex, t.Episode, t.Disc, t.Season = i+1, i+1, 1, 1
		t.ChildCount, t.LeafCount = 0, 0
		t.Audio = &core.TitleAudio{Chapter: &marker}
		tracks = append(tracks, t)
		previous = marker.End
	}
	return tracks
}
