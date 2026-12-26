package plex

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

const (
	titlePageDelay      = 2 * time.Second
	titlePageSearchGap  = 10 * time.Second
	titlePageFactsTTL   = 5 * time.Minute
	titlePageMissTTL    = 30 * time.Second
	maxTitlePageDevices = 1024
)

type titlePageSource interface {
	LookupTitlePage(context.Context, frontend.ResolveRequest, bool) (frontend.MediaInfo, bool)
}

type titlePageDevice struct {
	viewer int64
	device string
}

type titlePageLookup struct {
	order     uint64
	title     frontend.RatingKey
	searchAll bool
	cancel    context.CancelFunc
	expires   time.Time
	info      frontend.MediaInfo
}

type titlePageLookups struct {
	order      atomic.Uint64
	mu         sync.Mutex
	closed     bool
	pages      map[titlePageDevice]*titlePageLookup
	nextSearch map[int64]time.Time
	// Tests can advance the debounce without waiting for a wall-clock timer.
	wait func(context.Context, time.Duration) bool
}

func waitForTitlePage(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

func titlePageClient(pr *Request) bool {
	if pr == nil || pr.User == nil || pr.User.ID <= 0 || pr.Capability || pr.wireIdentity().ClientID == "" || libraryToolClient(pr) {
		return false
	}
	official := func(name string) bool {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "plex for android", "plex for android (mobile)", "plex for android (tv)", "plex for fire tv",
			"plex for amazon firetv", "plex for ios", "plex for apple tv", "plex for roku", "plex for lg", "plex for samsung",
			"plex for smart tvs", "plex for vizio", "plex for xbox", "plex for playstation",
			"plex for vidaa", "plex for hisense", "plex for playstation 4", "plex for playstation 5",
			"plex for fetch tv", "plex for x1",
			"plex web", "plex desktop", "plex for windows", "plex for mac", "plex for linux", "plex htpc", "plex htpc for mac":
			return true
		}
		return false
	}
	product := pr.wireIdentity().Product
	native := official(product) || strings.EqualFold(strings.TrimSpace(product), "Plex") && plexMobileOrTVBedrockClient(pr)
	return native && (pr.AppName == "" || strings.EqualFold(strings.TrimSpace(pr.AppName), "Plex") || official(pr.AppName))
}

func titlePageOpen(r *http.Request, pr *Request, q url.Values) bool {
	return r.Method == http.MethodGet && titlePageClient(pr) && !pr.HasPage && !pr.excludeMedia &&
		(metadataOptionOn(q.Get("includeExtras")) || metadataOptionOn(q.Get("includeRelated")))
}

func titlePageDeviceFor(pr *Request) titlePageDevice {
	return titlePageDevice{viewer: pr.User.ID, device: pr.wireIdentity().ClientID}
}

func (s *Server) hasOpenTitlePage(pr *Request, key frontend.RatingKey) bool {
	s.titlePages.mu.Lock()
	defer s.titlePages.mu.Unlock()
	page := s.titlePages.pages[titlePageDeviceFor(pr)]
	return page != nil && page.title == key && (page.expires.IsZero() || s.now().Before(page.expires))
}

func (s *Server) scheduleTitlePage(pr *Request, t *frontend.Title, lookup bool, order uint64) {
	source, ok := s.svc().variants.(titlePageSource)
	if !ok {
		return
	}
	device := titlePageDeviceFor(pr)
	searchAll := s.cfg().Resolver.SearchAllOnTitleOpen
	state := &s.titlePages
	now := s.now()
	state.mu.Lock()
	if state.closed || s.ctx.Err() != nil {
		state.mu.Unlock()
		return
	}
	if prev := state.pages[device]; prev != nil {
		if prev.order > order {
			state.mu.Unlock()
			return
		}
		if lookup && prev.title == t.Key && prev.searchAll == searchAll &&
			(prev.expires.IsZero() || now.Before(prev.expires)) {
			prev.order = order
			state.mu.Unlock()
			return
		}
		prev.cancel()
		delete(state.pages, device)
	}
	for key, page := range state.pages {
		if !page.expires.IsZero() && !now.Before(page.expires) {
			delete(state.pages, key)
		}
	}
	if len(state.pages) >= maxTitlePageDevices {
		state.mu.Unlock()
		return
	}
	if state.pages == nil {
		state.pages = make(map[titlePageDevice]*titlePageLookup)
	}
	ctx, cancel := context.WithCancel(s.ctx)
	page := &titlePageLookup{order: order, title: t.Key, searchAll: searchAll, cancel: cancel}
	state.pages[device] = page
	if !lookup {
		page.expires = now.Add(titlePageMissTTL)
		cancel()
		state.mu.Unlock()
		return
	}
	s.wg.Add(1)
	wait := state.wait
	state.mu.Unlock()
	if wait == nil {
		wait = waitForTitlePage
	}
	viewer := *pr.User
	title := *t
	caps := s.clientCapsForKey(pr, t.Key)
	go func() {
		defer s.wg.Done()
		defer cancel()
		if !wait(ctx, titlePageDelay) || ctx.Err() != nil {
			return
		}
		if searchAll && !s.waitForTitlePageSearch(ctx, device.viewer, wait) {
			return
		}
		lookupCtx, stop := context.WithTimeout(ctx, 45*time.Second)
		var info frontend.MediaInfo
		var found bool
		if lookupCtx.Err() == nil && searchAll == s.cfg().Resolver.SearchAllOnTitleOpen {
			info, found = source.LookupTitlePage(lookupCtx, frontend.ResolveRequest{Title: &title, User: &viewer, Client: caps}, searchAll)
		}
		finished := lookupCtx.Err() == nil
		stop()
		state.mu.Lock()
		if state.pages[device] != page || ctx.Err() != nil {
			state.mu.Unlock()
			return
		}
		page.expires = s.now().Add(titlePageMissTTL)
		if found && finished {
			page.info = info
			page.expires = s.now().Add(titlePageFactsTTL)
		}
		state.mu.Unlock()
		if found && finished && ctx.Err() == nil {
			s.notifyDetailMedia(title.Key, title.Type, title.Title, viewer.ID)
		}
	}()
}

func (s *Server) waitForTitlePageSearch(ctx context.Context, viewer int64, wait func(context.Context, time.Duration) bool) bool {
	state := &s.titlePages
	for ctx.Err() == nil {
		now := s.now()
		state.mu.Lock()
		delay := state.nextSearch[viewer].Sub(now)
		if delay <= 0 && ctx.Err() == nil {
			for id, next := range state.nextSearch {
				if !now.Before(next) {
					delete(state.nextSearch, id)
				}
			}
			if state.nextSearch == nil {
				state.nextSearch = make(map[int64]time.Time)
			}
			state.nextSearch[viewer] = now.Add(titlePageSearchGap)
			state.mu.Unlock()
			return true
		}
		state.mu.Unlock()
		if !wait(ctx, delay) {
			return false
		}
	}
	return false
}

// Apply only the facts shown on the page. The issued Media, Part and stream
// identities still refer to the regular Auto choice.
func (s *Server) projectTitlePageFacts(pr *Request, t *frontend.Title, md *model.Metadata) {
	if len(md.Media) == 0 || pr.detailTracksKnown || pr.playbackMetadata || pr.playIntentVersionKey == t.Key {
		return
	}
	s.titlePages.mu.Lock()
	page := s.titlePages.pages[titlePageDeviceFor(pr)]
	var info frontend.MediaInfo
	if page != nil && page.title == t.Key && page.searchAll == s.cfg().Resolver.SearchAllOnTitleOpen && s.now().Before(page.expires) {
		info = page.info
	}
	s.titlePages.mu.Unlock()
	if len(info.Streams) == 0 {
		return
	}
	facts := buildFileMedia(t, info, 1, "")
	media := &md.Media[0]
	if facts.Height > 0 {
		media.Width, media.Height, media.VideoResolution, media.AspectRatio = facts.Width, facts.Height, facts.VideoResolution, facts.AspectRatio
	}
	if facts.VideoCodec != "" {
		media.VideoCodec = facts.VideoCodec
	}
	if facts.AudioCodec != "" {
		media.AudioCodec, media.AudioChannels, media.AudioProfile = facts.AudioCodec, facts.AudioChannels, facts.AudioProfile
	}
	if len(media.Part) == 0 {
		return
	}
	audio := pickAudio(info, s.audioLanguages(pr.User))
	audioShown := false
	video := info.Video()
	for i := range media.Part[0].Stream {
		stream := &media.Part[0].Stream[i]
		switch stream.StreamType {
		case 1:
			if video != nil && video.Height > 0 {
				stream.Width, stream.Height, stream.BitDepth = video.Width, video.Height, video.BitDepth
				stream.ColorSpace, stream.ColorPrimaries, stream.ColorTrc = video.ColorSpace, video.ColorPrimaries, video.ColorTransfer
				stream.DOVIPresent, stream.DOVIProfile = boolPtrIf(video.DolbyVision), video.DolbyVisionProfile
				if video.DolbyVisionCompatibilityID > 0 {
					stream.DOVIBLCompatID = model.Ptr(video.DolbyVisionCompatibilityID)
				} else {
					stream.DOVIBLCompatID = nil
				}
				stream.DisplayTitle = videoDisplayTitle(*video)
				stream.ExtendedDisplayTitle = extendedTitle(*video, stream.DisplayTitle, plexCodec(video.Codec))
			}
		case 2:
			// Page hints can come from a different ranked release. Keep
			// Android's Auto choice until a file supplies its tracks.
			if s.androidTrackPicker(pr) && (info.Estimated || info.StreamListIncomplete) {
				continue
			}
			if !audioShown && audio >= 0 && audio < len(info.Streams) && info.Streams[audio].Codec != "" {
				audioShown = true
				track := info.Streams[audio]
				stream.Codec, stream.Channels = plexCodec(track.Codec), track.Channels
				stream.DisplayTitle = audioDisplayTitle(track)
				stream.ExtendedDisplayTitle = extendedTitle(track, stream.DisplayTitle, stream.Codec)
			}
		}
	}
}
