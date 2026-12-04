package langfeat

import (
	"context"
	"crypto/sha256"
	"encoding/binary"

	"github.com/braedonsaunders/ether/internal/core"
)

// TranslateForPlay caches by source revision and language. The caller owns
// session authorization and publication. A stopped playback cancels the work.
func (s *Service) TranslateForPlay(ctx context.Context, title *core.Title, lang, revision, style string, source func(context.Context) (string, string, error)) (core.StreamInfo, error) {
	if !s.gates().TextReady || s.o.Translate == nil || revision == "" {
		return core.StreamInfo{}, core.ErrNotAvailable
	}
	label := TranslatedSubtitleLabel
	if style == "sdh" {
		label += " (SDH)"
		revision += "/sdh"
	}
	sum := sha256.Sum256([]byte(revision))
	// A negative file ID keeps automatic AI cache entries out of the provider
	// ID namespace. cacheID additionally includes the playable title and language.
	id := int64(binary.BigEndian.Uint64(sum[:8]) | (1 << 63))
	if st, ok := s.o.Subtitles.GeneratedText(title, lang, label, id); ok {
		return st, nil
	}
	if err := s.takeTranslationSlot(ctx); err != nil {
		return core.StreamInfo{}, err
	}
	defer s.releaseTranslationSlot()
	if st, ok := s.o.Subtitles.GeneratedText(title, lang, label, id); ok {
		return st, nil
	}
	from, text, err := source(ctx)
	if err != nil {
		return core.StreamInfo{}, err
	}
	out, err := s.translateText(ctx, from, lang, text)
	if err != nil {
		return core.StreamInfo{}, err
	}
	if err := ctx.Err(); err != nil {
		return core.StreamInfo{}, err
	}
	return s.o.Subtitles.CacheGeneratedText(title, lang, label, out, id)
}
