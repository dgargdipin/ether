package adapters

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/kindstream"
)

type chapterInput struct{ *frontend.KindMedia }

func (s chapterInput) Size() int64  { return s.KindMedia.Size }
func (s chapterInput) Name() string { return s.KindMedia.Name }
func (s chapterInput) MIME() string { return s.KindMedia.MIME }
func (s chapterInput) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if src, ok := s.ReaderAt.(core.ContextReaderAt); ok {
		return src.ReadAtContext(ctx, p, off)
	}
	return s.ReaderAt.ReadAt(p, off)
}

func (r *KindResolver) openChapter(ctx context.Context, key core.RatingKey, open func() (*frontend.KindMedia, error)) (*frontend.KindMedia, error) {
	if r.catalog == nil || r.ffmpegPath == nil {
		return nil, core.ErrNotAvailable
	}
	item, err := r.catalog.Item(ctx, key)
	if err != nil || item.Title.Audio == nil || item.Title.Audio.Chapter == nil || !item.Playable {
		return nil, core.ErrNotFound
	}
	parent, err := open()
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	marker := *item.Title.Audio.Chapter
	if parent.Duration > 0 && marker.End > parent.Duration && marker.End-parent.Duration <= 2*time.Second {
		marker.End = parent.Duration
	}
	source, err := kindstream.CutAudioChapter(ctx, chapterInput{parent}, r.ffmpegPath(), marker)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r.log.Warn("could not prepare chapter audio", "key", key, "err", err)
		return nil, core.ErrNotAvailable
	}
	release := parent.Release
	release.Size = source.Size()
	return &frontend.KindMedia{
		ReaderAt: source, Closer: source, Name: source.Name(), MIME: source.MIME(),
		Size: source.Size(), Duration: marker.End - marker.Start, Release: release,
	}, nil
}
