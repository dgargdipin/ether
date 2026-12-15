package langfeat

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// TranslateForPlay caches by source revision and language. The caller owns
// session authorization and publication. A stopped playback cancels the work.
func (s *Service) TranslateForPlay(ctx context.Context, title *core.Title, lang, revision, style string, source func(context.Context) (string, string, error)) (core.StreamInfo, error) {
	if !s.gates().TextReady || s.o.Translate == nil || revision == "" {
		return core.StreamInfo{}, core.ErrNotAvailable
	}
	request := newSubtitleRequest(translateSubtitle, title.Key, revision, lang, style)
	if request.Language == "" {
		return core.StreamInfo{}, core.ErrNotAvailable
	}
	label := TranslatedSubtitleLabel
	if request.Style == "sdh" {
		label += " (SDH)"
	}
	from, text, err := source(ctx)
	if err != nil {
		return core.StreamInfo{}, err
	}
	request, err = request.withTextRevision(request.Revision, from, text)
	if err != nil {
		return core.StreamInfo{}, err
	}
	if st, ok := s.o.Subtitles.GeneratedText(title, request.Language, label, request.fileID()); ok {
		return st, nil
	}
	if err := s.takeTranslationSlot(ctx); err != nil {
		return core.StreamInfo{}, err
	}
	defer s.releaseTranslationSlot()
	if st, ok := s.o.Subtitles.GeneratedText(title, request.Language, label, request.fileID()); ok {
		return st, nil
	}
	out, err := s.translateText(ctx, from, request.Language, text)
	if err != nil {
		return core.StreamInfo{}, err
	}
	if err := ctx.Err(); err != nil {
		return core.StreamInfo{}, err
	}
	return s.o.Subtitles.CacheGeneratedText(title, request.Language, label, out, request.fileID())
}
