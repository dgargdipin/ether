package core

import "regexp"

var hearingImpairedSubtitleTitle = regexp.MustCompile(`(?i)(^|[^\p{L}\p{M}\p{N}_])(sdh|hearing[\s\p{Zs}]+impaired)($|[^\p{L}\p{M}\p{N}_])`)

// InferSubtitleHearingImpaired fills a missing disposition from the track title.
func (s *StreamInfo) InferSubtitleHearingImpaired() {
	if s.Type == "subtitle" && s.HearingImpaired == nil && s.Title != "" && hearingImpairedSubtitleTitle.MatchString(s.Title) {
		s.HearingImpaired = new(true)
	}
}
