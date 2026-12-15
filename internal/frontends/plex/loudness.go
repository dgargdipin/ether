package plex

import "github.com/braedonsaunders/ether/internal/frontend"

func (s *Server) videoLoudness(info frontend.MediaInfo, key frontend.RatingKey, stream frontend.StreamInfo) (frontend.Loudness, bool) {
	reader, ok := s.getHost().Loudness.(frontend.VideoLoudnessReader)
	if !ok || info.Estimated || info.Video() == nil || stream.Type != "audio" || stream.External {
		return frontend.Loudness{}, false
	}
	size := info.FileSize
	if size <= 0 {
		size = info.Size
	}
	return reader.VideoTrackLoudness(key, frontend.LoudnessSource(size), stream.Index)
}
