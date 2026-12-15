package extras

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httprange"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

var ErrCachePreparing = errors.New("trailer cache busy")

// ErrCacheUnsupported leaves non-MP4 single-file sources on their direct path.
var ErrCacheUnsupported = errors.New("extra cannot use MP4 cache")

var ErrCacheDisabled = errors.New("trailer cache disabled")

// ErrCacheTooLarge leaves media that exceeds the cache budget on the direct path.
var ErrCacheTooLarge = errors.New("trailer exceeds cache entry limit")

const (
	maxTrailerCacheEntries      = 512
	defaultTrailerCacheMaxBytes = 512 << 20
	defaultTrailerEntryMaxBytes = 160 << 20
	maxTrailerEntryMaxBytes     = 512 << 20
)

var trailerFallbackHeights = []int{1080, 720, 480, 360}

// trailerEntryLimit returns the maximum size of a single cached trailer MP4
// for a cache cap. The 160 MiB default covers full-length 1080p trailers under
// the default 512 MiB cache cap, scales with larger caches (cap/4 up to
// 512 MiB), and never exceeds cap when lowered.
func trailerEntryLimit(cap int64) int64 {
	limit := max(int64(defaultTrailerEntryMaxBytes), cap/4)
	limit = min(limit, int64(maxTrailerEntryMaxBytes))
	return min(cap, limit)
}

func trailerSoftLimit(limit int64) int64 {
	if limit > 128<<10 {
		return limit - (64 << 10)
	}
	return max(int64(1), limit)
}

func trailerExceedsSoftLimit(size, limit, softLimit int64) bool {
	if limit > 128<<10 {
		return size >= softLimit
	}
	return size > limit
}

// trailerFormatSelector builds a yt-dlp format selector that enforces the
// per-entry size cap during format selection instead of using --max-filesize
// (which skips oversized streams and exits 0). Video gets up to 7/8 of limit
// (falling back to 3/4 for longer clips with larger audio tracks) so video +
// audio stay within limit.
func trailerFormatSelector(maxHeight int, limit int64) string {
	videoCap := max(int64(1), limit*7/8)
	audioCap := max(int64(1), limit-videoCap)
	wideVideoCap := max(int64(1), limit*3/4)
	wideAudioCap := max(int64(1), limit-wideVideoCap)
	muxHeightOp := "<="
	if maxHeight >= 1080 {
		// Allow single-file streams without height metadata on the initial pass;
		// retries strictly require a smaller known height.
		muxHeightOp = "<=?"
	}
	return fmt.Sprintf(
		"bv*[vcodec^=avc1][height<=%d][filesize<=?%d][filesize_approx<=?%d]+ba[acodec^=mp4a][filesize<=?%d][filesize_approx<=?%d]/"+
			"bv*[vcodec^=avc1][height<=%d][filesize<=?%d][filesize_approx<=?%d]+ba[acodec^=mp4a][filesize<=?%d][filesize_approx<=?%d]/"+
			"b[ext=mp4][height%s%d][filesize<=?%d][filesize_approx<=?%d]/"+
			"b[height%s%d][filesize<=?%d][filesize_approx<=?%d]",
		maxHeight, videoCap, videoCap, audioCap, audioCap,
		maxHeight, wideVideoCap, wideVideoCap, wideAudioCap, wideAudioCap,
		muxHeightOp, maxHeight, limit, limit,
		muxHeightOp, maxHeight, limit, limit,
	)
}

// CachedTrailer identifies immutable, locally downloaded trailer bytes.
// OpenCachedTrailer must be used to open it; eviction may have removed it.
type CachedTrailer struct {
	Path, MIMEType, SourceGeneration string
	extra                            Extra
}

func (s *Service) trailerGeneration(e Extra) string {
	var identity []byte
	if e.Source == SourcePlexDiscover {
		identity, _ = json.Marshal([]any{"plex-discover-v1", e.ParentKey, e.DiscoverKey, e.PublishedAt.UTC()})
	} else {
		c := s.cfg()
		identity, _ = json.Marshal([]any{"split-mux-v1", e.ParentKey, e.Site, e.SiteKey, e.PublishedAt.UTC(), c.ResolverCommand, c.ResolverArgs})
	}
	h := sha256.Sum256(identity)
	return hex.EncodeToString(h[:])
}

type trailerFill struct {
	done    chan struct{}
	cached  CachedTrailer
	err     error
	retry   time.Time
	live    *liveTrailer
	cancel  context.CancelFunc
	readers int // guarded by cacheFlightsMu
}

// CacheTrailer is the polling focus/preview path; playback joins the same fill.
func (s *Service) CacheTrailer(ctx context.Context, e Extra) (CachedTrailer, error) {
	if s.cfg().TrailerCacheMaxBytes < 0 || !e.IsTrailer() {
		return CachedTrailer{}, ErrCacheDisabled
	}
	return s.cachedExtra(ctx, e, false)
}

// CacheExtra waits for a shared, bounded MP4 fill on explicit playback.
func (s *Service) CacheExtra(ctx context.Context, e Extra) (CachedTrailer, error) {
	return s.cachedExtra(ctx, e, true)
}

func (s *Service) cachedExtra(ctx context.Context, e Extra, wait bool) (CachedTrailer, error) {
	f, release, err := s.joinTrailerFill(ctx, e, wait, false)
	if err != nil {
		return CachedTrailer{}, err
	}
	defer release()
	return f.wait(ctx)
}

func (s *Service) joinTrailerFill(ctx context.Context, e Extra, wait, progressive bool) (*trailerFill, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !s.cfg().Enabled || s.cacheDir == "" || s.cfg().TrailerCacheMaxBytes < 0 {
		return nil, nil, ErrCacheDisabled
	}
	generation := s.trailerGeneration(e)
	for {
		s.cacheFlightsMu.Lock()
		if err := s.themeCtx.Err(); err != nil {
			s.cacheFlightsMu.Unlock()
			return nil, nil, err
		}
		if f := s.cacheFlights[generation]; f != nil {
			select {
			case <-f.done:
				if f.live != nil && f.live.uncached && f.readers > 0 {
					release := s.retainTrailerFill(generation, f)
					s.cacheFlightsMu.Unlock()
					return f, release, nil
				}
				if s.now().Before(f.retry) && !(progressive && f.live == nil && errors.Is(f.err, ErrCacheTooLarge)) {
					s.cacheFlightsMu.Unlock()
					return f, func() {}, nil
				}
			default:
				if !wait {
					s.cacheFlightsMu.Unlock()
					return nil, nil, ErrCachePreparing
				}
				if f.live != nil && f.readers == 0 {
					// The final reader canceled this producer. Wait for
					// its staging cleanup before opening a replacement.
					s.cacheFlightsMu.Unlock()
					select {
					case <-ctx.Done():
						return nil, nil, ctx.Err()
					case <-f.done:
						continue
					}
				}
				release := s.retainTrailerFill(generation, f)
				s.cacheFlightsMu.Unlock()
				return f, release, nil
			}
		}
		if s.cacheFlights == nil {
			s.cacheFlights = make(map[string]*trailerFill)
		}
		// Bound cooldown metadata, without discarding running fills.
		if len(s.cacheFlights) >= maxResolvedEntries {
			for key, f := range s.cacheFlights {
				select {
				case <-f.done:
					if f.live == nil || f.readers == 0 {
						delete(s.cacheFlights, key)
					}
				default:
				}
			}
		}
		f := &trailerFill{done: make(chan struct{})}
		fillCtx := s.themeCtx
		if progressive {
			f.live = &liveTrailer{changed: make(chan struct{}), first: make(chan struct{})}
			fillCtx, f.cancel = context.WithCancel(fillCtx)
		}
		release := s.retainTrailerFill(generation, f)
		s.cacheFlights[generation] = f
		s.cacheFlightsWG.Add(1)
		s.cacheFlightsMu.Unlock()
		go s.fillTrailer(fillCtx, e, generation, f)
		return f, release, nil
	}
}

// retainTrailerFill is called with cacheFlightsMu held. A cache waiter also
// retains the producer because it is waiting for the completed file.
func (s *Service) retainTrailerFill(generation string, f *trailerFill) func() {
	if f.live == nil {
		return func() {}
	}
	f.readers++
	return func() {
		s.cacheFlightsMu.Lock()
		defer s.cacheFlightsMu.Unlock()
		f.readers--
		if f.readers == 0 {
			f.cancel()
			select {
			case <-f.done:
				if f.live.uncached && s.cacheFlights[generation] == f {
					delete(s.cacheFlights, generation)
				}
				f.live.close()
			default:
			}
		}
	}
}

func (f *trailerFill) wait(ctx context.Context) (CachedTrailer, error) {
	select {
	case <-ctx.Done():
		return CachedTrailer{}, ctx.Err()
	case <-f.done:
		return f.cached, f.err
	}
}

const trailerTransferTimeout = 90 * time.Second

func (s *Service) fillTrailer(parent context.Context, e Extra, generation string, f *trailerFill) {
	defer s.cacheFlightsWG.Done()
	resolverTimeout := s.cfg().ResolverTimeoutOr(20 * time.Second)
	ctx, cancel := context.WithTimeout(parent, resolverTimeout+trailerTransferTimeout)
	defer cancel()
	cap := s.cfg().TrailerCacheMaxBytes
	if cap == 0 {
		cap = defaultTrailerCacheMaxBytes
	}
	cached := CachedTrailer{Path: filepath.Join(s.cacheDir, generation+".mp4"), MIMEType: "video/mp4", SourceGeneration: generation, extra: e}
	if cap < 0 {
		f.err = ErrCacheDisabled
	} else {
		hit, err := s.useCachedTrailer(cached.Path, cap)
		switch {
		case err != nil:
			f.err = err
		case hit:
			f.cached = cached
		case s.cacheDownloadMu.TryLock():
			f.cached, f.err = s.cacheExtra(ctx, e, cached, cap, resolverTimeout, f.live)
			s.cacheDownloadMu.Unlock()
		default:
			f.err = ErrCachePreparing
		}
	}
	if f.err == nil && e.IsTrailer() && s.trailerTools != nil {
		ffmpeg, ffprobe := s.trailerTools()
		s.TrailerActivePicture(f.cached, ffmpeg, ffprobe)
	}
	if f.err != nil && parent.Err() != nil {
		f.err = parent.Err()
	}
	s.cacheFlightsMu.Lock()
	uncachedPlayback := f.live != nil && f.live.uncached
	if f.err != nil && !uncachedPlayback && !errors.Is(f.err, ErrCachePreparing) && !errors.Is(f.err, ErrCacheUnsupported) && !errors.Is(f.err, context.Canceled) {
		f.retry = s.now().Add(time.Minute)
		s.log.Info("extra cache fill failed", "key", e.Key, "source", e.Source, "site", e.Site, "siteKey", e.SiteKey, "error", f.err)
	} else if !uncachedPlayback || f.readers == 0 {
		delete(s.cacheFlights, generation)
	}
	if f.live != nil {
		f.cancel()
		if f.readers == 0 {
			f.live.close()
		}
	}
	close(f.done)
	s.cacheFlightsMu.Unlock()
}

// useCachedTrailer checks the completed file under the same lock used for
// eviction and opens. A request can keep its file even if its timestamp makes
// it look older than the other entries after a cap reduction.
func (s *Service) useCachedTrailer(path string, cap int64) (bool, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	hit, err := s.openTrailerFileLocked(path, cap)
	if err != nil {
		return false, nil
	}
	_ = hit.Close()
	if err := s.trimTrailerCacheLocked(cap, 0, filepath.Base(path)); err != nil {
		return false, err
	}
	now := s.now()
	_ = os.Chtimes(path, now, now)
	return true, nil
}

func (s *Service) cacheExtra(ctx context.Context, e Extra, cached CachedTrailer, cap int64, resolverTimeout time.Duration, live *liveTrailer) (CachedTrailer, error) {
	entryLimit := trailerEntryLimit(cap)
	if err := os.MkdirAll(s.cacheDir, 0700); err != nil {
		return CachedTrailer{}, err
	}
	// Retire an interrupted staging download before accounting for a new one.
	if err := os.RemoveAll(filepath.Join(s.cacheDir, "source.part")); err != nil {
		return CachedTrailer{}, err
	}
	for _, stale := range []string{"download.part", "mux-video.part", "mux-audio.part"} {
		if err := os.Remove(filepath.Join(s.cacheDir, stale)); err != nil && !os.IsNotExist(err) {
			return CachedTrailer{}, err
		}
	}
	// Enforce cap reductions even if resolving the requested source later fails.
	if err := s.evictForReserve(cap, 0); err != nil {
		return CachedTrailer{}, err
	}

	stage := filepath.Join(s.cacheDir, "download.part")
	defer os.Remove(stage)

	canDownload := e.Source == SourceCommand && s.downloadTrailers && len(s.cfg().ResolverArgs) == 0
	download := func(ctx context.Context) (CachedTrailer, error) {
		// yt-dlp stages raw inputs alongside the merged MP4 in source.part.
		reserve := min(cap, entryLimit*2)
		downloadLimit := max(int64(1), reserve/2)
		if err := s.evictForReserve(cap, reserve); err != nil {
			return CachedTrailer{}, err
		}
		if err := s.downloadExtra(ctx, e, stage, downloadLimit); err != nil {
			return CachedTrailer{}, err
		}
		if err := validateStagedMP4(stage, downloadLimit); err != nil {
			return CachedTrailer{}, err
		}
		if err := s.publishStagedTrailer(stage, cached.Path); err != nil {
			return CachedTrailer{}, err
		}
		return cached, nil
	}
	if live == nil && canDownload {
		ctx, cancel := context.WithTimeout(ctx, trailerTransferTimeout)
		defer cancel()
		return download(ctx)
	}

	if e.Source == SourcePlexDiscover {
		resolveCtx, cancelResolve := context.WithTimeout(ctx, resolverTimeout)
		variants, err := s.resolveDiscoverVariants(resolveCtx, e)
		cancelResolve()
		if err != nil {
			return CachedTrailer{}, err
		}
		hasMP4 := false
		for _, v := range variants {
			if v.container == "mp4" {
				hasMP4 = true
				break
			}
		}
		if !hasMP4 {
			return CachedTrailer{}, ErrCacheUnsupported
		}
		seenURL := make(map[string]bool, len(variants))
		var lastErr, sizeErr error
		for _, v := range variants {
			if v.container != "mp4" {
				continue
			}
			resolveCtx, cancelResolve := context.WithTimeout(ctx, resolverTimeout)
			resolved, err := v.resolve(resolveCtx)
			cancelResolve()
			if err != nil {
				lastErr = err
				if ctx.Err() != nil {
					if sizeErr != nil {
						return CachedTrailer{}, sizeErr
					}
					return CachedTrailer{}, ctx.Err()
				}
				continue
			}
			if seenURL[resolved.URL] {
				continue
			}
			seenURL[resolved.URL] = true
			transferCtx, cancelTransfer := context.WithTimeout(ctx, trailerTransferTimeout)
			err = s.downloadHTTPMP4(transferCtx, resolved, stage, entryLimit, cap)
			cancelTransfer()
			if err != nil {
				if errors.Is(err, ErrCacheTooLarge) {
					sizeErr = err
				}
				if errors.Is(err, egress.ErrNotConfigured) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					if sizeErr != nil {
						return CachedTrailer{}, sizeErr
					}
					return CachedTrailer{}, err
				}
				lastErr = err
				continue
			}
			if err := s.publishStagedTrailer(stage, cached.Path); err != nil {
				return CachedTrailer{}, err
			}
			return cached, nil
		}
		if sizeErr != nil {
			return CachedTrailer{}, sizeErr
		}
		if lastErr != nil {
			return CachedTrailer{}, lastErr
		}
		return CachedTrailer{}, errors.New("trailer unavailable")
	}

	resolveCtx, cancelResolve := context.WithTimeout(ctx, resolverTimeout)
	resolved, err := s.Resolve(resolveCtx, e)
	cancelResolve()
	ctx, cancelTransfer := context.WithTimeout(ctx, trailerTransferTimeout)
	defer cancelTransfer()
	if canDownload && (err != nil || resolved.AudioURL == "") && ctx.Err() == nil {
		return download(ctx)
	}
	if err != nil {
		return CachedTrailer{}, err
	}
	if resolved.AudioURL == "" && resolved.Container != "mp4" {
		return CachedTrailer{}, ErrCacheUnsupported
	}
	if resolved.AudioURL != "" {
		if live != nil {
			if err := s.evictForReserve(cap, entryLimit); err != nil {
				return CachedTrailer{}, err
			}
			err := s.muxLiveExtra(ctx, resolved, live, cached.Path, entryLimit)
			if err == nil {
				return cached, nil
			}
			if canDownload && ctx.Err() == nil {
				select {
				case <-live.first:
				default:
					// Retain yt-dlp's format and transport fallbacks if
					// the live input failed before sending bytes.
					return download(ctx)
				}
			}
			return CachedTrailer{}, err
		}
		if err := s.stageMuxedTrailer(ctx, resolved, stage, entryLimit, cap); err != nil {
			return CachedTrailer{}, err
		}
	} else {
		err := s.downloadHTTPMP4(ctx, resolved, stage, entryLimit, cap)
		if expiredTrailerURL(err) && e.Source == SourceCommand {
			s.invalidateCommandResolution(resolved)
			if ctx.Err() == nil {
				retryCtx, cancel := context.WithTimeout(ctx, resolverTimeout)
				retry, resolveErr := s.Resolve(retryCtx, e)
				cancel()
				if resolveErr != nil {
					return CachedTrailer{}, resolveErr
				}
				switch {
				case retry.AudioURL != "":
					err = s.stageMuxedTrailer(ctx, retry, stage, entryLimit, cap)
				case retry.Container == "mp4":
					err = s.downloadHTTPMP4(ctx, retry, stage, entryLimit, cap)
				default:
					err = ErrCacheUnsupported
				}
				if expiredTrailerURL(err) {
					s.invalidateCommandResolution(retry)
				}
			}
		}
		if err != nil {
			return CachedTrailer{}, err
		}
	}
	if err := s.publishStagedTrailer(stage, cached.Path); err != nil {
		return CachedTrailer{}, err
	}
	return cached, nil
}

func (s *Service) stageMuxedTrailer(ctx context.Context, source Resolved, stage string, limit, cap int64) error {
	if err := s.evictForReserve(cap, limit); err != nil {
		return err
	}
	f, err := os.OpenFile(stage, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	muxErr := s.muxExtra(ctx, source, f, limit)
	closeErr := f.Close()
	if muxErr != nil {
		return muxErr
	}
	if closeErr != nil {
		return closeErr
	}
	return validateStagedMP4(stage, limit)
}

func expiredTrailerURL(err error) bool {
	var status trailerHTTPStatus
	return errors.As(err, &status) && (status == http.StatusGone || status == http.StatusNotFound ||
		status == http.StatusForbidden || status == http.StatusUnauthorized)
}

func (s *Service) evictForReserve(cap, reserve int64) error {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return s.trimTrailerCacheLocked(cap, reserve, "")
}

func (s *Service) trimTrailerCacheLocked(cap, reserve int64, keep string) error {
	entries, err := os.ReadDir(s.cacheDir)
	if err != nil {
		return err
	}
	var files []os.FileInfo
	var used int64
	count := 0
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".mp4") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		count++
		used += info.Size()
		if entry.Name() != keep {
			files = append(files, info)
		}
	}
	entryLimit := maxTrailerCacheEntries
	if reserve > 0 {
		entryLimit--
	}
	if used <= cap-reserve && count <= entryLimit {
		return nil
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ModTime().Before(files[j].ModTime()) })
	for _, oldest := range files {
		if err := s.evictTrailerLocked(filepath.Join(s.cacheDir, oldest.Name())); err != nil {
			return err
		}
		used -= oldest.Size()
		count--
		if used <= cap-reserve && count <= entryLimit {
			break
		}
	}
	return nil
}

func (s *Service) resolveDiscoverVariants(ctx context.Context, e Extra) ([]discoverVariant, error) {
	if !s.cfg().Enabled {
		return nil, errors.New("extras disabled")
	}
	if !s.DiscoverAvailable() {
		return nil, errors.New("extras: plex discover unavailable")
	}
	if vr, ok := s.discover.(discoverVariantResolver); ok {
		return vr.resolveVariants(ctx, e)
	}
	r, err := s.discover.Resolve(ctx, e)
	if err != nil {
		return nil, err
	}
	container := r.Container
	if container == "" {
		container = "mp4"
	}
	return []discoverVariant{{
		container: container,
		resolve:   func(context.Context) (Resolved, error) { return r, nil },
	}}, nil
}

func (s *Service) downloadHTTPMP4(ctx context.Context, resolved Resolved, stage string, entryLimit, cap int64) error {
	response, err := s.openTrailerHTTP(ctx, resolved, http.MethodGet, httprange.Request{}, nil)
	if err != nil {
		return scrubProxyErr(err, egress.Current().Proxy)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("trailer source returned HTTP %d", response.StatusCode)
	}
	if response.ContentLength > entryLimit {
		return fmt.Errorf("%w: %d bytes (limit %d bytes)", ErrCacheTooLarge, response.ContentLength, entryLimit)
	}
	reserve := entryLimit
	if response.ContentLength > 0 {
		reserve = response.ContentLength
	}
	if err := s.evictForReserve(cap, reserve); err != nil {
		return err
	}
	f, err := os.OpenFile(stage, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(f, io.LimitReader(response.Body, reserve))
	var extra [1]byte
	extraBytes, tailErr := response.Body.Read(extra[:])
	if copyErr == nil && tailErr != nil && tailErr != io.EOF {
		copyErr = tailErr
	}
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(stage)
		return scrubProxyErr(copyErr, egress.Current().Proxy)
	}
	if closeErr != nil {
		_ = os.Remove(stage)
		return closeErr
	}
	if extraBytes != 0 || n > reserve {
		_ = os.Remove(stage)
		return fmt.Errorf("%w: limit %d bytes", ErrCacheTooLarge, entryLimit)
	}
	if response.ContentLength >= 0 && n != response.ContentLength {
		_ = os.Remove(stage)
		return errors.New("trailer is not a bounded MP4 file")
	}
	return validateStagedMP4(stage, entryLimit)
}

// OpenCachedTrailer serializes opening against eviction (including Windows).
func (s *Service) OpenCachedTrailer(c CachedTrailer) (*os.File, error) {
	if !s.cfg().Enabled || s.cfg().TrailerCacheMaxBytes < 0 || c.Path != filepath.Join(s.cacheDir, c.SourceGeneration+".mp4") || len(c.SourceGeneration) != 64 || s.trailerGeneration(c.extra) != c.SourceGeneration {
		return nil, errors.New("invalid cached trailer")
	}
	cap := s.cfg().TrailerCacheMaxBytes
	if cap == 0 {
		cap = defaultTrailerCacheMaxBytes
	}
	f, err := s.openTrailerFile(c.Path, cap)
	if err == nil {
		now := s.now()
		_ = os.Chtimes(c.Path, now, now)
	}
	return f, err
}

// muxExtra produces a seekable MP4 with its moov atom up front.
// No video or audio is re-encoded. One fill owns the staging file.
func (s *Service) muxExtra(ctx context.Context, r Resolved, output *os.File, limit int64) error {
	ff := "ffmpeg"
	if s.themeFFmpeg != nil {
		ff = s.themeFFmpeg()
	}
	if ff == "" {
		return errors.New("extra muxer unavailable")
	}
	pVideo, policyEnabled, _, err := extrasProxyFor(r.URL)
	if err != nil {
		return err
	}
	pAudio, audioPolicyEnabled, _, err := extrasProxyFor(r.AudioURL)
	if err != nil {
		return err
	}
	// FFmpeg only honors http:// in -http_proxy and silently dials direct for
	// https:// or socks5://. Fetch those schemes through Go's egress client so
	// proxied trailers never leak direct.
	if (pVideo != nil && pVideo.Scheme != "http") || (pAudio != nil && pAudio.Scheme != "http") {
		return s.muxExtraViaHTTP(ctx, ff, r, output, limit, pVideo, pAudio)
	}
	inputArgs, err := muxInputArgs([]string{r.URL, r.AudioURL}, r.Headers, []*url.URL{pVideo, pAudio}, "")
	if err != nil {
		return err
	}
	softLimit := trailerSoftLimit(limit)
	args := []string{"-nostdin", "-v", "error", "-y", "-threads", "1"}
	args = append(args, inputArgs...)
	args = append(args, "-map", "0:v:0", "-map", "1:a:0", "-c", "copy", "-movflags", "+faststart", "-fs", fmt.Sprint(softLimit), "-f", "mp4", output.Name())
	proc := mediaproc.CommandContext(ctx, 90*time.Second, ff, args...)
	if env := subprocessEnv(nil, nil, policyEnabled || audioPolicyEnabled, nil, false); env != nil {
		proc.Env = env
	}
	serr := &cappedBuffer{max: maxResolverStderr}
	proc.Stderr = serr
	if err := proc.Run(); err != nil {
		return scrubProxyErr(fmt.Errorf("extra mux failed: %w", err), pVideo, pAudio)
	}
	info, err := output.Stat()
	if err != nil {
		return err
	}
	// -fs can finish successfully after truncating: reject at the bound.
	if trailerExceedsSoftLimit(info.Size(), limit, softLimit) {
		return fmt.Errorf("%w: muxed size %d bytes (limit %d bytes)", ErrCacheTooLarge, info.Size(), limit)
	}
	return nil
}

func (s *Service) muxExtraViaHTTP(ctx context.Context, ff string, r Resolved, output *os.File, limit int64, pVideo, pAudio *url.URL) error {
	videoPath := filepath.Join(s.cacheDir, "mux-video.part")
	audioPath := filepath.Join(s.cacheDir, "mux-audio.part")
	defer os.Remove(videoPath)
	defer os.Remove(audioPath)
	client := s.httpClient(90 * time.Second)
	remaining := limit
	for _, part := range []struct {
		raw  string
		path string
	}{{r.URL, videoPath}, {r.AudioURL, audioPath}} {
		if remaining <= 0 {
			return fmt.Errorf("%w: mux limit %d bytes", ErrCacheTooLarge, limit)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, part.raw, nil)
		if err != nil {
			return err
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return errors.New("unsupported trailer URL")
		}
		for k, v := range r.Headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			return scrubProxyErr(err, pVideo, pAudio)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return fmt.Errorf("trailer source returned HTTP %d", resp.StatusCode)
		}
		if resp.ContentLength > remaining {
			resp.Body.Close()
			return fmt.Errorf("%w: %d bytes (limit %d bytes)", ErrCacheTooLarge, resp.ContentLength, limit)
		}
		f, err := os.OpenFile(part.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			resp.Body.Close()
			return err
		}
		n, copyErr := io.Copy(f, io.LimitReader(resp.Body, remaining+1))
		closeErr := f.Close()
		resp.Body.Close()
		if copyErr != nil {
			return scrubProxyErr(copyErr, pVideo, pAudio)
		}
		if closeErr != nil {
			return closeErr
		}
		if n == 0 || n > remaining {
			return fmt.Errorf("%w: mux limit %d bytes", ErrCacheTooLarge, limit)
		}
		remaining -= n
	}
	softLimit := trailerSoftLimit(limit)
	args := []string{
		"-nostdin", "-v", "error", "-y", "-threads", "1",
		"-protocol_whitelist", "file,pipe", "-i", videoPath,
		"-protocol_whitelist", "file,pipe", "-i", audioPath,
		"-map", "0:v:0", "-map", "1:a:0", "-c", "copy", "-movflags", "+faststart", "-fs", fmt.Sprint(softLimit), "-f", "mp4", output.Name(),
	}
	proc := mediaproc.CommandContext(ctx, 90*time.Second, ff, args...)
	serr := &cappedBuffer{max: maxResolverStderr}
	proc.Stderr = serr
	if err := proc.Run(); err != nil {
		return fmt.Errorf("extra mux failed: %w", err)
	}
	info, err := output.Stat()
	if err != nil {
		return err
	}
	if trailerExceedsSoftLimit(info.Size(), limit, softLimit) {
		return fmt.Errorf("%w: muxed size %d bytes (limit %d bytes)", ErrCacheTooLarge, info.Size(), limit)
	}
	return nil
}

// downloadExtra lets yt-dlp apply its site-specific chunking and merge fixes.
// Inputs plus output reserve at most twice the entry limit. Staging lives only
// for this demand-driven fill and is removed even on timeout or failure.
func (s *Service) downloadExtra(ctx context.Context, e Extra, stage string, limit int64) error {
	page, ok := PageURL(e.Site, e.SiteKey)
	if !ok {
		return errors.New("invalid extra site/key")
	}
	proxy, policyEnabled, bypass, err := extrasProxyFor(page)
	if err != nil {
		return err
	}
	cfg := s.cfg()
	cmd, ok := s.effectiveCommand(cfg)
	if !ok {
		return errors.New("extras resolver unavailable")
	}
	dir := filepath.Join(s.cacheDir, "source.part")
	defer os.RemoveAll(dir)
	ff := "ffmpeg"
	if s.themeFFmpeg != nil {
		ff = s.themeFFmpeg()
	}
	if ff == "" {
		return errors.New("extra muxer unavailable")
	}
	softLimit := trailerSoftLimit(limit)
	runCtx := withRunnerProxy(ctx, runnerProxyConfig{proxy: proxy, policyEnabled: policyEnabled, bypass: bypass})
	var sizeErr error
	for _, maxHeight := range trailerFallbackHeights {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		args := make([]string, 0, 24)
		if proxy != nil {
			args = append(args, "--proxy", proxy.String())
		}
		args = append(args,
			"--no-playlist", "--no-cache-dir", "--no-progress", "--no-warnings",
			"-f", trailerFormatSelector(maxHeight, softLimit),
			"-N", "8", "--http-chunk-size", "10M",
			"--merge-output-format", "mp4", "--remux-video", "mp4",
			"--ffmpeg-location", ff,
			"--postprocessor-args", fmt.Sprintf("ffmpeg_o:-movflags +faststart -fs %d", softLimit),
			"-o", filepath.Join(dir, "media.%(ext)s"),
			"--", page,
		)
		out, err := s.runner(runCtx, cmd, args)
		if err != nil {
			if isFormatUnavailableErr(err) {
				// The initial 1080p selector already considers all lower heights;
				// on retries no smaller format exists within the size cap.
				return fmt.Errorf("%w: no format fits within %d bytes: %w", ErrCacheTooLarge, limit, scrubProxyErr(err, proxy))
			}
			return scrubProxyErr(err, proxy)
		}
		path := filepath.Join(dir, "media.mp4")
		info, statErr := os.Stat(path)
		if statErr != nil {
			if !os.IsNotExist(statErr) {
				return statErr
			}
			// yt-dlp exited 0 without producing media.mp4 (for example, a stream
			// was skipped due to size). Clean up and fall back to a smaller height.
			if strings.Contains(strings.ToLower(string(out)), "max-filesize") {
				sizeErr = fmt.Errorf("%w: limit %d bytes", ErrCacheTooLarge, limit)
			} else if sizeErr == nil {
				sizeErr = fmt.Errorf("%w: download skipped (limit %d bytes)", ErrCacheTooLarge, limit)
			}
			continue
		}
		if info.Size() == 0 {
			if sizeErr == nil {
				sizeErr = fmt.Errorf("trailer download produced empty file (cache entry limit %d bytes)", limit)
			}
			continue
		}
		if trailerExceedsSoftLimit(info.Size(), limit, softLimit) {
			sizeErr = fmt.Errorf("%w: %d bytes (limit %d)", ErrCacheTooLarge, info.Size(), limit)
			continue
		}
		return os.Rename(path, stage)
	}
	if sizeErr != nil {
		return sizeErr
	}
	return fmt.Errorf("%w: limit %d bytes", ErrCacheTooLarge, limit)
}

func isFormatUnavailableErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "requested format is not available")
}
