package app

import (
	"context"
	"errors"
	"os"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// surfaceKindStreams stamps the frontend's live-app surface onto every
// KindResolver call so per-app library presentation is enforced consistently.
type surfaceKindStreams struct {
	inner   *adapters.KindResolver
	surface string
}

var (
	_ frontend.KindStreams     = surfaceKindStreams{}
	_ frontend.KindPartStreams = surfaceKindStreams{}
	_ frontend.KindRefKeys     = surfaceKindStreams{}
)

func (s surfaceKindStreams) withSurface(ctx context.Context) context.Context {
	if s.surface == "" {
		return ctx
	}
	return core.WithLiveApp(ctx, s.surface)
}

func (s surfaceKindStreams) OpenKind(ctx context.Context, viewer *core.Viewer, key core.RatingKey, accept []string) (*frontend.KindMedia, error) {
	return s.inner.OpenKind(s.withSurface(ctx), viewer, key, accept)
}

func (s surfaceKindStreams) KindLeaves(ctx context.Context, viewer *core.Viewer, parent core.RatingKey) ([]frontend.KindLeaf, error) {
	return s.inner.KindLeaves(s.withSurface(ctx), viewer, parent)
}

func (s surfaceKindStreams) OpenKindPart(ctx context.Context, viewer *core.Viewer, key core.RatingKey, partIndex int, accept []string) (*frontend.KindMedia, error) {
	return s.inner.OpenKindPart(s.withSurface(ctx), viewer, key, partIndex, accept)
}

func (s surfaceKindStreams) KindParts(ctx context.Context, viewer *core.Viewer, key core.RatingKey) ([]frontend.KindPart, error) {
	return s.inner.KindParts(s.withSurface(ctx), viewer, key)
}

func (s surfaceKindStreams) KeyForRef(ctx context.Context, viewer *core.Viewer, ref core.ItemRef) (core.RatingKey, error) {
	return s.inner.KeyForRef(s.withSurface(ctx), viewer, ref)
}

func (s surfaceKindStreams) RefsForKeys(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey) (map[core.RatingKey]core.ItemRef, error) {
	return s.inner.RefsForKeys(s.withSurface(ctx), viewer, keys)
}

// pluginKindVersions lists the playable version menu of a plugin kind item
// or personal local-file item (Auto slot + concrete sources). It is the
// broker's KindVersions dep and the kind branch of the Vela/Plex version
// surfaces; for plugin items it reuses the KindResolver candidate cache so a
// warm list never re-runs the plugin.
func (a *App) pluginKindVersions(ctx context.Context, viewer *core.Viewer, key core.RatingKey) ([]core.ReleaseVariant, error) {
	if a == nil || viewer == nil {
		return nil, core.ErrNotFound
	}
	if _, ok := key.LocalFileID(); ok && a.spikeLibrary == nil {
		_, item, file, err := a.personalPlayableTitle(ctx, viewer, key, false)
		if err != nil {
			return nil, err
		}
		svc := a.localMediaService()
		if svc == nil {
			return nil, core.ErrNotFound
		}
		playback, err := svc.PersonalRelease(ctx, item, file)
		if err != nil {
			return nil, core.ErrNotAvailable
		}
		rel, storedMedia := playback.Release, playback.Media
		if !storedMedia.Estimated {
			a.attachLocalReleaseSidecars(ctx, &core.Resolution{Release: rel}, &storedMedia)
		}
		label := releaseparse.VersionLabelFromMedia(rel, storedMedia)
		if label == "" {
			label = rel.Name
		}
		return []core.ReleaseVariant{
			{
				ID:           core.KindAutoVersionID,
				Auto:         true,
				Label:        "Automatic",
				Release:      rel,
				Info:         storedMedia,
				Availability: core.VersionInstant,
			},
			{
				ID:           rel.ID,
				Label:        label,
				Release:      rel,
				Info:         storedMedia,
				Availability: core.VersionInstant,
			},
		}, nil
	}
	if a.pluginsRT == nil || a.pluginsRT.kindResolver == nil || !key.IsPluginKey() {
		return nil, core.ErrNotFound
	}
	return a.pluginsRT.kindResolver.KindVersions(ctx, viewer, key, kindAccept, true)
}

// kindAccept lists the retrieval patterns the transcode bridge can turn into
// bytes. "direct" is excluded: a redirect cannot be probed or encoded, so a
// kind source must be a real stream.
var kindAccept = []string{"range", "download", "container", "release", "file"}

// kindSourceFunc is the broker's KindSource dep: it authorizes and projects a
// plugin kind item or personal local-file item and hands back an opener for its
// bytes (spec §15.1). Both projection and open enforce the viewer's library
// access, per-app library presentation, rating, and safety policy.
func (a *App) kindSourceFunc() func(context.Context, *core.Viewer, core.RatingKey) (*core.KindInput, error) {
	if a == nil {
		return nil
	}
	hasPlugins := a.pluginsRT != nil && a.pluginsRT.kindCatalog != nil && a.pluginsRT.kindResolver != nil
	hasPersonal := a.spikeLibrary == nil
	if !hasPlugins && !hasPersonal {
		return nil
	}
	return func(ctx context.Context, viewer *core.Viewer, key core.RatingKey) (*core.KindInput, error) {
		if viewer == nil {
			return nil, core.ErrNotFound
		}
		if fileID, ok := key.LocalFileID(); ok && hasPersonal {
			title, item, file, err := a.personalPlayableTitle(ctx, viewer, key, false)
			if err != nil || title == nil {
				return nil, core.ErrNotFound
			}
			svc := a.localMediaService()
			if svc == nil {
				return nil, core.ErrNotFound
			}
			playback, err := svc.PersonalRelease(ctx, item, file)
			if err != nil {
				return nil, core.ErrNotAvailable
			}
			rel, storedMedia := playback.Release, playback.Media
			var storedPtr *core.MediaInfo
			if storedMedia.HasPlayableMedia() {
				a.attachLocalReleaseSidecars(ctx, &core.Resolution{Release: rel}, &storedMedia)
				storedPtr = &storedMedia
			}
			liveApp := core.LiveApp(ctx)
			titleCopy := *title
			if playback.PartCount > 1 {
				titleCopy.Runtime = storedMedia.Duration
			}
			in := &core.KindInput{
				Title:       &titleCopy,
				SourceID:    key.String(),
				StoredMedia: storedPtr,
			}
			in.OpenCandidate = func(octx context.Context, exclude []string) (core.MediaSource, core.Release, error) {
				if liveApp != "" && core.LiveApp(octx) == "" {
					octx = core.WithLiveApp(octx, liveApp)
				}
				if _, _, _, err := a.personalPlayableTitle(octx, viewer, key, false); err != nil {
					return nil, core.Release{}, err
				}
				if slices.Contains(exclude, rel.ID) {
					return nil, core.Release{}, core.ErrNotAvailable
				}
				if in.PreferSourceID != "" && in.PreferSourceID != core.KindAutoVersionID && in.PreferSourceID != rel.ID {
					if in.Exact {
						return nil, core.Release{}, core.ErrVersionUnavailable
					}
				}
				src, err := svc.OpenSourceGUID(core.WithCatalogViewer(octx, viewer), rel.GUID, rel.ID)
				if err != nil {
					return nil, core.Release{}, err
				}
				if runner := a.localRunner(); runner != nil {
					runner.NotifyPlayed(fileID)
				}
				return src, rel, nil
			}
			in.Open = func(octx context.Context) (core.MediaSource, error) {
				ms, _, err := in.OpenCandidate(octx, nil)
				return ms, err
			}
			return in, nil
		}
		if !hasPlugins || !key.IsPluginKey() {
			return nil, core.ErrNotFound
		}
		catalog := a.pluginsRT.kindCatalog
		resolver := a.pluginsRT.kindResolver
		authorized, err := a.pluginPlayableTitle(ctx, catalog, viewer, key)
		if err != nil || authorized == nil {
			return nil, core.ErrNotFound
		}
		title := *authorized
		if title.MediaClass == core.MediaClassBook || title.MBItemType == "Book" {
			return nil, core.ErrNoUsableFile
		}
		liveApp := core.LiveApp(ctx)
		in := &core.KindInput{
			Title:       &title,
			SourceID:    key.String(),
			StoredMedia: resolver.StoredFileMedia(ctx, viewer, key),
			AwaitSource: func(ctx context.Context) (context.Context, error) {
				return resolver.AwaitKindSource(ctx, viewer, key, kindAccept)
			},
		}
		in.OpenCandidate = func(octx context.Context, exclude []string) (core.MediaSource, core.Release, error) {
			if liveApp != "" && core.LiveApp(octx) == "" {
				octx = core.WithLiveApp(octx, liveApp)
			}
			if core.IndexerPurpose(octx) == core.IndexerPurposeOther {
				octx = core.WithIndexerPurpose(octx, core.IndexerPurposePlayback)
			}
			var media *frontend.KindMedia
			var err error
			if in.PreferSourceID != "" && in.PreferSourceID != core.KindAutoVersionID {
				if slices.Contains(exclude, in.PreferSourceID) {
					if in.Exact {
						return nil, core.Release{}, core.ErrNotAvailable
					}
					media, err = resolver.OpenKindExcluding(octx, viewer, key, kindAccept, exclude)
				} else {
					media, err = resolver.OpenKindSource(octx, viewer, key, in.PreferSourceID, kindAccept)
					var refusal *newznab.GrabRefusal
					if !in.Exact && errors.As(err, &refusal) {
						media, err = resolver.OpenKindExcluding(octx, viewer, key, kindAccept, append(slices.Clone(exclude), in.PreferSourceID))
					}
				}
			} else {
				media, err = resolver.OpenKindExcluding(octx, viewer, key, kindAccept, exclude)
			}
			if err != nil {
				return nil, core.Release{}, err
			}
			source, release := kindMediaCandidate(media, key)
			if a.loudness != nil {
				a.loudness.ObserveSource(octx, key, media)
			}
			return source, release, nil
		}
		in.Open = func(octx context.Context) (core.MediaSource, error) {
			ms, _, err := in.OpenCandidate(octx, nil)
			return ms, err
		}
		return in, nil
	}
}

func kindMediaCandidate(media *frontend.KindMedia, key core.RatingKey) (core.MediaSource, core.Release) {
	rel := media.Release
	if rel.ID == "" {
		rel.ID = "kind:" + key.String()
	}
	if rel.Size <= 0 {
		rel.Size = media.Size
	}
	if ms := media.MediaSource; ms != nil && ms.Size() == media.Size && ms.ReleaseID() == rel.ID {
		return ms, rel
	}
	return wrapKindMediaSource(media, rel.ID), rel
}

// wrapKindMediaSource adapts a frontend.KindMedia into a core.MediaSource while
// preserving optional playback interfaces (concurrent range reads, direct-play
// retries, delivery reporting, damage/repair hooks, archive volumes, direct
// URLs) supported by the underlying source.
func wrapKindMediaSource(media *frontend.KindMedia, releaseID string) core.MediaSource {
	var inner any = media.ReaderAt
	if media.MediaSource != nil && media.MediaSource.Size() == media.Size {
		inner = media.MediaSource
	}
	base := &kindMediaSource{
		media:     media,
		inner:     inner,
		releaseID: releaseID,
	}
	localReader := media.ReaderAt
	if wrapped, ok := localReader.(interface{ UnwrapByteSource() kindstream.ByteSource }); ok {
		localReader = wrapped.UnwrapByteSource()
	}
	if local, ok := localReader.(kindFileIdentity); ok {
		return &kindFileMediaSource{kindMediaSource: base, kindFileIdentity: local}
	}

	if avs, ok := inner.(core.ArchiveVolumeSource); ok {
		arch := &kindMediaSourceArchive{kindMediaSource: base, avs: avs}
		if sd, ok := inner.(core.SourceDeliveryReporter); ok {
			return &kindMediaSourceArchiveDelivery{kindMediaSourceArchive: arch, sd: sd}
		}
		return arch
	}
	cr, hasCR := inner.(core.ConcurrentRangeReaderAt)
	dr, hasDR := inner.(core.DirectPlayRetrier)
	du, hasDU := inner.(core.DirectURLSource)
	sd, hasSD := inner.(core.SourceDeliveryReporter)
	switch {
	case hasCR && hasDR && hasDU:
		return &kindMediaSourceConcurrentRetrierDirect{kindMediaSource: base, cr: cr, dr: dr, du: du}
	case hasCR && hasDR:
		return &kindMediaSourceConcurrentRetrier{kindMediaSource: base, cr: cr, dr: dr}
	case hasCR:
		return &kindMediaSourceConcurrent{kindMediaSource: base, cr: cr}
	case hasDR:
		return &kindMediaSourceRetrier{kindMediaSource: base, dr: dr}
	case hasSD:
		return &kindMediaSourceDelivery{kindMediaSource: base, sd: sd}
	case hasDU:
		return &kindMediaSourceDirect{kindMediaSource: base, du: du}
	default:
		return base
	}
}

type kindFileIdentity interface {
	LocalFile() *os.File
	LocalFilePath() string
}

type kindFileMediaSource struct {
	*kindMediaSource
	kindFileIdentity
}

// kindMediaSource adapts a frontend.KindMedia (a byte-addressable plugin
// stream) into a core.MediaSource so the playback session pipeline can probe
// and encode it like any other source.
type kindMediaSource struct {
	media     *frontend.KindMedia
	inner     any
	releaseID string
}

func (k *kindMediaSource) StoredMedia() *core.MediaInfo { return k.media.StoredMedia }

func (k *kindMediaSource) VerifiedPluginAudio() *core.MediaInfo {
	if src, ok := k.inner.(interface{ VerifiedPluginAudio() *core.MediaInfo }); ok {
		return src.VerifiedPluginAudio()
	}
	if src, ok := k.media.ReaderAt.(kindstream.ByteSource); ok {
		return kindstream.VerifiedPluginAudio(src)
	}
	return nil
}

func (k *kindMediaSource) ProbePluginFLAC(ctx context.Context) *core.MediaInfo {
	if src, ok := k.media.ReaderAt.(kindstream.ByteSource); ok {
		return kindstream.ProbePluginFLAC(ctx, src, k.media.Duration)
	}
	return nil
}

func (k *kindMediaSource) ReadAt(p []byte, off int64) (int, error) { return k.media.ReadAt(p, off) }
func (k *kindMediaSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if cr, ok := k.inner.(core.ContextReaderAt); ok {
		return cr.ReadAtContext(ctx, p, off)
	}
	if cr, ok := k.media.ReaderAt.(core.ContextReaderAt); ok {
		return cr.ReadAtContext(ctx, p, off)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
	return k.media.ReadAt(p, off)
}
func (k *kindMediaSource) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if mr, ok := k.inner.(core.MetadataReaderAt); ok {
		return mr.ReadMetadataAtContext(ctx, p, off)
	}
	return k.ReadAtContext(ctx, p, off)
}
func (k *kindMediaSource) NeedsEncoderWarmBuffer() bool {
	_, prefetchedBySource := k.inner.(core.PrefetchReaderAt)
	return !prefetchedBySource
}

func (k *kindMediaSource) ReadAtPrefetchContext(ctx context.Context, p []byte, off int64) (int, error) {
	if pr, ok := k.inner.(core.PrefetchReaderAt); ok {
		return pr.ReadAtPrefetchContext(ctx, p, off)
	}
	return k.ReadAtContext(ctx, p, off)
}
func (k *kindMediaSource) ReadAtAnalysisContext(ctx context.Context, p []byte, off int64) (int, error) {
	if ar, ok := k.inner.(core.AnalysisReaderAt); ok {
		return ar.ReadAtAnalysisContext(ctx, p, off)
	}
	return k.ReadAtPrefetchContext(ctx, p, off)
}
func (k *kindMediaSource) BufferedAhead() int64 {
	if bs, ok := k.inner.(core.BufferedSource); ok {
		return bs.BufferedAhead()
	}
	return 0
}
func (k *kindMediaSource) SetPlaybackDuration(d time.Duration) {
	if ps, ok := k.inner.(core.PlaybackDurationSetter); ok {
		ps.SetPlaybackDuration(d)
	}
}
func (k *kindMediaSource) SetPlaybackRate(bytesPerSecond int64) {
	if ps, ok := k.inner.(core.PlaybackRateSetter); ok {
		ps.SetPlaybackRate(bytesPerSecond)
	}
}
func (k *kindMediaSource) SetReadAheadLead(position, n int64) bool {
	ls, ok := k.inner.(core.ReadAheadLeadSetter)
	return ok && ls.SetReadAheadLead(position, n)
}
func (k *kindMediaSource) DrivingReadAhead(playID string, position, n int64) bool {
	ls, ok := k.inner.(core.ReadAheadLeadSetter)
	return ok && ls.DrivingReadAhead(playID, position, n)
}

func (k *kindMediaSource) SetDamageHandler(handler func(int64, int64) bool) {
	if dr, ok := k.inner.(core.DamageReporter); ok {
		dr.SetDamageHandler(handler)
	}
}
func (k *kindMediaSource) SetRepairHandler(handler func(core.RepairEvent) core.RepairWindow) {
	if rr, ok := k.inner.(core.RepairReporter); ok {
		rr.SetRepairHandler(handler)
	}
}
func (k *kindMediaSource) MediaCapWaitKnown() bool {
	if mc, ok := k.inner.(core.MediaCapWaitSource); ok {
		return mc.MediaCapWaitKnown()
	}
	return false
}
func (k *kindMediaSource) UsesUsenetReadCallback() bool {
	src, ok := k.inner.(core.UsenetArticleSource)
	return ok && src.UsesUsenetReadCallback()
}

func (k *kindMediaSource) Origin() string {
	if os, ok := k.inner.(core.OriginSource); ok {
		return os.Origin()
	}
	return ""
}
func (k *kindMediaSource) ResolvedArchiveMember() bool {
	if rm, ok := k.inner.(core.ResolvedMemberSource); ok {
		return rm.ResolvedArchiveMember()
	}
	return false
}
func (k *kindMediaSource) Size() int64 { return k.media.Size }
func (k *kindMediaSource) Name() string {
	if k.media.Name != "" {
		return k.media.Name
	}
	return k.releaseID
}
func (k *kindMediaSource) ReleaseID() string { return k.releaseID }
func (k *kindMediaSource) MIME() string {
	if k.media.MIME != "" {
		return k.media.MIME
	}
	if ms, ok := k.inner.(core.MIMESource); ok {
		return ms.MIME()
	}
	return ""
}
func (k *kindMediaSource) Close() error { return k.media.Close() }

type kindMediaSourceConcurrent struct {
	*kindMediaSource
	cr core.ConcurrentRangeReaderAt
}

func (k *kindMediaSourceConcurrent) ReadAtConcurrentContext(ctx context.Context, p []byte, off int64) (int, error) {
	return k.cr.ReadAtConcurrentContext(ctx, p, off)
}

type kindMediaSourceConcurrentRetrier struct {
	*kindMediaSource
	cr core.ConcurrentRangeReaderAt
	dr core.DirectPlayRetrier
}

func (k *kindMediaSourceConcurrentRetrier) ReadAtConcurrentContext(ctx context.Context, p []byte, off int64) (int, error) {
	return k.cr.ReadAtConcurrentContext(ctx, p, off)
}
func (k *kindMediaSourceConcurrentRetrier) RetryDirectPlay() bool { return k.dr.RetryDirectPlay() }

type kindMediaSourceConcurrentRetrierDirect struct {
	*kindMediaSource
	cr core.ConcurrentRangeReaderAt
	dr core.DirectPlayRetrier
	du core.DirectURLSource
}

func (k *kindMediaSourceConcurrentRetrierDirect) ReadAtConcurrentContext(ctx context.Context, p []byte, off int64) (int, error) {
	return k.cr.ReadAtConcurrentContext(ctx, p, off)
}
func (k *kindMediaSourceConcurrentRetrierDirect) RetryDirectPlay() bool {
	return k.dr.RetryDirectPlay()
}
func (k *kindMediaSourceConcurrentRetrierDirect) DirectURL() (core.DirectSourceLink, bool) {
	return k.du.DirectURL()
}

type kindMediaSourceRetrier struct {
	*kindMediaSource
	dr core.DirectPlayRetrier
}

func (k *kindMediaSourceRetrier) RetryDirectPlay() bool { return k.dr.RetryDirectPlay() }

type kindMediaSourceDelivery struct {
	*kindMediaSource
	sd core.SourceDeliveryReporter
}

func (k *kindMediaSourceDelivery) SourceDelivery() core.SourceDelivery {
	return k.sd.SourceDelivery()
}

type kindMediaSourceDirect struct {
	*kindMediaSource
	du core.DirectURLSource
}

func (k *kindMediaSourceDirect) DirectURL() (core.DirectSourceLink, bool) {
	return k.du.DirectURL()
}

type kindMediaSourceArchiveDelivery struct {
	*kindMediaSourceArchive
	sd core.SourceDeliveryReporter
}

func (k *kindMediaSourceArchiveDelivery) SourceDelivery() core.SourceDelivery {
	return k.sd.SourceDelivery()
}

type kindMediaSourceArchive struct {
	*kindMediaSource
	avs core.ArchiveVolumeSource
}

func (k *kindMediaSourceArchive) ArchiveVolumes() ([]core.MediaSource, string, string) {
	return k.avs.ArchiveVolumes()
}
