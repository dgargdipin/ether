package plex

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// Plezy (a Flutter/mpv Plex client) builds its track selection from the
// /library/metadata row it already holds: getVideoPlaybackData reuses a
// fresh (5 minute) cached row whenever every Part carries Stream, exists
// and accessible, and its subtitle selection trusts only the server's
// selected stream. A cold episode's detail row is estimated — invented
// audio, no subtitles — so first play started with subtitles off, and the
// real tracks the playback probe found seconds later were never re-read
// (#618). Two changes, both scoped to Plezy:
//
//   - A pre-probe (estimated) Part does not claim completeness: file
//     availability leaves exists/accessible unset for it, exactly like
//     PMS without a file check, so Plezy rejects its cached row at Play
//     and re-fetches. Missing flags still read as playable in Plezy
//     (isPlayable is accessible != false && exists != false).
//   - A re-fetch at Play admits preparation under the same identity the
//     file request will use and can wait for the selected file’s headers.

const (
	// plezyPlayProbeWait bounds the preparation call on older playback hosts.
	plezyPlayProbeWait = 4 * time.Second
	// plezyVersionProbeWait bounds parallel header probes on free-source
	// non-Auto versions during a Plezy play-time metadata read (#678).
	plezyVersionProbeWait = 4 * time.Second
	// plezyReaskMinAge separates Plezy's detail-open burst (three
	// /library/metadata/<id> fetches within ~1 s while browsing) from
	// the later play-time re-ask. Burst fetches inside this window are
	// browsing and never wait, and the arm survives the burst.
	plezyReaskMinAge = 2500 * time.Millisecond
	// plezyReaskTTL is how long a served incomplete row arms the
	// play-intent re-fetch. It comfortably covers Plezy's 5-minute
	// fresh-cache window.
	plezyReaskTTL     = 15 * time.Minute
	plezyReaskMaxRows = 512
)

// plezyClient identifies Plezy by its X-Plex-Product. The change is
// scoped to it: other clients re-read metadata around playback, or are
// already served a probed detail page (Bedrock), and keep today's
// wire shape untouched.
func plezyClient(pr *Request) bool {
	return pr != nil && strings.EqualFold(strings.TrimSpace(pr.Product), "Plezy")
}

type plezyReaskKey struct {
	userID   int64
	clientID string
	key      frontend.RatingKey
}

// plezyReaskStore remembers which Plezy clients were served an
// incomplete (pre-probe) detail row, so their later identical fetch at
// Play can be recognised as the play-time re-ask without catching the
// detail screen's initial burst.
type plezyReaskStore struct {
	mu   sync.Mutex
	rows map[plezyReaskKey]time.Time
}

// checkOrArm records an arming fetch for k when none is active, or
// classifies a follow-up fetch against the existing arm. It returns
// true only when k was armed at least plezyReaskMinAge ago (and within
// plezyReaskTTL): that follow-up is the play-time re-ask. Burst fetches
// inside plezyReaskMinAge return false without consuming or resetting
// the arm, so the arm survives the detail-open burst. An armed entry
// stays armed until it expires or forget is called, so a re-ask whose
// probe misses the wait budget still arms the next retry.
func (st *plezyReaskStore) checkOrArm(k plezyReaskKey, now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.rows == nil {
		st.rows = map[plezyReaskKey]time.Time{}
	}
	if at, ok := st.rows[k]; ok {
		age := now.Sub(at)
		if age >= 0 && age <= plezyReaskTTL {
			return age >= plezyReaskMinAge
		}
		delete(st.rows, k)
	}
	if len(st.rows) >= plezyReaskMaxRows {
		for row, at := range st.rows {
			if age := now.Sub(at); age < 0 || age > plezyReaskTTL {
				delete(st.rows, row)
			}
		}
		if len(st.rows) >= plezyReaskMaxRows {
			return false // full of fresh rows: skip arming rather than grow
		}
	}
	st.rows[k] = now
	return false
}

func (st *plezyReaskStore) isArmedReady(k plezyReaskKey, now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	at, ok := st.rows[k]
	if !ok {
		return false
	}
	age := now.Sub(at)
	if age < 0 || age > plezyReaskTTL {
		delete(st.rows, k)
		return false
	}
	return age >= plezyReaskMinAge
}

func (st *plezyReaskStore) armIfIdle(k plezyReaskKey, now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.rows == nil {
		st.rows = map[plezyReaskKey]time.Time{}
	}
	if at, ok := st.rows[k]; ok {
		age := now.Sub(at)
		if age >= 0 && age <= plezyReaskTTL {
			return
		}
		delete(st.rows, k)
	}
	if len(st.rows) >= plezyReaskMaxRows {
		for row, at := range st.rows {
			if age := now.Sub(at); age < 0 || age > plezyReaskTTL {
				delete(st.rows, row)
			}
		}
		if len(st.rows) >= plezyReaskMaxRows {
			return
		}
	}
	st.rows[k] = now
}

func (st *plezyReaskStore) forget(k plezyReaskKey) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.rows, k)
}

// plezyFirstPlay runs on a single-item metadata read for a playable
// title. Nothing happens unless the client is Plezy asking with file
// checks. A play-time re-ask can wait for headers from an opened source.
func (s *Server) plezyFirstPlay(ctx, reqCtx context.Context, pr *Request, t *frontend.Title, q url.Values, rawQuery string) {
	if pr == nil || pr.User == nil || t == nil || !plezyClient(pr) || libraryToolClient(pr) {
		return
	}
	if !metadataOptionOn(q.Get("checkFiles")) && !metadataOptionOn(q.Get("asyncCheckFiles")) && !metadataOptionOn(q.Get("checkFileAvailability")) {
		return
	}
	k := plezyReaskKey{userID: pr.User.ID, clientID: pr.ClientID, key: t.Key}
	_, _, exact := s.mediaInfoWithSource(ctx, pr, t)
	// Plezy's playback fetch (getVideoPlaybackData) is the only Plezy read
	// that puts includeMarkers before includeChapters; every browsing read
	// (detail screen, season-row focus header, shared row, extras) puts
	// includeChapters first. Plezy on Android and Android TV has no episode
	// detail page: a season row plays its episode directly, and its single
	// play-time fetch is that title's first. That shape is play intent on
	// its own, with no arming fetch before it.
	play := plezyPlaybackFetch(rawQuery)
	if play && exact {
		exact = s.playTracksKnown(ctx, pr, t)
	}
	if exact && !play {
		if !s.plezyReasks.isArmedReady(k, s.now()) {
			return
		}
		play = true
	}
	if !play && !s.plezyReasks.checkOrArm(k, s.now()) {
		// Initial detail open or follow-up burst fetch inside
		// plezyReaskMinAge: never wait; this response goes out
		// incomplete (see projectFileAvailability) while keeping
		// the arm intact for the play-time re-ask.
		return
	}
	if reqCtx == nil {
		reqCtx = ctx
	}
	caps := s.clientCapsForKey(pr, t.Key)
	var autoProbe func(context.Context) error
	if !exact {
		autoProbe = func(c context.Context) error {
			switch prober := s.playback().(type) {
			case plexPlayHeaderProber:
				return prober.ProbePlexPlayHeaders(frontend.WithExplicitPlay(c), pr.User, t.Key, caps, "", true)
			case frontend.PlayMetadataProber:
				return prober.ProbePlayMetadata(c, pr.User, t.Key, caps)
			case frontend.MetadataProber:
				return prober.ProbeMetadata(c, pr.User, t.Key, caps)
			}
			return nil
		}
	}
	probeCtx, cancel := context.WithTimeout(reqCtx, plezyPlayProbeWait)
	defer cancel()
	s.runPlayIntentProbes(probeCtx, pr, t, autoProbe, plezyPlayProbeWait, plezyVersionProbeWait)
	if _, _, exact := s.mediaInfoWithSource(ctx, pr, t); exact {
		s.plezyReasks.forget(k)
	}
}

// Version headers run in parallel from ready offers. The response waits
// for them only when the selected source already has tracks to render.
func (s *Server) runPlayIntentProbes(ctx context.Context, pr *Request, t *frontend.Title, autoProbe func(context.Context) error, versionWait, versionTail time.Duration) {
	vhp, hasVersionProber := s.playback().(frontend.VersionHeaderProber)
	if !hasVersionProber {
		if autoProbe == nil || autoProbe(ctx) == nil {
			pr.playIntentVersionKey = t.Key
		}
		return
	}
	versionCtx, cancel := context.WithTimeout(ctx, versionWait)
	defer cancel()
	user, caps := pr.User, s.clientCapsForKey(pr, t.Key)
	if autoProbe == nil {
		pr.playIntentVersionKey = t.Key
		tailCtx, cancelTail := context.WithTimeout(versionCtx, versionTail)
		defer cancelTail()
		_ = vhp.ProbeVersionHeaders(frontend.WithoutLocalResponse(tailCtx), user, t.Key, caps)
		return
	}
	autoDone := make(chan struct{})
	versionDone := make(chan struct{})
	go func() {
		defer close(versionDone)
		// Reuse the Auto search's published candidates while the selected
		// file is being probed. The version prober only opens ready sources.
		searchCtx := frontend.WithVersionProbeSearchWait(frontend.WithoutLocalResponse(versionCtx), autoDone)
		_ = vhp.ProbeVersionHeaders(searchCtx, user, t.Key, caps)
	}()
	err := autoProbe(ctx)
	close(autoDone)
	if err != nil || ctx.Err() != nil {
		return
	}
	pr.playIntentVersionKey = t.Key
	if versionCtx.Err() != nil {
		return
	}
	timer := time.NewTimer(versionTail)
	defer timer.Stop()
	select {
	case <-versionDone:
	case <-versionCtx.Done():
	case <-timer.C:
	}
}

// plezyPartProbed reports whether a rendered Part's streams come from a
// real probe rather than the pre-probe estimate. Stream bindings carry
// the estimate flag of the info they were rendered from; when no
// binding resolves (a render without issued streams), the title's
// session/resumed/warm probe decides.
func (s *Server) plezyPartProbed(ctx context.Context, pr *Request, part *model.Part) bool {
	resolved := false
	for _, st := range part.Stream {
		if st.ID == 0 {
			continue
		}
		binding, err := s.resolveIssuedStream(ctx, pr.User, pr.ClientID, st.ID)
		if err != nil {
			continue
		}
		if binding.Estimated {
			return false
		}
		resolved = true
	}
	if resolved {
		return true
	}
	key, _, ok := s.partTitle(part.ID)
	if !ok || pr.User == nil || s.playback() == nil {
		return false
	}
	if ps, ok := s.playback().SessionFor(pr.User.ID, pr.ClientID, key); ok && ps != nil && !ps.Info.Estimated && len(ps.Info.Streams) > 0 {
		return true
	}
	caps := s.clientCapsForKey(pr, key)
	if src, ok := s.playback().(resumedTrackSource); ok {
		if info, releaseID, ok := src.ResumedTracks(ctx, pr.User, key, caps); ok && releaseID != "" && !info.Estimated && len(info.Streams) > 0 {
			return true
		}
	}
	if wp, ok := s.playback().(frontend.WarmProber); ok {
		if _, warm := wp.WarmProbeInfo(pr.User, caps, key); warm {
			return true
		}
	}
	return false
}

// plezyPlaybackFetch reports whether a /library/metadata/<id> query has the
// shape of Plezy's playback-metadata read (Plezy 2.24-2.26 getVideoPlaybackData:
// includeMarkers, includeChapters, checkFiles, includeStreams, in that order).
// Plezy serialises query parameters in insertion order, and no browsing read
// it makes lists includeMarkers first. Season-row focus fetches use the
// browsing shape, so focus never waits.
func plezyPlaybackFetch(rawQuery string) bool {
	markers := strings.Index(rawQuery, "includeMarkers=1")
	chapters := strings.Index(rawQuery, "includeChapters=1")
	return markers >= 0 && chapters > markers && strings.Contains(rawQuery, "checkFiles=1") && strings.Contains(rawQuery, "includeStreams=1")
}
