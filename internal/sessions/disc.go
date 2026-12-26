package sessions

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/dvd"
	"github.com/braedonsaunders/ether/internal/disc/hdmv"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/iso"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const (
	// Disc menu backgrounds are looping/decorative plates behind interactive
	// overlays and never need 4K HDR or high-bitrate UHD remuxes that can
	// overwhelm constrained TV decoders (e.g. hardware VBS buffer limits).
	discMenuMaxWidth       = 1920
	discMenuMaxHeight      = 1080
	discMenuMaxBitrateKbps = 20000

	discMenuStillCacheMaxEntries = 64
	discMenuStillCacheMaxBytes   = 16 << 20
	discPreparationTimeout       = 3 * time.Minute
)

func discPreparationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, discPreparationTimeout)
}

type discOpenKey struct{}
type discSelectionKey struct{}
type discAudioOnlyKey struct{}
type discInfoObserverKey struct{}

type discOpenAttempt struct {
	capture  func(*core.PlaySession) error
	excluded []string
	release  string
	expected string
}

var errDiscSourceCaptured = errors.New("disc source captured")

type discStillExtractor interface {
	ExtractStill(ctx context.Context, inputURL string, info core.MediaInfo, start time.Duration, maxWidth, maxHeight int) (contentType string, data []byte, err error)
}

type discTargetKey struct {
	playlist int
	dvdVTS   int
	dvdMenu  bool
	dvdFirst uint32
	dvdLast  uint32
}

func makeDiscTargetKey(target disc.PlaybackTarget) discTargetKey {
	k := discTargetKey{playlist: -1}
	if target.Playlist != nil {
		k.playlist = *target.Playlist
	}
	if target.DVD != nil {
		k.dvdVTS = target.DVD.VTS
		k.dvdMenu = target.DVD.Menu
		k.dvdFirst = target.DVD.FirstSector
		k.dvdLast = target.DVD.LastSector
	}
	return k
}

type discMenuStillKey struct {
	releaseID string
	target    discTargetKey
	startDeci int64
	maxWidth  int
	maxHeight int
}

type discMenuStill struct {
	contentType string
	data        []byte
	at          time.Time
}

type discMenuStillCall struct {
	done        chan struct{}
	contentType string
	data        []byte
	err         error
}

const discPrewarmTTL = 3 * time.Minute

type discPrewarm struct {
	request frontend.PlanRequest
	start   string
	source  frontend.DiscSource
	timer   *time.Timer
	cancel  context.CancelFunc
}

// OpenDisc uses the ordinary catalogue playback authorization and release
// selection, then retains the selected disc without opening a player.
func (b *Broker) OpenDisc(ctx, lifetime context.Context, req frontend.PlanRequest, start string) (frontend.DiscSource, error) {
	if !b.discPrewarmAllowed("") {
		return frontend.DiscSource{}, disc.ErrUnsupported
	}
	if warm, ok := b.takeDiscPrewarm(req, start); ok {
		return warm, nil
	}
	return b.openDiscCold(ctx, lifetime, req, start)
}

func (b *Broker) openDiscCold(ctx, lifetime context.Context, req frontend.PlanRequest, start string) (frontend.DiscSource, error) {
	return b.openDiscColdExcluding(ctx, lifetime, req, start, nil)
}

func (b *Broker) openDiscColdExcluding(ctx, lifetime context.Context, req frontend.PlanRequest, start string, excluded []string) (frontend.DiscSource, error) {
	if req.Protocol != "vela" || req.Item == 0 || b.isKindKey(req.Item) {
		return frontend.DiscSource{}, disc.ErrUnsupported
	}
	var media core.DiscMedia
	var format disc.DiscFormat
	var discReleaseID string
	var preparedSource core.MediaSource
	var preparedInfo core.MediaInfo
	var attempt *discOpenAttempt
	var operationCtx context.Context
	authorizeBDJ := func() error {
		caps := req.Caps
		b.stampViewerTranscoding(req.Viewer, &caps)
		if b.videoOff(caps) {
			return frontend.ErrVideoTranscodingDisabled
		}
		return nil
	}
	capture := func(ps *core.PlaySession) error {
		src, ok := ps.Source.(core.DiscMediaSource)
		if !ok {
			return disc.ErrUnsupported
		}
		var err error
		media, err = src.OpenDisc(operationCtx, lifetime)
		if err != nil {
			return err
		}
		if m, ok := ps.Source.(interface{ DiscMenus() iso.Menus }); ok {
			format = m.DiscMenus().Engine(start)
		}
		discReleaseID = ps.SourceReleaseID()
		if format == disc.BDJ {
			if err := authorizeBDJ(); err != nil {
				_ = media.Close()
				return err
			}
		}
		if format == "" {
			_ = media.Close()
			return disc.ErrUnsupported
		}
		if attempt != nil && attempt.expected != "" && !discFormatMatchesOffer(format, attempt.expected) {
			_ = media.Close()
			return fmt.Errorf("disc format %s does not match selected %s offer: %w", format, attempt.expected, disc.ErrUnsupported)
		}
		preparedSource, preparedInfo = ps.Source, core.CloneMediaInfo(ps.Info)
		media = b.discCache.Wrap(media, discReleaseID)
		if format == disc.BDJ && b.bdjImagesMissing(operationCtx, media, discReleaseID) {
			_ = media.Close()
			return disc.ErrMenuResourcesMissing
		}

		b.rememberDiscTitle(req.Viewer.ID, req.Item, ps)
		return errDiscSourceCaptured
	}
	attempt = &discOpenAttempt{capture: capture, excluded: slices.Clone(excluded)}
	openCtx, cancel := discPreparationContext(ctx)
	defer cancel()
	operationCtx = openCtx
	explicitDisc := req.Version != "" || req.ResolvedRelease != ""
	var lastErr, resourcesErr error
	attempted := 0
	for tries := 0; tries < 3; tries++ {
		media, format, discReleaseID = nil, "", ""
		attempt.release, attempt.expected = "", ""
		planCtx := core.WithDiscNavigation(openCtx)
		if !core.DiscPrewarm(planCtx) {
			planCtx = core.WithExplicitPlay(planCtx)
		}
		_, err := b.plan(context.WithValue(planCtx, discOpenKey{}, attempt), req, false)
		attempted = tries + 1
		if errors.Is(err, errDiscSourceCaptured) {
			lastErr = nil
			break
		}
		lastErr = err
		_, _, seconds := frontend.PlaybackPending(err)
		if attempt.release != "" && (seconds > 0 || errors.Is(err, core.ErrSourceUnavailable) ||
			errors.Is(err, core.ErrVersionUnavailable) || errors.Is(err, core.ErrNotAvailable) ||
			errors.Is(err, disc.ErrUnsupported) || errors.Is(err, disc.ErrMenuResourcesMissing)) {
			b.forgetDiscOffer(req.Viewer.ID, req.Item, attempt.release)
		}
		if seconds > 0 {
			return frontend.DiscSource{}, err
		}
		if errors.Is(err, disc.ErrMenuResourcesMissing) {
			resourcesErr = err
		}
		if explicitDisc || attempt.release == "" || openCtx.Err() != nil {
			break
		}
		attempt.excluded = append(attempt.excluded, attempt.release)
		// An opaque version handle is authoritative for the first attempt only.
		// Once that concrete disc fails, continue with the next ranked authored
		// disc instead of resolving the same handle again or falling back to video.
		req.Version, req.ResolvedRelease = "", ""
		req.Intent.ExactVersion = false
	}
	if lastErr != nil {
		// A later candidate's failure must not hide why the menu disc was
		// skipped: the client then offers the film instead of an empty menu.
		if resourcesErr != nil && lastErr != resourcesErr && openCtx.Err() == nil {
			lastErr = errors.Join(resourcesErr, lastErr)
		}
		if openCtx.Err() != nil && !errors.Is(lastErr, context.Canceled) && !errors.Is(lastErr, context.DeadlineExceeded) {
			lastErr = errors.Join(lastErr, openCtx.Err())
		}

		if lastErr == core.ErrNotAvailable || errors.Is(lastErr, core.ErrVersionUnavailable) {
			lastErr = core.ErrSourceUnavailable
		}
		return frontend.DiscSource{}, fmt.Errorf("no disc candidate opened after %d attempt(s): %w", attempted, lastErr)
	}
	var probedMu sync.Mutex
	probedInfo := make(map[discTargetKey]core.MediaInfo)
	rememberProbed := func(target disc.PlaybackTarget, info core.MediaInfo) {
		if info.Video() == nil {
			return
		}
		probedMu.Lock()
		if len(probedInfo) >= 32 {
			clear(probedInfo)
		}
		probedInfo[makeDiscTargetKey(target)] = info
		probedMu.Unlock()
	}
	lookupProbed := func(target disc.PlaybackTarget) (core.MediaInfo, bool) {
		probedMu.Lock()
		info, ok := probedInfo[makeDiscTargetKey(target)]
		probedMu.Unlock()
		return info, ok
	}

	opened := frontend.DiscSource{
		Binding: disc.Binding{
			Format:       format,
			Source:       media,
			AuthorizeBDJ: authorizeBDJ,
			MenuStill: func(ctx context.Context, target disc.PlaybackTarget) (string, []byte, error) {
				maxW, maxH := discMenuStillBounds(req)
				startSec := target.StartSeconds
				if math.IsNaN(startSec) || math.IsInf(startSec, 0) || startSec < 0 {
					startSec = 0
				}
				key := discMenuStillKey{
					releaseID: discReleaseID,
					target:    makeDiscTargetKey(target),
					startDeci: int64(math.Round(startSec * 10)),
					maxWidth:  maxW,
					maxHeight: maxH,
				}
				return b.getOrExtractDiscMenuStill(ctx, key, func(ctx context.Context) (string, []byte, error) {
					return b.extractDiscMenuStill(ctx, media, target, lookupProbed, time.Duration(startSec*float64(time.Second)), maxW, maxH)
				})
			},
			Close: func() { _ = media.Close() },
		},
		Plan: func(ctx context.Context, target disc.PlaybackTarget, position frontend.PlayIntent) (frontend.PlayPlan, error) {
			selected := req
			selected.Version, selected.ResolvedRelease = "", ""
			selected.Intent = position
			menu := target.Menu || (target.DVD != nil && target.DVD.Menu)
			planCtx := core.WithDiscNavigation(ctx)
			if menu {
				selected.Intent.DeclaredCaps = false
				b.stampViewerTranscoding(selected.Viewer, &selected.Caps)
				if target.AudioOnly {
					selected.Intent.OriginalPlayback = nil
					selected.Intent.Options.DirectPlay = false
					selected.Intent.Options.Protocol = core.ProtocolHTTP
					planCtx = context.WithValue(planCtx, discAudioOnlyKey{}, true)
				} else {
					if !b.videoOff(selected.Caps) {
						constrainDiscMenuPlan(&selected)
					}
					planCtx = context.WithValue(planCtx, discInfoObserverKey{}, func(info core.MediaInfo) {
						rememberProbed(target, info)
					})
				}
			}
			planCtx = core.WithDiscProbe(planCtx, func(src core.MediaSource) (core.MediaInfo, bool) {
				if same, ok := preparedSource.(interface{ SameDiscPlayback(core.MediaSource) bool }); ok && same.SameDiscPlayback(src) {
					return preparedInfo, true
				}
				return core.MediaInfo{}, false
			})
			identity := "disc:" + rand.Text()
			selection := core.KindInput{
				SourceID: identity, Exact: true, DeferSupersession: true,
				OpenCandidate: func(ctx context.Context, excluded []string) (core.MediaSource, core.Release, error) {
					if len(excluded) != 0 {
						return nil, core.Release{}, core.ErrNotAvailable
					}
					src, err := media.Select(ctx, target)
					if err != nil {
						return nil, core.Release{}, err
					}
					return src, core.Release{ID: identity, Size: src.Size(), Name: src.Name(), Protocol: core.ProtocolHTTP}, nil
				},
			}
			// A fresh identity keeps every authored cell/playlist out of the
			// ordinary title's prepared-source and resume slots.
			selection.PreferSourceID = identity
			return b.Plan(context.WithValue(planCtx, discSelectionKey{}, selection), selected)
		},
	}
	opened.RequiresBDJ = func() {
		b.markDiscTitleBDJ(req.Viewer.ID, req.Item, discReleaseID)
	}
	if !explicitDisc && discReleaseID != "" {
		nextExcluded := append(slices.Clone(attempt.excluded), discReleaseID)
		nextReq := req
		nextReq.Version, nextReq.ResolvedRelease = "", ""
		nextReq.Intent.ExactVersion = false
		opened.Retry = func(retryCtx, retryLifetime context.Context) (frontend.DiscSource, error) {
			return b.openDiscColdExcluding(retryCtx, retryLifetime, nextReq, start, nextExcluded)
		}
	}
	return opened, nil
}

// PrewarmDisc resolves and retains one exact disc per viewer, then reads and
// parses its navigation metadata at background priority. Normal playback and
// admission remain authoritative: any active or pending broker work suppresses
// speculative preparation, and OpenDisc consumes the retained source directly.
func (b *Broker) PrewarmDisc(req frontend.PlanRequest, start string) {
	if req.Viewer == nil || req.Viewer.ID <= 0 || req.Item == 0 {
		return
	}
	if !b.discPrewarmAllowed("") {
		return
	}
	b.mu.Lock()
	if b.closed || len(b.sessions) != 0 || b.pendingPlans != 0 || len(b.plans) != 0 || b.discPrewarms[req.Viewer.ID] != nil {
		b.mu.Unlock()
		return
	}
	key := versionOfferScope{req.Protocol, req.Viewer.ID, req.Device.ID, req.Version}
	if b.discPrewarmFailures != nil {
		if until, ok := b.discPrewarmFailures.Get(key); ok && b.deps.Now().Before(until) {
			b.mu.Unlock()
			return
		}
	}
	// Reserve the viewer slot before launching so concurrent detail and
	// versions requests cannot create duplicate provider/debrid work.
	reserved := &discPrewarm{request: copyRequest(req), start: start}
	b.discPrewarms[req.Viewer.ID] = reserved
	b.mu.Unlock()
	go b.runDiscPrewarm(reserved)
}

func (b *Broker) runDiscPrewarm(reserved *discPrewarm) {
	req := reserved.request
	timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), discPrewarmTTL)
	ctx, cancel := context.WithCancel(timeoutCtx)
	ctx, _ = core.WithSpeculative(core.WithDiscPrewarm(ctx))
	defer timeoutCancel()
	defer cancel()
	gateDone := make(chan struct{})
	go b.watchDiscPrewarmGate(ctx, cancel, gateDone)
	defer close(gateDone)
	lifetime, lifetimeCancel := context.WithCancel(context.Background())
	source, err := b.openDiscCold(ctx, lifetime, req, reserved.start)
	if err == nil && !b.discPrewarmAllowed(source.Format) {
		err = disc.ErrUnsupported
	}
	if err == nil {
		err = warmDiscNavigation(ctx, source.Format, source.Source)
	}
	if err == nil {
		err = ctx.Err()
	}
	viewer := req.Viewer.ID
	b.mu.Lock()
	current := b.discPrewarms[viewer]
	if err != nil || current != reserved || b.closed {
		if current == reserved {
			delete(b.discPrewarms, viewer)
			if err != nil && !errors.Is(err, context.Canceled) && req.Version != "" {
				if b.discPrewarmFailures == nil {
					b.discPrewarmFailures = lru.New(lru.Options[versionOfferScope, time.Time]{MaxEntries: 4096})
				}
				key := versionOfferScope{req.Protocol, viewer, req.Device.ID, req.Version}
				b.discPrewarmFailures.Add(key, b.deps.Now().Add(time.Minute))
			}
		}
		b.mu.Unlock()
		if source.Close != nil {
			source.Close()
		}
		lifetimeCancel()
		return
	}
	reserved.source = source
	reserved.cancel = lifetimeCancel
	reserved.timer = time.AfterFunc(discPrewarmTTL, func() { b.expireDiscPrewarm(viewer, reserved) })
	b.mu.Unlock()
}

func (b *Broker) discPrewarmAllowed(format disc.DiscFormat) bool {
	return b.deps.DiscPrewarmAllowed == nil || b.deps.DiscPrewarmAllowed(format)
}

func (b *Broker) watchDiscPrewarmGate(ctx context.Context, cancel context.CancelFunc, done <-chan struct{}) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.mu.Lock()
			heavy := len(b.sessions) != 0 || b.pendingPlans > 1 || len(b.plans) > 1
			b.mu.Unlock()
			if !b.discPrewarmAllowed("") || heavy {
				cancel()
				return
			}
		}
	}
}

func (b *Broker) expireDiscPrewarm(viewer int64, warm *discPrewarm) {
	b.mu.Lock()
	if b.discPrewarms[viewer] != warm {
		b.mu.Unlock()
		return
	}
	delete(b.discPrewarms, viewer)
	b.mu.Unlock()
	if warm.source.Close != nil {
		warm.source.Close()
	}
	if warm.cancel != nil {
		warm.cancel()
	}
}

func (b *Broker) takeDiscPrewarm(req frontend.PlanRequest, start string) (frontend.DiscSource, bool) {
	if req.Viewer == nil || !b.discPrewarmAllowed("") {
		return frontend.DiscSource{}, false
	}
	b.mu.Lock()
	warm := b.discPrewarms[req.Viewer.ID]
	if warm == nil || warm.source.Source == nil || warm.start != start ||
		warm.request.Protocol != req.Protocol || warm.request.Device != req.Device ||
		warm.request.Item != req.Item || warm.request.Version != req.Version ||
		warm.request.ResolvedRelease != req.ResolvedRelease || warm.request.ExpectedSourceETag != req.ExpectedSourceETag ||
		!reflect.DeepEqual(warm.request.Caps, req.Caps) {
		b.mu.Unlock()
		return frontend.DiscSource{}, false
	}
	delete(b.discPrewarms, req.Viewer.ID)
	if warm.timer != nil {
		warm.timer.Stop()
	}
	b.mu.Unlock()
	source := warm.source
	closeSource := source.Close
	source.Close = func() {
		if closeSource != nil {
			closeSource()
		}
		if warm.cancel != nil {
			warm.cancel()
		}
	}
	return source, true
}

type discDirReader interface {
	ReadDir(context.Context, string) ([]fs.DirEntry, error)
}

func warmDiscNavigation(ctx context.Context, format disc.DiscFormat, source disc.Source) error {
	if source == nil {
		return disc.ErrUnsupported
	}
	switch format {
	case disc.DVD:
		_, err := dvd.LoadFiles(ctx, func(ctx context.Context, name string) (io.ReadCloser, error) {
			return source.Open(ctx, name)
		})
		return err
	case disc.HDMV, disc.BDJ:
		index, err := readDiscNavigation(ctx, source, "BDMV/index.bdmv", "BDMV/BACKUP/index.bdmv")
		if err != nil {
			return err
		}
		if _, err = hdmv.ParseIndex(index); err != nil {
			return err
		}
		mobj, err := readDiscNavigation(ctx, source, "BDMV/MovieObject.bdmv", "BDMV/BACKUP/MovieObject.bdmv")
		if err != nil {
			return err
		}
		if _, err = hdmv.ParseMovieObjects(mobj); err != nil {
			return err
		}
		// Populate the persistent playlist/BDJO cache, bounded by file count;
		// these directories contain the authored routes the first engine start
		// otherwise discovers serially.
		if dirs, ok := source.(discDirReader); ok {
			for _, dir := range []string{"BDMV/PLAYLIST", "BDMV/BDJO"} {
				entries, _ := dirs.ReadDir(ctx, dir)
				for n, entry := range entries {
					if n >= 256 || entry.IsDir() {
						break
					}
					f, openErr := source.Open(ctx, dir+"/"+entry.Name())
					if openErr == nil {
						_ = f.Close()
					}
				}
			}
		}
		return nil
	default:
		return disc.ErrUnsupported
	}
}

func readDiscNavigation(ctx context.Context, source disc.Source, names ...string) ([]byte, error) {
	var last error
	for _, name := range names {
		f, err := source.Open(ctx, name)
		if err != nil {
			last = err
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(f, 32<<20))
		_ = f.Close()
		if readErr == nil {
			return data, nil
		}
		last = readErr
	}
	return nil, last
}

func discFormatMatchesOffer(actual disc.DiscFormat, offered string) bool {
	switch offered {
	case "dvd":
		return actual == disc.DVD
	case "bluray":
		return actual == disc.HDMV || actual == disc.BDJ
	default:
		return false
	}
}

func audioOnlyMediaInfo(info core.MediaInfo) core.MediaInfo {
	cloned := core.CloneMediaInfo(info)
	streams := make([]core.StreamInfo, 0, len(cloned.Streams))
	for _, s := range cloned.Streams {
		if s.Type == "audio" {
			streams = append(streams, s)
		}
	}
	cloned.Streams = streams
	return cloned
}

func discMenuStillBounds(req frontend.PlanRequest) (int, int) {
	maxH := stricterLimit(stricterLimit(req.Intent.Options.MaxHeight, req.Caps.MaxHeight), stricterLimit(discMenuMaxHeight, req.Intent.Options.ToneMapMaxHeight))
	if maxH <= 0 {
		maxH = discMenuMaxHeight
	}
	maxW := stricterLimit(req.Intent.Options.MaxWidth, discMenuMaxWidth)
	if maxW <= 0 {
		maxW = discMenuMaxWidth
	}
	if maxH < discMenuMaxHeight && maxW == discMenuMaxWidth {
		maxW = maxH * 16 / 9
	}
	return maxW, maxH
}

func (b *Broker) getOrExtractDiscMenuStill(ctx context.Context, key discMenuStillKey, extract func(context.Context) (string, []byte, error)) (string, []byte, error) {
	if !b.discPrewarmAllowed("") {
		return "", nil, disc.ErrUnsupported
	}
	cacheable := key.releaseID != ""
	for range 2 {
		if cacheable {
			b.mu.Lock()
			if entry, ok := b.discMenuStills[key]; ok {
				entry.at = b.deps.Now()
				b.discMenuStills[key] = entry
				data := slices.Clone(entry.data)
				ct := entry.contentType
				b.mu.Unlock()
				return ct, data, nil
			}
			b.mu.Unlock()
			if persisted, ok := b.discCache.Get(key.releaseID, "still", discStillCacheName(key)); ok {
				if split := bytes.IndexByte(persisted, '\n'); split > 0 {
					ct, data := string(persisted[:split]), persisted[split+1:]
					b.mu.Lock()
					b.putDiscMenuStillLocked(key, ct, data)
					b.mu.Unlock()
					return ct, slices.Clone(data), nil
				}
			}
			b.mu.Lock()
			if flight := b.discMenuStillFlight[key]; flight != nil {
				b.mu.Unlock()
				select {
				case <-flight.done:
					if flight.err != nil {
						if errors.Is(flight.err, context.Canceled) && ctx.Err() == nil {
							continue
						}
						return "", nil, flight.err
					}
					return flight.contentType, slices.Clone(flight.data), nil
				case <-ctx.Done():
					return "", nil, ctx.Err()
				}
			}
			flight := &discMenuStillCall{done: make(chan struct{})}
			if b.discMenuStillFlight == nil {
				b.discMenuStillFlight = make(map[discMenuStillKey]*discMenuStillCall)
			}
			b.discMenuStillFlight[key] = flight
			b.mu.Unlock()

			ct, data, err := extract(ctx)
			b.mu.Lock()
			delete(b.discMenuStillFlight, key)
			if err == nil && len(data) > 0 && len(data) <= discMenuStillCacheMaxBytes {
				b.putDiscMenuStillLocked(key, ct, data)
			}
			flight.contentType, flight.data, flight.err = ct, slices.Clone(data), err
			close(flight.done)
			b.mu.Unlock()
			if err == nil && len(data) > 0 && len(data) <= discMenuStillCacheMaxBytes {
				persisted := append(append([]byte(ct), '\n'), data...)
				_ = b.discCache.Put(key.releaseID, "still", discStillCacheName(key), persisted)
			}
			if err != nil {
				return "", nil, err
			}
			return ct, data, nil
		}
		return extract(ctx)
	}
	return "", nil, context.Canceled
}

func discStillCacheName(key discMenuStillKey) string {
	return fmt.Sprintf("%d:%d:%t:%d:%d:%d:%d:%d", key.target.playlist, key.target.dvdVTS, key.target.dvdMenu,
		key.target.dvdFirst, key.target.dvdLast, key.startDeci, key.maxWidth, key.maxHeight)
}

func (b *Broker) putDiscMenuStillLocked(key discMenuStillKey, contentType string, data []byte) {
	if b.discMenuStills == nil {
		b.discMenuStills = make(map[discMenuStillKey]discMenuStill)
	}
	if prev, ok := b.discMenuStills[key]; ok {
		b.discMenuStillBytes -= len(prev.data)
		delete(b.discMenuStills, key)
	}
	for len(b.discMenuStills) >= discMenuStillCacheMaxEntries || b.discMenuStillBytes+len(data) > discMenuStillCacheMaxBytes {
		if len(b.discMenuStills) == 0 {
			break
		}
		var oldestKey discMenuStillKey
		var oldestAt time.Time
		first := true
		for k, entry := range b.discMenuStills {
			if first || entry.at.Before(oldestAt) {
				oldestKey, oldestAt, first = k, entry.at, false
			}
		}
		b.discMenuStillBytes -= len(b.discMenuStills[oldestKey].data)
		delete(b.discMenuStills, oldestKey)
	}
	b.discMenuStills[key] = discMenuStill{contentType: contentType, data: slices.Clone(data), at: b.deps.Now()}
	b.discMenuStillBytes += len(data)
}

func (b *Broker) extractDiscMenuStill(ctx context.Context, media core.DiscMedia, target disc.PlaybackTarget, lookupProbed func(disc.PlaybackTarget) (core.MediaInfo, bool), start time.Duration, maxW, maxH int) (string, []byte, error) {
	extractor, ok := b.deps.Transcoder.(discStillExtractor)
	if !ok {
		return "", nil, disc.ErrUnsupported
	}
	src, err := media.Select(ctx, target)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = src.Close() }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	token := "/" + rand.Text() + "/"
	name := path.Base(src.Name())
	if name == "" || name == "." || name == "/" {
		name = "menu.m2ts"
	}
	wantPath := token + name
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != wantPath {
				http.NotFound(w, r)
				return
			}
			http.ServeContent(w, r, name, time.Time{}, io.NewSectionReader(src, 0, src.Size()))
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	inputURL := "http://" + ln.Addr().String() + wantPath
	info, hasInfo := lookupProbed(target)
	if !hasInfo || info.Video() == nil {
		probed, err := b.deps.Transcoder.Probe(ctx, inputURL)
		if err != nil {
			return "", nil, err
		}
		info = *probed
	}
	return extractor.ExtractStill(ctx, inputURL, info, start, maxW, maxH)
}

// constrainDiscMenuPlan caps interactive disc menu background delivery to a
// universally decodable format (<=1080p SDR, H.264 when supported, bounded
// bitrate) while leaving native <=1080p H.264 SDR menus free to remux.
func constrainDiscMenuPlan(req *frontend.PlanRequest) {
	req.Intent.DeclaredCaps = false
	req.Intent.OriginalPlayback = nil
	if req.Intent.Options.DirectStream {
		req.Intent.Options.DirectPlay = false
	}

	menuHeight := stricterLimit(discMenuMaxHeight, req.Intent.Options.ToneMapMaxHeight)
	req.Intent.Options.MaxWidth = stricterLimit(req.Intent.Options.MaxWidth, discMenuMaxWidth)
	req.Intent.Options.MaxHeight = stricterLimit(req.Intent.Options.MaxHeight, menuHeight)
	req.Intent.Options.ToneMapMaxHeight = stricterLimit(req.Intent.Options.ToneMapMaxHeight, menuHeight)
	req.Intent.Options.MaxBitrateKbps = stricterLimit(req.Intent.Options.MaxBitrateKbps, discMenuMaxBitrateKbps)

	req.Caps.MaxHeight = stricterLimit(req.Caps.MaxHeight, menuHeight)
	req.Caps.MaxBitrateKbps = stricterLimit(req.Caps.MaxBitrateKbps, discMenuMaxBitrateKbps)

	req.Caps.HDR10 = false
	req.Caps.HDRFormats = nil
	req.Caps.ExplicitNoHDR = true
	req.Caps.DolbyVision = false
	req.Caps.DolbyVisionBaseOnly = true
	req.Caps.DVProfiles = nil
	req.Caps.DVProfileVariants = nil
	req.Caps.DVProfilesExplicit = true
	req.Caps.DVProfilesForced = false

	if len(req.Caps.VideoCodecs) == 0 || req.Caps.SupportsVideo("h264") {
		req.Caps.VideoCodecs = []string{"h264"}
		req.Caps.TranscodeVideoCodecs = []string{"h264"}
		req.Caps.Profiles = constrainDiscMenuProfiles(req.Caps.Profiles, "h264")
	}
}

func constrainDiscMenuProfiles(p *core.ClientCapabilityProfiles, videoCodec string) *core.ClientCapabilityProfiles {
	if p == nil {
		return nil
	}
	cp := *p
	if len(p.DirectPlay) > 0 {
		filtered := make([]core.ClientDirectPlayProfile, 0, len(p.DirectPlay))
		matchedVideo := false
		for _, dp := range p.DirectPlay {
			if dp.MediaType != "" && !strings.EqualFold(dp.MediaType, "video") {
				filtered = append(filtered, dp)
				continue
			}
			if len(dp.VideoCodecs) == 0 || profileContains(dp.VideoCodecs, videoCodec) {
				dp.VideoCodecs = []string{videoCodec}
				filtered = append(filtered, dp)
				matchedVideo = true
			}
		}
		if matchedVideo {
			cp.DirectPlay = filtered
		}
	}
	if len(p.Transcoding) > 0 {
		filtered := make([]core.ClientTranscodeProfile, 0, len(p.Transcoding))
		matchedVideo := false
		for _, tp := range p.Transcoding {
			if tp.MediaType != "" && !strings.EqualFold(tp.MediaType, "video") {
				filtered = append(filtered, tp)
				continue
			}
			if len(tp.VideoCodecs) == 0 || profileContains(tp.VideoCodecs, videoCodec) {
				tp.VideoCodecs = []string{videoCodec}
				filtered = append(filtered, tp)
				matchedVideo = true
			}
		}
		if matchedVideo {
			cp.Transcoding = filtered
		}
	}
	return &cp
}

type discTitleKey struct {
	viewer int64
	item   core.RatingKey
}

type discReleaseKey struct {
	viewer  int64
	item    core.RatingKey
	release string
}

type discTitle struct {
	menus   iso.Menus
	copy    core.Release
	release string
	until   time.Time
}

const bdjImagesCacheKind = "bdj-images-v1"

// bdjImagesMissing reports a BD-J release with no drawable image resource.
// The census reads directory listings and archive central directories once
// per release; the persistent disc cache keeps the definitive answer. An
// incomplete census keeps today's behaviour.
func (b *Broker) bdjImagesMissing(ctx context.Context, media core.DiscMedia, release string) bool {
	if cached, ok := b.discCache.Get(release, bdjImagesCacheKind, "BDMV/JAR"); ok && len(cached) == 1 {
		return cached[0] == '0'
	}
	missing, err := disc.BDJImagesMissing(ctx, media)
	if err != nil {
		slog.DebugContext(ctx, "BD-J image census skipped", "release", release, "error", err)
		return false
	}
	answer := []byte{'1'}
	if missing {
		answer[0] = '0'
		slog.InfoContext(ctx, "BD-J menu has no image resources", "release", release, "reason", "menu_resources_missing")
	}
	_ = b.discCache.Put(release, bdjImagesCacheKind, "BDMV/JAR", answer)
	return missing
}

func (b *Broker) rememberDiscTitle(viewer int64, item core.RatingKey, session *core.PlaySession) {
	key := discTitleKey{viewer, item}
	var menus iso.Menus
	if src, ok := session.Source.(interface{ DiscMenus() iso.Menus }); ok {
		menus = src.DiscMenus()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if menus.Format == "" {
		return
	}
	if b.discTitles == nil || len(b.discTitles) >= 4096 {
		b.discTitles = make(map[discTitleKey]discTitle)
	}
	release := session.SourceReleaseID()
	copy := core.Release{ID: release}
	if session.Resolution != nil {
		copy = session.Resolution.Release
	}
	entry := discTitle{menus: menus, copy: copy, release: release, until: b.deps.Now().Add(24 * time.Hour)}
	b.discTitles[key] = entry
	if release != "" {
		if b.discReleaseFacts == nil || len(b.discReleaseFacts) >= 4096 {
			b.discReleaseFacts = make(map[discReleaseKey]discTitle)
		}
		b.discReleaseFacts[discReleaseKey{viewer: viewer, item: item, release: release}] = entry
	}
}

func (b *Broker) markDiscTitleBDJ(viewer int64, item core.RatingKey, release string) {
	key := discTitleKey{viewer, item}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.discBDJ == nil || len(b.discBDJ) >= 4096 {
		b.discBDJ = make(map[discReleaseKey]time.Time)
	}
	b.discBDJ[discReleaseKey{viewer: viewer, item: item, release: release}] = b.deps.Now().Add(24 * time.Hour)
	entry, ok := b.discTitles[key]
	if !ok || entry.release != release {
		return
	}
	entry.menus.FirstPlay = disc.BDJ
	entry.menus.TopMenu = disc.BDJ
	b.discTitles[key] = entry
}

// CachedDisc is a projection of resolved playback facts and performs no I/O.
func (b *Broker) CachedDisc(viewer int64, item frontend.RatingKey) (string, disc.DiscFormat) {
	b.mu.Lock()
	entry := b.discTitles[discTitleKey{viewer, item}]
	bdjUntil := b.discBDJ[discReleaseKey{viewer: viewer, item: item, release: entry.release}]
	b.mu.Unlock()
	if !entry.until.After(b.deps.Now()) {
		return "", ""
	}
	if bdjUntil.After(b.deps.Now()) {
		return "bluray", disc.BDJ
	}
	if entry.menus.TopMenu != "" {
		return entry.menus.Format, entry.menus.TopMenu
	}
	return entry.menus.Format, entry.menus.FirstPlay
}

// CachedDiscCopies supplies the viewer's observed disc releases for a card page.
func (b *Broker) CachedDiscCopies(viewer int64, keys []core.RatingKey) map[core.RatingKey]core.ReleaseVariant {
	now := b.deps.Now()
	out := make(map[core.RatingKey]core.ReleaseVariant)
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, key := range keys {
		entry := b.discTitles[discTitleKey{viewer, key}]
		if entry.release == "" || entry.menus.Format == "" || !entry.until.After(now) {
			continue
		}
		out[key] = core.ReleaseVariant{Release: entry.copy, DiscFormat: entry.menus.Format}
	}
	return out
}

func (b *Broker) forgetDiscOffer(viewer int64, item core.RatingKey, release string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := discReleaseKey{viewer: viewer, item: item, release: release}
	if facts, ok := b.discReleaseFacts[key]; ok && facts.menus.Engine("topMenu") != disc.BDJ && facts.menus.Engine("firstPlay") != disc.BDJ {
		delete(b.discReleaseFacts, key)
	}
}

func (b *Broker) CachedDiscRelease(viewer int64, item frontend.RatingKey, release string) (string, disc.DiscFormat) {
	b.mu.Lock()
	bdjUntil := b.discBDJ[discReleaseKey{viewer: viewer, item: item, release: release}]
	b.mu.Unlock()
	if bdjUntil.After(b.deps.Now()) {
		return "bluray", disc.BDJ
	}
	return b.CachedDiscStart(viewer, item, release, "topMenu")
}

// CachedDiscStart returns the engine for the requested entry point. A later
// Java transfer must not prevent the authored first-play or top-menu route.
func (b *Broker) CachedDiscStart(viewer int64, item frontend.RatingKey, release, start string) (string, disc.DiscFormat) {
	b.mu.Lock()
	entry := b.discReleaseFacts[discReleaseKey{viewer: viewer, item: item, release: release}]
	b.mu.Unlock()
	if !entry.until.After(b.deps.Now()) {
		return "", ""
	}
	return entry.menus.Format, entry.menus.Engine(start)
}

func (b *Broker) AuthorizeDisc(ctx context.Context, req frontend.PlanRequest) error {
	v, err := b.viewer(ctx, req.Viewer)
	if err != nil {
		return err
	}
	v, err = b.confirmCurrent(ctx, v, req.Caps)
	if err != nil {
		return err
	}
	lookup := b.deps.CurrentMediaLookup
	if lookup == nil {
		lookup = b.deps.MediaLookup
	}
	if lookup == nil {
		lookup = b.deps.Lookup
	}
	title, err := lookup(core.WithLiveApp(ctx, string(req.Protocol)), v, req.Device, req.Item)
	if err != nil {
		return err
	}
	if title == nil || title.Key != req.Item || b.titleUnreleased(ctx, title) {
		return frontend.ErrNotFound
	}
	return nil
}

func firstDiscOffer(variants []core.ReleaseVariant, release string) *core.ReleaseVariant {
	return firstDiscOfferExcluding(variants, release, nil)
}

func firstDiscOfferExcluding(variants []core.ReleaseVariant, release string, excluded []string) *core.ReleaseVariant {
	for i := range variants {
		if v := &variants[i]; v.DiscFormat != "" && v.Availability != core.VersionUnavailable && (v.Release.ID == release || release == "" && !releaseparse.IsStereo(releaseparse.StereoLayout(v.Release, "", v.Info))) && !slices.Contains(excluded, v.Release.ID) {
			return v
		}
	}
	return nil
}
