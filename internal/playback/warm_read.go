package playback

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

type warmMetadataSource struct {
	core.MediaSource
	ctx context.Context
	gen *generation
}

func warmFillSource(ctx context.Context, g *generation) core.MediaSource {
	if !core.IsWarmExtras(ctx) {
		return g.src
	}
	return warmMetadataSource{MediaSource: g.src, ctx: ctx, gen: g}
}

func (s warmMetadataSource) ReadAt(p []byte, off int64) (int, error) {
	return s.ReadMetadataAtContext(s.ctx, p, off)
}

func (s warmMetadataSource) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if r, ok := s.MediaSource.(core.PrefetchReaderAt); ok {
		return r.ReadAtPrefetchContext(ctx, p, off)
	}
	if r, ok := s.MediaSource.(core.MetadataReaderAt); ok {
		return r.ReadMetadataAtContext(ctx, p, off)
	}
	if r, ok := s.MediaSource.(core.ContextReaderAt); ok {
		return r.ReadAtContext(ctx, p, off)
	}
	// Legacy readers cannot be interrupted. Hold their source and buffer
	// until the read finishes, while releasing the optional caller on cancel.
	if !s.gen.acquire() {
		return 0, core.ErrSourceUnavailable
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	buf := make([]byte, len(p))
	go func() {
		defer s.gen.release()
		if err := ctx.Err(); err != nil {
			done <- result{err: err}
			return
		}
		n, err := s.MediaSource.ReadAt(buf, off)
		done <- result{n: n, err: err}
	}()
	select {
	case r := <-done:
		copy(p, buf[:r.n])
		return r.n, r.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}
