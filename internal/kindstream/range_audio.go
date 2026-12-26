package kindstream

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

type rangeAudioSource struct {
	*windowedReadAhead
	http *HTTPReaderAt
	info *core.MediaInfo
}

func startRangeAudio(ctx context.Context, hr *HTTPReaderAt, src core.PlayableSource) ByteSource {
	selection, ok := core.PlaybackSourceDecision(ctx)
	if !ok || !selection.Options.DirectPlay || core.IsBackgroundAnalysis(ctx) || hr.Size() > 2<<30 {
		return hr
	}

	var info *core.MediaInfo
	if hr.sizeVerified {
		info = verifiedFLAC(src, hr.SniffBytes(), hr.Size())
	}
	if info == nil && !strings.HasPrefix(hr.MIME(), "audio/") {
		return hr
	}

	w := newWindowedReadAhead(hr, WindowedReadAheadMin, WindowedReadAheadMax, windowedIdleTTL, nil).(*windowedReadAhead)
	w.prime()
	return &rangeAudioSource{windowedReadAhead: w, http: hr, info: info}
}

func (s *rangeAudioSource) ReadAt(p []byte, off int64) (int, error) {
	return s.ReadAtContext(context.Background(), p, off)
}

func (s *rangeAudioSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if off >= 0 && int64(len(p)) <= int64(len(s.http.SniffBytes()))-off {
		return s.http.ReadAtContext(ctx, p, off)
	}
	return s.windowedReadAhead.ReadAtContext(ctx, p, off)
}

func (s *rangeAudioSource) ReadAtConcurrentContext(ctx context.Context, p []byte, off int64) (int, error) {
	return s.ReadAtContext(ctx, p, off)
}

// VerifiedPluginAudio reports facts checked against the bytes of this open.
// Only range readers with a complete, recognized audio header can supply them.
func VerifiedPluginAudio(src ByteSource) *core.MediaInfo {
	for src != nil {
		switch s := src.(type) {
		case *rangeAudioSource:
			if s.info != nil {
				info := core.CloneMediaInfo(*s.info)
				return &info
			}
			return nil
		case interface{ UnwrapByteSource() ByteSource }:
			src = s.UnwrapByteSource()
		default:
			return nil
		}
	}
	return nil
}
