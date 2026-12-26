package prerolls

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Plex apps refuse an item whose Media/Part carry no analysis ("the server
// hasn't analyzed it yet", #1691), so a pre-roll is described like any
// analyzed PMS item: the streams of its converted file. Conversion probes
// that file before it is published, and publication stores the description
// with the clip (media_json). A play queue only reads it; nothing on a
// request path probes a clip.
//
// A clip published before the description was stored is described by
// describeStored, once the server listens. Until then the clip is described
// by what conversion guarantees (frontend.PrerollMediaInfo).

// encodeClipMedia is the stored description of a probe of a converted clip,
// "" when the probe has no video. It keeps the facts a client is told about;
// the keyframe index, copy timeline and chapters are playback-only.
func encodeClipMedia(info *core.MediaInfo) string {
	if info == nil || info.Video() == nil {
		return ""
	}
	out := *info
	out.Keyframes, out.KeyframesSource, out.CopyTimeline = nil, "", nil
	out.Chapters, out.ChaptersProbed = nil, false
	out.StartupMedia = core.MediaByteSpan{}
	out.Streams = slices.Clone(info.Streams)
	b, err := json.Marshal(out)
	if err != nil {
		return ""
	}
	return string(b)
}

// decodeClipMedia reads a stored description; nil when there is none.
func decodeClipMedia(stored string) *core.MediaInfo {
	if stored == "" {
		return nil
	}
	var info core.MediaInfo
	if json.Unmarshal([]byte(stored), &info) != nil || info.Video() == nil {
		return nil
	}
	return &info
}

// describeBatch bounds how many clips one read of the backfill returns.
const describeBatch = 50

// describeStored describes the ready clips on this node that were published
// before descriptions were stored. It runs in the service's background loop,
// which starts after the server listens. Each clip is probed outside any
// transaction; its description is written by one online-work step, behind
// every foreground writer. Progress is the stored column itself: a clip
// described, reconverted or deleted is not selected again, and a restart
// picks up whatever is left. A clip whose probe fails keeps the description
// conversion guarantees and is tried again at the next start.
func (s *Service) describeStored(ctx context.Context) {
	if s.conv == nil {
		return
	}
	var after int64
	for ctx.Err() == nil {
		batch, err := s.loadPrerolls(ctx, `SELECT `+prerollCols+` FROM prerolls
			WHERE video_state=? AND media_json='' AND seq>? ORDER BY seq LIMIT ?`, StateReady, after, describeBatch)
		if err != nil {
			if ctx.Err() == nil {
				s.log.Warn("list pre-rolls to describe", "err", err)
			}
			return
		}
		if len(batch) == 0 {
			return
		}
		for _, p := range batch {
			after = p.seq
			if ctx.Err() != nil {
				return
			}
			// Another node's clip is described by that node.
			if !s.localReady(p) {
				continue
			}
			path := s.artifact(p, ".mp4")
			pctx, cancel := context.WithTimeout(ctx, time.Minute)
			info, err := s.conv.Probe(pctx, path)
			cancel()
			media := ""
			if err == nil {
				media = encodeClipMedia(info)
			}
			if media == "" {
				if ctx.Err() == nil {
					s.log.Debug("describe pre-roll clip", "preroll", p.seq, "err", err)
				}
				continue
			}
			store.SubmitOnlineWork(s.db, "prerolls/describe/"+strconv.FormatInt(p.seq, 10), describeStep(p, media))
		}
	}
}

// describeStep stores media for p's current conversion. A clip reconverted
// or described since the probe is left as it is.
func describeStep(p Preroll, media string) store.OnlineStep {
	return func(ctx context.Context, tx *sql.Tx) (bool, error) {
		_, err := tx.ExecContext(ctx, `UPDATE prerolls SET media_json=?
			WHERE seq=? AND video_state=? AND video_generation=? AND media_json=''`,
			media, p.seq, StateReady, p.generation)
		return err == nil, err
	}
}
