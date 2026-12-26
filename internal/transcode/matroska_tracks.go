package transcode

import (
	"cmp"
	"context"
	"io"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// NeedsMatroskaSubtitleTracks reports when FFprobe did not establish an
// embedded subtitle list for a Matroska source.
func NeedsMatroskaSubtitleTracks(info *core.MediaInfo) bool {
	if info == nil || info.Estimated || info.Container != "mkv" {
		return false
	}
	found := false
	for _, st := range info.Streams {
		if st.Type != "subtitle" || st.External {
			continue
		}
		if unknownSubtitleCodec(st.Codec) {
			return true
		}
		found = true
	}
	return !found
}

// ReadMatroskaTracks reads the selected file's track declarations without
// parsing audio or video decoder configuration. A nil result is unverified.
func ReadMatroskaTracks(ctx context.Context, src io.ReaderAt, size int64) []core.StreamInfo {
	if size <= 0 {
		return nil
	}
	s := &nativeSource{ctx: ctx, src: src, size: size, left: DefaultHeaderProbeBudget}
	head, err := s.read(0, int(min(size, nativeHeadBytes)))
	if err != nil {
		return nil
	}
	s.head = head
	header, err := s.matroska(true)
	if err != nil || ctx.Err() != nil {
		return nil
	}
	return header.Streams
}

// CompleteMatroskaSubtitleTracks uses a matching header to recover missing
// subtitles or confirm that the source has none. An unavailable or conflicting
// header leaves the FFprobe facts usable for playback and ineligible for caching.
func CompleteMatroskaSubtitleTracks(info *core.MediaInfo, header []core.StreamInfo) {
	info.StreamListIncomplete = !mergeMatroskaSubtitleTracks(info, header) || !probeParametersComplete(info, false)
}

func unknownSubtitleCodec(codec string) bool { return codec == "" || codec == "unknown" }

func mergeMatroskaSubtitleTracks(info *core.MediaInfo, header []core.StreamInfo) bool {
	if len(header) == 0 {
		return false
	}

	probed := make(map[int]int, len(info.Streams))
	for i, st := range info.Streams {
		if st.External || st.Index < 0 || st.Index >= len(header) {
			return false
		}
		if _, duplicate := probed[st.Index]; duplicate {
			return false
		}
		h := header[st.Index]
		if h.Index != st.Index || h.Type != st.Type || (h.Codec != "" && !unknownSubtitleCodec(st.Codec) && core.SubtitleCodecName(h.Codec) != core.SubtitleCodecName(st.Codec)) {
			return false
		}
		probed[st.Index] = i
	}

	var streams []core.StreamInfo
	complete := true
	for _, h := range header {
		if h.Type == "" {
			continue // data and metadata occupy an index but aren't published
		}
		i, found := probed[h.Index]
		// Only explicit tags from the same file and stream index can
		// supplement an unlabelled FFprobe audio stream. Never promote the
		// Matroska default language to a verified language.
		if found && h.Type == "audio" && h.Language != "" && info.Streams[i].Language == "" {
			if streams == nil {
				streams = slices.Clone(info.Streams)
			}
			streams[i].Language, streams[i].ImplicitLanguage = h.Language, ""
		}
		if h.Type == "subtitle" && h.Codec != "" {
			if !found || unknownSubtitleCodec(info.Streams[i].Codec) {
				if streams == nil {
					streams = slices.Clone(info.Streams)
				}
				if found {
					streams[i].Codec = h.Codec
					streams[i].ContainerTrackID = h.ContainerTrackID
					continue
				}
				streams = append(streams, h)
			}
		} else if !found || (h.Type == "subtitle" && unknownSubtitleCodec(info.Streams[i].Codec)) {
			complete = false
		}
	}
	if streams != nil {
		slices.SortFunc(streams, func(a, b core.StreamInfo) int { return cmp.Compare(a.Index, b.Index) })
		info.Streams = streams
	}
	return complete
}

func matroskaTrackList(data []byte) (*core.MediaInfo, error) {
	tracks, err := mkvTracksOf(data)
	if err != nil {
		return nil, err
	}
	list := &core.MediaInfo{}
	for _, t := range tracks {
		if !t.demuxed() {
			continue
		}
		i := len(list.Streams)
		st := core.StreamInfo{Index: i}
		switch t.kind {
		case mkvTrackKindVideo:
			st.Type = "video"
		case mkvTrackKindAudio:
			st.Type = "audio"
			t.setTrackLanguage(&st)
		case mkvTrackKindSubtitle:
			st.Type = "subtitle"
			if track, ok, _ := t.stream(i); ok {
				st = track
			}
		}
		list.Streams = append(list.Streams, st)
	}
	return list, nil
}
