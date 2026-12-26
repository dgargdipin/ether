// Package service owns shared artwork authorization, selection and rendering.
package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/artwork/selection"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// Source has no protocol server or protocol wire model dependencies.
type Source struct {
	Keep                 func(context.Context, core.RatingKey) bool
	OrderedPosters       func() bool
	OwnerEnabled         func() bool
	PosterGen            func() uint64
	OwnerDir             string
	ManualArtworkDB      *sql.DB
	ManualArtworkChanged func()
	AssetFolder          func() string
	Assets               *artwork.LocalAssets
	LandscapeThumb       bool
	Catalog              core.StoredTitleLookup
	GuideArtwork         func(context.Context, string, int, core.MediaType) (string, string, error)
	CollectionDevice     string
	Collections          core.Collections
	CollectionCards      func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]*core.Collection, error)
	Playlists            core.Playlists
	Visibility           experience.Visibility
	LiveTV               interface {
		PermittedChannels(context.Context, *core.User, []string) (map[string]livetv.Channel, error)
	}
	Discovery          *frontend.DiscoveryFeatures
	Images             frontend.ArtworkImageCache
	ImageURL           core.ImageURLFunc
	Palettes           *PaletteCache
	Now                func() time.Time
	DefaultLanguage    func() string
	Variants           func(*core.Title, string) (*frontend.ArtworkImages, bool)
	CachedVariants     func(*core.Title, string) (*frontend.ArtworkImages, bool)
	PrepareTitlePolicy func(context.Context, *core.User, []core.Title) context.Context
	Metadata           func(context.Context, frontend.ArtworkRequest, frontend.Image) frontend.Image
	meta               *MetadataQueue
	VirtualSeason      func(context.Context, *core.User, core.RatingKey) (*core.Title, error)
	PluginItem         func(context.Context, *core.User, core.Device, core.RatingKey) (*core.Title, []frontend.Image, error)
	PersonalItem       func(context.Context, *core.User, core.Device, core.RatingKey) (*core.Title, error)
	PersonalPoster     func(context.Context, *core.User, int64) ([]byte, string, error)
	LibraryLiveThumb   func(context.Context, *core.Viewer, string, string) (string, error)
	// PluginImage authorizes a plugin-named image (frontend.PluginImagePrefix)
	// for viewer and returns the upstream URL to fetch.
	PluginImage       func(context.Context, *core.Viewer, string, string) (string, error)
	ViewerAvatar      func(context.Context, *core.Viewer) ([]byte, string, error)
	PluginItemArtwork func(context.Context, string, string) ([]byte, string, error)
	PluginArtworkURL  func(context.Context, core.LibraryID, string) ([]byte, string, error)
	URLImages         interface {
		GetUntrustedURL(context.Context, string) ([]byte, string, error)
	}
	Raster   frontend.SVGRasterizer
	Collages *LibraryCollageCache
	// Generated draws Ether's poster for a movie or show with no artwork
	// (*artwork.Renderer). Nil leaves such titles without a poster entry.
	Generated interface {
		Title(context.Context, artwork.TitlePoster) ([]byte, string, error)
	}
	// RefreshArtworkAccess rechecks the viewer and local-library admission
	// after a cold localization lookup. Nil leaves recovery disabled.
	RefreshArtworkAccess func(context.Context, frontend.ArtworkRequest) (context.Context, *core.User, error)
}
type artworkVirtualSeasonKey struct{}

func (a Source) isPersonalKey(key core.RatingKey) bool {
	return a.PersonalItem != nil && key.IsLocalPersonalKey()
}

func (a Source) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}
func (a Source) UsesOrderedPosters() bool {
	return a.OrderedPosters != nil && a.OrderedPosters()
}

func (a Source) PosterGeneration() uint64 {
	if a.PosterGen != nil {
		if gen := a.PosterGen(); gen > 0 {
			return gen
		}
	}
	if a.Discovery != nil && a.Discovery.Overlays != nil {
		if pg, ok := a.Discovery.Overlays.(interface{ PosterGeneration() uint64 }); ok {
			return pg.PosterGeneration()
		}
	}
	return 0
}
func (a Source) title(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if t, ok := frontend.ArtworkTitle(ctx, key); ok {
		return t, nil
	}
	if t, ok := ctx.Value(artworkVirtualSeasonKey{}).(*core.Title); ok && t != nil && t.Key == key {
		return t, nil
	}
	if a.Catalog == nil {
		return nil, core.ErrNotAvailable
	}
	return a.Catalog.StoredTitle(ctx, key)
}

type visMemoKey struct{}

type visMemo struct {
	mu   sync.Mutex
	seen map[core.RatingKey]bool
	val  map[core.RatingKey]bool
}

func withVisMemo(ctx context.Context) context.Context {
	if ctx.Value(visMemoKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, visMemoKey{}, &visMemo{})
}

func (a Source) visible(ctx context.Context, v *core.User, t *core.Title) bool {
	if t == nil {
		return false
	}
	if frontend.LocalMovieArtworkAllowed(ctx, v, t.Key) {
		return true
	}
	memo, _ := ctx.Value(visMemoKey{}).(*visMemo)
	if memo != nil {
		memo.mu.Lock()
		if memo.seen[t.Key] {
			ok := memo.val[t.Key]
			memo.mu.Unlock()
			return ok
		}
		memo.mu.Unlock()
	}
	ok := a.judgeVisible(ctx, v, t)
	if memo != nil {
		memo.mu.Lock()
		if memo.seen == nil {
			memo.seen = map[core.RatingKey]bool{}
			memo.val = map[core.RatingKey]bool{}
		}
		memo.seen[t.Key] = true
		memo.val[t.Key] = ok
		memo.mu.Unlock()
	}
	return ok
}

func (a Source) judgeVisible(ctx context.Context, v *core.User, t *core.Title) bool {
	vis := a.Visibility
	vis.GetTitle = a.title
	if frontend.CalendarArtwork(ctx) {
		return vis.Playable(ctx, v, t)
	}
	return vis.Visible(ctx, v, t)
}
func ultraBlurType(t core.MediaType) bool { return t == core.TypeMovie || t == core.TypeShow }

// discoveryIdentity preserves artwork-v1 hash material. It is never exposed as
// a route or credential; protocol image URLs remain adapter-owned.
func discoveryIdentity(key core.RatingKey, version, kind, lang string) string {
	suffix := "?lang=" + url.QueryEscape(lang)
	if kind != "" {
		suffix = "?kind=" + kind + "&lang=" + url.QueryEscape(lang)
	}
	return fmt.Sprintf("/library/metadata/%s/discoveryPoster/%s%s", key.String(), version, suffix)
}

type frontendArtworkEntry struct {
	image                         frontend.Image
	ownerKind                     string
	element, personKind, personID string
	subject                       string
	discoveryKind                 string
	discoveryContext              context.Context
	discovery                     bool
	remotePath                    string
	pluginLibrary                 core.LibraryID
	pluginID                      string
	immutable                     bool
	channel                       *livetv.Channel
	programmePath, programmeTitle string
	programme                     *livetv.Programme
	ultra                         *Palette
	virtualSeason                 *core.Title
	generated                     *artwork.TitlePoster
	personalFileID                int64
}

// Absolute artwork paths are passed to the guarded URL image store by remote.
func validRemoteArtwork(path string) bool {
	return artwork.ValidPath(path) || strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://")
}

func artworkReference(req frontend.ArtworkRequest, kind, source string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%d\x00%s\x00%s\x00%s\x00%s", req.Viewer.ID, req.Item, req.Device.Language, kind, source, "artwork-v1")))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type channelArtworkBatchKey struct{}

type channelArtworkBatch struct {
	viewer   int64
	app      string
	channels map[string]livetv.Channel
}

// PrepareChannelArtwork loads and authorizes the selected channels for a
// page of logo grants. Fetches continue to authorize each image independently.
func (a Source) PrepareChannelArtwork(ctx context.Context, viewer *core.Viewer, ids []string) (context.Context, error) {
	if a.LiveTV == nil || len(ids) == 0 {
		return ctx, nil
	}
	if policy, ok := a.Visibility.Policy.(core.UserPolicySource); ok {
		viewer = policy.UserPolicy(viewer)
	}
	if viewer == nil {
		return ctx, core.ErrUnauthorized
	}
	channels, err := a.LiveTV.PermittedChannels(ctx, viewer, ids)
	if err != nil {
		return ctx, err
	}
	batch := channelArtworkBatch{viewer: viewer.ID, app: core.LiveApp(ctx), channels: make(map[string]livetv.Channel, len(ids))}
	for _, id := range ids {
		batch.channels[id] = channels[id]
	}
	return context.WithValue(ctx, channelArtworkBatchKey{}, batch), nil
}

// oneChannel authorizes a single guide row. Home asks for a logo per
// channel; scanning every channel for each logo held the request for seconds.
func (a Source) oneChannel(ctx context.Context, viewer *core.User, id string) (livetv.Channel, error) {
	if a.LiveTV == nil || viewer == nil || id == "" {
		return livetv.Channel{}, core.ErrNotFound
	}
	if batch, ok := ctx.Value(channelArtworkBatchKey{}).(channelArtworkBatch); ok && batch.viewer == viewer.ID && batch.app == core.LiveApp(ctx) {
		if channel, checked := batch.channels[id]; checked {
			if channel.ID == "" {
				return livetv.Channel{}, core.ErrNotFound
			}
			return channel, nil
		}
	}
	channels, err := a.LiveTV.PermittedChannels(ctx, viewer, []string{id})
	if err != nil {
		return livetv.Channel{}, err
	}
	channel, ok := channels[id]
	if !ok {
		return livetv.Channel{}, core.ErrNotFound
	}
	return channel, nil
}

// ChannelImage describes a channel already filtered through AllowedChannels.
// The reference is not an authorization credential; List rechecks policy.
func (a Source) ChannelImage(viewer *core.Viewer, channel livetv.Channel) frontend.Image {
	if viewer == nil {
		return frontend.Image{}
	}
	req := frontend.ArtworkRequest{Viewer: viewer, Channel: channel.ID}
	ref := artworkReference(req, frontend.ImageChannel, channel.ID+"\x00"+channel.Logo+"\x00"+channel.Name+"\x00"+channel.Number)
	return frontend.Image{Kind: frontend.ImageChannel, Path: ref, Tag: ref}
}

func (a Source) entries(ctx context.Context, req frontend.ArtworkRequest) ([]frontendArtworkEntry, bool, error) {
	return a.entriesForPageViewer(ctx, req, nil, nil)
}

func (a Source) entriesForPageViewer(ctx context.Context, req frontend.ArtworkRequest, pageViewer *core.User, coldTitle **core.Title) ([]frontendArtworkEntry, bool, error) {
	if req.Viewer != nil && (req.Item.IsHomeNetwork() || frontend.CollectionCardArtwork(ctx) && req.Item.Kind() == core.KindSmart) {
		return a.collectionCardEntries(ctx, req)
	}
	if a.LandscapeThumb {
		// Public cache tags must resolve to the same descriptor for every viewer.
		req.Device.Language = ""
	}
	ctx = withVisMemo(ctx)
	if req.Viewer == nil || ((req.Item == 0) == (req.Channel == "")) {
		return nil, false, core.ErrUnauthorized
	}
	s := a
	if pageViewer != nil {
		req.Viewer = pageViewer
	} else if policy, ok := s.Visibility.Policy.(core.UserPolicySource); ok {
		viewer := policy.UserPolicy(req.Viewer)
		if viewer == nil || viewer.ID != req.Viewer.ID {
			return nil, false, core.ErrUnauthorized
		}
		req.Viewer = viewer
	}

	if req.Channel != "" {
		if req.CatchUp {
			return a.catchUpPosterEntries(ctx, req)
		}
		if req.Programme != "" {
			return a.programmeEntries(ctx, req)
		}
		channel, err := s.oneChannel(ctx, req.Viewer, req.Channel)
		if err != nil {
			return nil, false, err
		}
		return []frontendArtworkEntry{{image: a.ChannelImage(req.Viewer, channel), channel: &channel}}, true, nil
	}
	if req.Item.IsPluginKey() {
		return s.pluginEntries(ctx, req)
	}
	if s.isPersonalKey(req.Item) {
		return s.personalEntries(ctx, req)
	}
	var title *core.Title
	var virtualSeason *core.Title
	var collectionVersion string
	switch req.Item.Kind() {
	case core.KindCollection, core.KindSmart:
		collection, err := s.collection(ctx, req)
		if err != nil {
			return nil, false, err
		}
		collectionVersion = collectionStamp(collection)
		if collection != nil {
			if _, bound := frontend.ArtworkCollection(ctx, req.Item); !bound {
				col := *collection
				if col.PosterPath == "" && s.Collections != nil {
					if p, err := s.Collections.Items(ctx, req.Viewer, req.Item, 0, 20); err == nil {
						for i := range p.Items {
							if p.Items[i].PosterPath != "" && s.visible(ctx, req.Viewer, &p.Items[i]) {
								col.PosterPath = p.Items[i].PosterPath
								break
							}
						}
					}
				}
				ctx = frontend.WithArtworkCollection(ctx, &col)
			}
		}
	case core.KindPlaylist:
		if s.Playlists == nil {
			return nil, false, core.ErrNotFound
		}
		if reader, ok := s.Playlists.(interface {
			Exists(context.Context, int64, core.RatingKey) (bool, error)
		}); ok {
			exists, err := reader.Exists(ctx, req.Viewer.ID, req.Item)
			if err != nil {
				return nil, false, err
			}
			if !exists {
				return nil, false, core.ErrNotFound
			}
		} else if _, err := s.Playlists.Get(ctx, req.Viewer.ID, req.Item); err != nil {
			return nil, false, err
		}
	default:
		if s.Catalog == nil {
			return nil, false, core.ErrNotFound
		}
		var err error
		title, err = s.title(ctx, req.Item)
		if errors.Is(err, core.ErrNotFound) && a.VirtualSeason != nil {
			title, err = a.VirtualSeason(ctx, req.Viewer, req.Item)
			if err == nil && title != nil {
				virtualSeason = title
				ctx = context.WithValue(ctx, artworkVirtualSeasonKey{}, title)
			}
		}
		if err != nil || title == nil || title.Key != req.Item || (virtualSeason == nil && !frontend.CalendarArtwork(ctx) && !title.IsReleased(s.now()) &&
			!frontend.LocalMovieArtworkAllowed(ctx, req.Viewer, req.Item) && !s.undatedSearchHit(ctx, title.Key) &&
			!s.undatedOwnerSeason(ctx, title)) || !s.visible(ctx, req.Viewer, title) {
			return nil, false, core.ErrNotFound
		}
	}
	var entries []frontendArtworkEntry
	posterGen := a.PosterGeneration()
	primaryOnly := frontend.PrimaryArtworkOnly(ctx)
	variantsFor := a.Variants
	if frontend.StoredArtwork(ctx) {
		variantsFor = a.CachedVariants
	}
	var haveKind map[string]bool
	if primaryOnly {
		haveKind = map[string]bool{}
	}
	add := func(kind, source string, entry frontendArtworkEntry) {
		if !frontend.ArtworkKindWanted(ctx, kind) {
			return
		}
		if primaryOnly {
			if haveKind[kind] {
				return
			}
			haveKind[kind] = true
		}
		if posterGen > 0 && (kind == frontend.ImagePoster || (kind == frontend.ImageThumb && !a.LandscapeThumb) || entry.ownerKind != "") {
			source += "\x00pgen:" + strconv.FormatUint(posterGen, 10)
		}
		identityReq := req
		if a.LandscapeThumb {
			viewer := *req.Viewer
			viewer.ID = 0
			identityReq.Viewer = &viewer
		}
		ref := artworkReference(identityReq, kind, source)
		if entry.immutable || artwork.ValidPath(entry.remotePath) {
			ref = frontend.ImmutableArtworkPrefix + ref
		}
		entry.image = frontend.Image{
			Kind: kind, Path: ref, Tag: ref, Subject: entry.subject,
			Width: entry.image.Width, Height: entry.image.Height,
		}
		entry.virtualSeason = virtualSeason
		entries = append(entries, entry)
	}
	var selected frontend.DiscoveryArtworkSelection
	if title != nil && virtualSeason == nil && s.Discovery != nil {
		allowed := false
		if frontend.CalendarArtwork(ctx) || pageViewer != nil && s.PrepareTitlePolicy != nil {
			allowed = frontend.ScheduledTitleAllowed(ctx, s.Visibility.Policy, req.Viewer, title)
		} else {
			allowed = frontend.TitleAllowedContext(ctx, s.Visibility.Policy, req.Viewer, title)
		}
		if allowed {
			if pageViewer == nil {
				ctx = s.Discovery.WithArtworkCredits(ctx, title)
			}
			selected = s.Discovery.SelectArtwork(ctx, req.Viewer, title, req.Device.Language)
			if coldTitle != nil && selected.Enabled && selected.Title == title {
				*coldTitle = title
			}
		}
	}
	addOwner := func(kind, slot string) bool {
		stamp := ""
		if title != nil && title.ManualArtwork&artworkBit(slot) != 0 || artworkCollectionKey(req.Item) {
			stamp = a.manualArtworkRevision(ctx, req.Item, slot).renderVersion()
		}
		if stamp == "" {
			_, stamp = a.ownerImage(ctx, req.Item, slot)
		}
		if stamp == "" {
			return false
		}
		styled := selected.Enabled && selected.PosterVersion != "" &&
			(slot == frontend.ImagePoster || slot == frontend.ImageStill)
		if styled {
			stamp += "\x00" + selected.PosterVersion
		}
		add(kind, stamp, frontendArtworkEntry{ownerKind: slot, discovery: styled})
		return true
	}
	for _, item := range []struct{ kind, element string }{{frontend.ImagePoster, "poster"}, {frontend.ImageThumb, "thumb"}, {frontend.ImageBackdrop, "art"}, {frontend.ImageLogo, "logo"}, {frontend.ImageBanner, "banner"}} {
		if !frontend.ArtworkKindWanted(ctx, item.kind) {
			// A page signer seals only its wanted kinds.
			continue
		}
		if a.LandscapeThumb && item.kind == frontend.ImageThumb {
			if title != nil {
				if title.Type == core.TypeEpisode && addOwner(item.kind, frontend.ImageStill) {
					continue
				}
				if title.Type == core.TypeEpisode {
					path := firstNonEmptyPath(selected.PinnedChildPath, title.StillPath)
					if validRemoteArtwork(path) {
						add(item.kind, "landscape\x00"+path, frontendArtworkEntry{remotePath: path})
						continue
					}
				}
				if title.LandscapeCard && validRemoteArtwork(title.ThumbPath) {
					add(item.kind, "landscape\x00"+title.ThumbPath, frontendArtworkEntry{remotePath: title.ThumbPath})
					continue
				}
			}
			if req.Item.Kind() == core.KindPlaylist {
				continue
			}
			path, _, _ := s.ArtPath(ctx, req, "art")
			if validRemoteArtwork(selected.BackdropPath) {
				path = selected.BackdropPath
			}
			var width, height int
			if title != nil && a.CachedVariants != nil {
				if variants, ready := a.CachedVariants(title, req.Device.Language); ready && variants != nil {
					pref := selection.New(req.Device.Language, title.Language)
					pin := ""
					if selected.BackdropPinned {
						pin = path
					}
					if !validRemoteArtwork(path) {
						path = ""
					}
					path, _ = selection.Pick(pref, variants.Backdrops, pin, path, func(file core.ArtworkImageFile) (string, string, int) {
						if !validRemoteArtwork(file.FilePath) || file.Width <= file.Height {
							return "", "", 0
						}
						return file.FilePath, file.ISO639, 0
					})
					for _, file := range variants.Backdrops {
						if file.FilePath == path {
							width, height = file.Width, file.Height
							break
						}
					}
					// Retain a usable landscape even if every candidate is in
					// a different language and the title has no backdrop.
					if path == "" {
						for _, file := range variants.Backdrops {
							if validRemoteArtwork(file.FilePath) && file.Width > file.Height {
								path, width, height = file.FilePath, file.Width, file.Height
								break
							}
						}
					}
				}
			}
			if validRemoteArtwork(path) {
				add(item.kind, "landscape\x00"+path, frontendArtworkEntry{
					remotePath: path,
					image:      frontend.Image{Width: width, Height: height},
				})
			}
			continue
		}
		ownerKind := item.kind
		if ownerKind == frontend.ImageThumb {
			ownerKind = frontend.ImagePoster
		}
		if ownerKind == frontend.ImagePoster && title != nil && title.Type == core.TypeEpisode &&
			addOwner(item.kind, frontend.ImageStill) {
			continue
		}
		orderedPoster := ownerKind == frontend.ImagePoster && selected.PosterVersion != "" &&
			title != nil && (title.Type == core.TypeMovie || title.Type == core.TypeShow) &&
			a.UsesOrderedPosters()
		if !orderedPoster && addOwner(item.kind, ownerKind) {
			continue
		}

		path, _, err := s.ArtPath(ctx, req, item.element)
		if title != nil && (ownerKind == frontend.ImagePoster || ownerKind == frontend.ImageStill) && validRemoteArtwork(selected.PinnedChildPath) {
			path = selected.PinnedChildPath
			add(item.kind, item.element+"\x00"+path, frontendArtworkEntry{remotePath: path})
			continue
		}
		generated := req.Item.Kind() == core.KindSmart && (item.element == "thumb" || item.element == "poster")
		version, kind := "", ""
		switch item.kind {
		case frontend.ImagePoster, frontend.ImageThumb:
			version = selected.PosterVersion
		case frontend.ImageBackdrop:
			version = selected.BackdropVersion
			kind = "backdrop"
		case frontend.ImageLogo:
			version = selected.LogoVersion
			kind = "logo"
		}
		if version != "" {
			add(item.kind, discoveryIdentity(req.Item, version, kind, req.Device.Language), frontendArtworkEntry{
				discovery: true, discoveryKind: kind, discoveryContext: ctx,
			})
			continue
		}
		if (err != nil || path == "" || frontend.CalendarArtwork(ctx) && !validRemoteArtwork(path)) && !generated {
			if p, ok := a.generatedPoster(ctx, title, virtualSeason, item.kind); ok {
				add(item.kind, "generated\x00"+p.Stamp(), frontendArtworkEntry{generated: &p})
			}
			continue
		}
		add(item.kind, item.element+"\x00"+path+"\x00"+collectionVersion, frontendArtworkEntry{element: item.element, immutable: title != nil && artwork.ValidPath(path)})
	}
	complete := true
	if title != nil {
		if s.Palettes != nil && ultraBlurType(title.Type) && title.BackdropPath != "" && frontend.ArtworkKindWanted(ctx, frontend.ImageBackdrop) && (!primaryOnly || !haveKind[frontend.ImageBackdrop]) {
			if colors := s.Palettes.listPalette(ctx, title.Key, title.BackdropPath); colors != nil {
				stamp := colors.TopLeft + colors.TopRight + colors.BottomLeft + colors.BottomRight
				add(frontend.ImageBackdrop, "ultrablur\x00"+title.BackdropPath+"\x00"+stamp, frontendArtworkEntry{ultra: colors})
			}
		}
		if frontend.ArtworkKindWanted(ctx, frontend.ImageStill) &&
			!addOwner(frontend.ImageStill, frontend.ImageStill) {
			if path := firstNonEmptyPath(selected.PinnedChildPath, title.StillPath); validRemoteArtwork(path) {
				add(frontend.ImageStill, "still\x00"+path, frontendArtworkEntry{remotePath: path})
			}
		}
		if virtualSeason == nil && variantsFor != nil {
			needVariants := !primaryOnly
			if primaryOnly {
				for _, k := range []string{frontend.ImagePoster, frontend.ImageBackdrop, frontend.ImageLogo, frontend.ImageStill} {
					if frontend.ArtworkKindWanted(ctx, k) && !haveKind[k] {
						needVariants = true
						break
					}
				}
			}
			if needVariants {
				variants, ready := variantsFor(title, req.Device.Language)
				if ready && variants != nil {
					for _, group := range []struct {
						kind  string
						files []frontend.ArtworkImageFile
					}{{frontend.ImagePoster, variants.Posters}, {frontend.ImageBackdrop, variants.Backdrops}, {frontend.ImageLogo, variants.Logos}, {frontend.ImageStill, variants.Still}} {
						if !frontend.ArtworkKindWanted(ctx, group.kind) || (primaryOnly && haveKind[group.kind]) {
							continue
						}
						for _, file := range group.files {
							if validRemoteArtwork(file.FilePath) {
								add(group.kind, "variant\x00"+file.FilePath, frontendArtworkEntry{remotePath: file.FilePath, image: frontend.Image{Width: file.Width, Height: file.Height}})
								if primaryOnly {
									break
								}
							}
						}
					}
				}
			}
		}
		if frontend.ArtworkKindWanted(ctx, frontend.ImagePerson) {
			for _, portrait := range creditedPortraits(*title) {
				add(frontend.ImagePerson, portrait.source, frontendArtworkEntry{
					personKind: portrait.role,
					personID:   base64.RawURLEncoding.EncodeToString([]byte(portrait.thumb)),
					subject:    portrait.subject,
				})
			}
		}
	}
	return entries, complete, nil
}

func firstNonEmptyPath(paths ...string) string {
	for _, p := range paths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (a Source) personalEntries(ctx context.Context, req frontend.ArtworkRequest) ([]frontendArtworkEntry, bool, error) {
	if a.PersonalItem == nil {
		return nil, false, core.ErrNotFound
	}
	title, ok := frontend.ArtworkTitle(ctx, req.Item)
	if !ok || title == nil {
		var err error
		title, err = a.PersonalItem(ctx, req.Viewer, req.Device, req.Item)
		if err != nil || title == nil || title.Key != req.Item {
			if err == nil {
				err = core.ErrNotFound
			}
			return nil, false, err
		}
	}
	var entries []frontendArtworkEntry
	posterGen := a.PosterGeneration()
	add := func(kind, source string, entry frontendArtworkEntry) {
		if !frontend.ArtworkKindWanted(ctx, kind) {
			return
		}
		if posterGen > 0 && entry.ownerKind != "" {
			source += "\x00pgen:" + strconv.FormatUint(posterGen, 10)
		}
		identityReq := req
		if a.LandscapeThumb {
			viewer := *req.Viewer
			viewer.ID = 0
			identityReq.Viewer = &viewer
		}
		ref := artworkReference(identityReq, kind, source)
		entry.image = frontend.Image{
			Kind:    kind,
			Path:    ref,
			Tag:     ref,
			Subject: entry.subject,
		}
		entries = append(entries, entry)
	}
	fileID, isFile := req.Item.LocalFileID()
	stamp := strings.TrimSpace(title.PosterPath)
	if isFile && stamp == "" {
		stamp = fmt.Sprintf("%s%d", frontend.PersonalPosterPrefix, fileID)
	}
	for _, item := range []struct{ kind, element string }{
		{frontend.ImagePoster, "poster"},
		{frontend.ImageThumb, "thumb"},
		{frontend.ImageBackdrop, "art"},
	} {
		if !frontend.ArtworkKindWanted(ctx, item.kind) {
			continue
		}
		ownerKind := item.kind
		if ownerKind == frontend.ImageThumb {
			ownerKind = frontend.ImagePoster
		}
		if _, ownerStamp := a.ownerImage(ctx, req.Item, ownerKind); ownerStamp != "" {
			add(item.kind, ownerStamp, frontendArtworkEntry{ownerKind: ownerKind})
			continue
		}
		if isFile {
			if item.kind == frontend.ImagePoster || item.kind == frontend.ImageThumb {
				add(item.kind, "personal\x00"+item.element+"\x00"+stamp, frontendArtworkEntry{personalFileID: fileID})
			}
			continue
		}
		if a.LandscapeThumb && item.kind == frontend.ImageThumb {
			continue
		}
		if p, ok := a.generatedPoster(ctx, title, nil, item.kind); ok {
			add(item.kind, "generated\x00"+p.Stamp(), frontendArtworkEntry{generated: &p})
		}
	}
	if isFile && frontend.ArtworkKindWanted(ctx, frontend.ImageStill) {
		add(frontend.ImageStill, "personal\x00still\x00"+stamp, frontendArtworkEntry{personalFileID: fileID})
	}
	return entries, true, nil
}

func (a Source) pluginEntries(ctx context.Context, req frontend.ArtworkRequest) ([]frontendArtworkEntry, bool, error) {
	if a.PluginItem == nil {
		return nil, false, core.ErrNotFound
	}
	title, rawImages, err := a.PluginItem(ctx, req.Viewer, req.Device, req.Item)
	if err != nil || title == nil || title.Key != req.Item {
		if err == nil {
			err = core.ErrNotFound
		}
		return nil, false, err
	}
	byKind := make(map[string]frontend.Image, len(rawImages))
	for _, img := range rawImages {
		p := strings.TrimSpace(img.Path)
		if p == "" {
			continue
		}
		kind := img.Kind
		if kind == "" {
			kind = frontend.ImagePoster
		}
		if _, exists := byKind[kind]; !exists {
			img.Kind = kind
			img.Path = p
			byKind[kind] = img
		}
	}
	var entries []frontendArtworkEntry
	posterGen := a.PosterGeneration()
	add := func(kind, source string, entry frontendArtworkEntry) {
		if !frontend.ArtworkKindWanted(ctx, kind) {
			return
		}
		if posterGen > 0 && entry.ownerKind != "" {
			source += "\x00pgen:" + strconv.FormatUint(posterGen, 10)
		}
		identityReq := req
		if a.LandscapeThumb {
			viewer := *req.Viewer
			viewer.ID = 0
			identityReq.Viewer = &viewer
		}
		ref := artworkReference(identityReq, kind, source)
		entry.image = frontend.Image{
			Kind:    kind,
			Path:    ref,
			Tag:     ref,
			Subject: entry.subject,
			Width:   entry.image.Width,
			Height:  entry.image.Height,
		}
		entry.pluginLibrary = title.LibraryID
		entry.pluginID = title.ItemRef.Plugin()
		entries = append(entries, entry)
	}
	emittedPrimary := make(map[string]string, 6)
	seenPoster := make(map[string]bool, 4)
	var deferredGenerated []string
	for _, item := range []struct{ kind, element string }{
		{frontend.ImagePoster, "poster"},
		{frontend.ImageThumb, "thumb"},
		{frontend.ImageBackdrop, "art"},
		{frontend.ImageLogo, "logo"},
		{frontend.ImageBanner, "banner"},
	} {
		if !frontend.ArtworkKindWanted(ctx, item.kind) {
			continue
		}
		if a.LandscapeThumb && item.kind == frontend.ImageThumb {
			raw := byKind[frontend.ImageThumb]
			if !title.LandscapeCard && !(raw.Height > 0 && raw.Width > raw.Height) {
				raw = byKind[frontend.ImageStill]
			}
			path := raw.Path
			if path == "" {
				raw = byKind[frontend.ImageBackdrop]
				path = firstNonEmptyPath(raw.Path, title.BackdropPath)
			}
			if path != "" {
				emittedPrimary[item.kind] = path
				add(item.kind, "landscape\x00"+path, frontendArtworkEntry{
					image:      frontend.Image{Width: raw.Width, Height: raw.Height},
					remotePath: path,
				})
			}
			continue
		}
		ownerKind := item.kind
		if ownerKind == frontend.ImageThumb {
			ownerKind = frontend.ImagePoster
		}
		if _, stamp := a.ownerImage(ctx, req.Item, ownerKind); stamp != "" {
			add(item.kind, stamp, frontendArtworkEntry{ownerKind: ownerKind})
			continue
		}
		var raw frontend.Image
		var path string
		switch item.kind {
		case frontend.ImagePoster:
			raw = byKind[frontend.ImagePoster]
			if title.LandscapeCard && frontend.ArtworkKindWanted(ctx, frontend.ImageThumb) {
				path = raw.Path
			} else {
				path = firstNonEmptyPath(raw.Path, title.PosterPath, byKind[frontend.ImageThumb].Path, title.ThumbPath, title.StillPath)
				if raw.Path == "" {
					raw = byKind[frontend.ImageThumb]
				}
			}
		case frontend.ImageThumb:
			raw = byKind[frontend.ImageThumb]
			if title.LandscapeCard {
				path = firstNonEmptyPath(raw.Path, title.ThumbPath, byKind[frontend.ImageBackdrop].Path, title.BackdropPath)
				if raw.Path == "" {
					raw = byKind[frontend.ImageBackdrop]
				}
			} else if title.Type == core.TypeEpisode {
				path = firstNonEmptyPath(raw.Path, title.StillPath, title.ThumbPath, byKind[frontend.ImagePoster].Path, title.PosterPath)
				if raw.Path == "" {
					raw = byKind[frontend.ImagePoster]
				}
			} else {
				path = firstNonEmptyPath(raw.Path, title.ThumbPath, byKind[frontend.ImagePoster].Path, title.PosterPath)
				if raw.Path == "" {
					raw = byKind[frontend.ImagePoster]
				}
			}
		case frontend.ImageBackdrop:
			raw = byKind[frontend.ImageBackdrop]
			path = firstNonEmptyPath(raw.Path, title.BackdropPath)
		case frontend.ImageLogo:
			raw = byKind[frontend.ImageLogo]
			path = firstNonEmptyPath(raw.Path, title.LogoPath)
		case frontend.ImageBanner:
			raw = byKind[frontend.ImageBanner]
			path = raw.Path
		}
		if path == "" {
			// Some music sources supply their only image as a backdrop.
			// Plex also needs that image as a selectable poster candidate.
			if item.kind != frontend.ImagePoster || !req.PluginNetwork ||
				title.MediaClass != core.MediaClassMusic && title.MediaRole != core.MediaRoleArtist &&
					title.MediaRole != core.MediaRoleAlbum && title.MediaRole != core.MediaRoleTrack {
				deferredGenerated = append(deferredGenerated, item.kind)
				continue
			}
			raw = byKind[frontend.ImageBackdrop]
			path = firstNonEmptyPath(raw.Path, title.BackdropPath)
			if path == "" {
				// Only fall back to a generated image when no real art exists.
				deferredGenerated = append(deferredGenerated, item.kind)
				continue
			}
		}
		emittedPrimary[item.kind] = path
		if item.kind == frontend.ImagePoster {
			seenPoster[path] = true
		}
		add(item.kind, "plugin\x00"+item.element+"\x00"+path, frontendArtworkEntry{
			image:      frontend.Image{Width: raw.Width, Height: raw.Height},
			remotePath: path,
		})
	}
	stillRaw := byKind[frontend.ImageStill]
	if stillPath := firstNonEmptyPath(stillRaw.Path, title.StillPath); stillPath != "" {
		emittedPrimary[frontend.ImageStill] = stillPath
		add(frontend.ImageStill, "still\x00"+stillPath, frontendArtworkEntry{
			image:      frontend.Image{Width: stillRaw.Width, Height: stillRaw.Height},
			remotePath: stillPath,
		})
	}
	for _, img := range rawImages {
		p := strings.TrimSpace(img.Path)
		if p == "" {
			continue
		}
		kind := img.Kind
		if kind == "" {
			kind = frontend.ImagePoster
		}
		if emittedPrimary[kind] == p {
			continue
		}
		if kind == frontend.ImagePoster {
			seenPoster[p] = true
		}
		add(kind, "plugin-extra\x00"+kind+"\x00"+p, frontendArtworkEntry{
			image:      frontend.Image{Width: img.Width, Height: img.Height},
			remotePath: p,
		})
	}
	// On-demand Cover Art Archive fallbacks are emitted only when serving
	// plugin artwork (never on background metadata sweeps) and always after
	// any stored plugin artwork, but before generated placeholder posters.
	if req.PluginNetwork {
		for _, caaURL := range title.CoverArtArchiveURLs() {
			if seenPoster[caaURL] {
				continue
			}
			seenPoster[caaURL] = true
			add(frontend.ImagePoster, "plugin-caa\x00"+caaURL, frontendArtworkEntry{
				remotePath: caaURL,
			})
		}
	}
	for _, kind := range deferredGenerated {
		if p, ok := a.generatedPoster(ctx, title, nil, kind); ok {
			add(kind, "generated\x00"+p.Stamp(), frontendArtworkEntry{generated: &p})
		}
	}
	for _, portrait := range creditedPortraits(*title) {
		add(frontend.ImagePerson, portrait.source, frontendArtworkEntry{
			personKind: portrait.role,
			personID:   base64.RawURLEncoding.EncodeToString([]byte(portrait.thumb)),
			subject:    portrait.subject,
		})
	}
	return entries, true, nil
}

// Warm schedules the cache-only variant source for a visible row or grid item.
func (a Source) Warm(title core.Title, device core.Device) {
	if a.Variants != nil {
		_, _ = a.Variants(&title, device.Language)
	}
}

// ObserveArtwork records that a client was served img (MetadataQueue.Observe).
func (a Source) ObserveArtwork(ctx context.Context, req frontend.ArtworkRequest, img frontend.Image) {
	a.meta.Observe(ctx, req, img)
}

// BindMetadata keeps the queue so fixture ingest can store hashes before a page is served.
func (a *Source) BindMetadata(q *MetadataQueue) {
	if a != nil {
		a.meta = q
	}
}

// StoreMetadata hashes each title's images and waits until those rows are stored.
// A later page joins the rows and does not wait on the hash.
func (a *Source) StoreMetadata(ctx context.Context, viewer *core.User, titles []core.Title) error {
	if a == nil || a.meta == nil || viewer == nil {
		return nil
	}
	// The queue holds a bounded number of jobs. Repeat until each title's
	// images have been stored; a stored row returns without new work.
	for pass := 0; pass < 4; pass++ {
		for _, title := range titles {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			req := frontend.ArtworkRequest{Viewer: viewer, Item: title.Key}
			images, _, _ := a.List(ctx, req)
			for _, img := range images {
				a.meta.Observe(ctx, req, img)
			}
		}
		if err := a.meta.WaitIdle(ctx); err != nil {
			return err
		}
	}
	return nil
}

// ListPage lists artwork for titles already loaded by the caller. Overlay
// settings, saved variants, cached ratings, and viewer overlay facts are read
// once for the page.
func (a Source) ListPage(ctx context.Context, viewer *core.Viewer, device core.Device, titles []core.Title) (map[core.RatingKey][]frontend.Image, error) {
	if viewer == nil {
		return nil, core.ErrUnauthorized
	}
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	pageViewer := viewer
	if policy, ok := a.Visibility.Policy.(core.UserPolicySource); ok {
		resolved := policy.UserPolicy(viewer)
		if resolved == nil || resolved.ID != viewer.ID {
			return nil, core.ErrUnauthorized
		}
		pageViewer = resolved
	}
	ctx = withVisMemo(ctx)
	memo, _ := ctx.Value(visMemoKey{}).(*visMemo)
	if memo != nil {
		memo.mu.Lock()
		if memo.seen == nil {
			memo.seen = map[core.RatingKey]bool{}
			memo.val = map[core.RatingKey]bool{}
		}
		for i := range titles {
			memo.seen[titles[i].Key] = true
			memo.val[titles[i].Key] = true
		}
		memo.mu.Unlock()
	}
	var catalogTitles []core.Title
	for i := range titles {
		if !titles[i].Key.IsPluginKey() && !a.isPersonalKey(titles[i].Key) {
			catalogTitles = append(catalogTitles, titles[i])
		}
	}
	// The evidence is bound to the viewer instance used by the point policy.
	if a.PrepareTitlePolicy != nil && (frontend.CalendarArtwork(ctx) || a.Discovery != nil) {
		ctx = a.PrepareTitlePolicy(ctx, pageViewer, catalogTitles)
	}

	ctx = a.WithOwnerArtworkPage(ctx, catalogTitles)
	if a.Palettes != nil && frontend.ArtworkKindWanted(ctx, frontend.ImageBackdrop) {
		// Known colours for the whole page in one read; a listing never
		// computes missing ones.
		ctx = a.Palettes.withStoredPalettePage(ctx, catalogTitles)
	}

	if len(catalogTitles) > 0 && a.Discovery != nil && a.Discovery.Overlays != nil {
		next, err := a.Discovery.Overlays.WithTitlePage(ctx, pageViewer, catalogTitles)
		if err != nil {
			return nil, err
		}
		ctx = next
	}
	// An episode or season missing a wanted image falls back to its
	// series' (ArtPath). Read those series in one batch rather than one
	// title per series as each row is listed.
	if keys := a.fallbackParents(ctx, catalogTitles); len(keys) > 0 {
		parents := make(map[core.RatingKey]core.Title, len(keys))
		for _, title := range catalogTitles {
			if title.Type == core.TypeShow {
				parents[title.Key] = title
			}
		}
		missing := slices.DeleteFunc(keys, func(key core.RatingKey) bool {
			_, loaded := parents[key]
			return loaded
		})
		if batch, ok := a.Catalog.(interface {
			StoredShowArtworkParents(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)
		}); ok && len(missing) > 0 {
			if rows, err := batch.StoredShowArtworkParents(ctx, missing); err == nil {
				for _, key := range missing {
					parents[key] = rows[key]
				}
			}
		}
		ctx = context.WithValue(ctx, artworkParentPageKey{}, parents)
	}
	type listedTitle struct {
		idx     int
		req     frontend.ArtworkRequest
		entries []frontendArtworkEntry
	}
	listed := make([]listedTitle, 0, len(titles))
	withMetadata := a.Metadata != nil && frontend.ArtworkMetadataWanted(ctx)
	var lookups []artworkMetadataLookup
	for i := range titles {
		req := frontend.ArtworkRequest{Viewer: viewer, Device: device, Item: titles[i].Key}
		entries, _, err := a.entriesForPageViewer(frontend.WithArtworkTitle(ctx, &titles[i]), req, pageViewer, nil)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		listed = append(listed, listedTitle{idx: i, req: req, entries: entries})
		if withMetadata && a.meta != nil {
			for _, e := range entries {
				lookups = append(lookups, artworkMetadataLookup{request: req, image: e.image})
			}
		}
	}
	if withMetadata && a.meta != nil && len(lookups) > 0 {
		ctx = a.meta.Preload(ctx, lookups)
	}
	out := make(map[core.RatingKey][]frontend.Image, len(listed))
	for _, item := range listed {
		titleCtx := frontend.WithArtworkTitle(ctx, &titles[item.idx])
		images := make([]frontend.Image, 0, len(item.entries))
		for _, e := range item.entries {
			img := e.image
			if withMetadata {
				img = a.Metadata(titleCtx, item.req, img)
			}
			images = append(images, img)
		}
		out[item.req.Item] = images
	}
	return out, nil
}

// ListCollectionPage builds images from policy-checked collection headers and
// preloads metadata for every image on the page together.
func (a Source) ListCollectionPage(ctx context.Context, viewer *core.Viewer, device core.Device, cols []core.Collection) (map[core.RatingKey][]frontend.Image, error) {
	keys := make([]core.RatingKey, 0, len(cols))
	for _, collection := range cols {
		if artworkCollectionKey(collection.Key) {
			keys = append(keys, collection.Key)
		}
	}
	ctx = a.withOwnerArtworkKeys(ctx, keys)
	posters, err := a.collectionPagePosters(ctx, viewer, cols)
	if err != nil {
		return nil, err
	}
	type listedCollection struct {
		req     frontend.ArtworkRequest
		ctx     context.Context
		entries []frontendArtworkEntry
	}
	withMetadata := !frontend.CollectionCardArtwork(ctx) && a.Metadata != nil && frontend.ArtworkMetadataWanted(ctx)
	listed := make([]listedCollection, 0, len(cols))
	var lookups []artworkMetadataLookup
	for i := range cols {
		c := &cols[i]
		req := frontend.ArtworkRequest{Viewer: viewer, Device: device, Item: c.Key}
		listCtx := ctx
		if poster, ok := posters[c.Key]; ok {
			withPoster := *c
			withPoster.PosterPath = poster
			listCtx = frontend.WithArtworkCollection(ctx, &withPoster)
		} else if c.Key.IsHomeNetwork() || frontend.CollectionCardArtwork(ctx) || c.Key.Kind() == core.KindCollection || (!c.Upcoming && c.PosterPath != "") {
			listCtx = frontend.WithArtworkCollection(ctx, c)
		}
		entries, _, err := a.entries(listCtx, req)
		if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnauthorized) {
			continue
		}
		if err != nil {
			return nil, err
		}
		listed = append(listed, listedCollection{req: req, ctx: listCtx, entries: entries})
		if withMetadata && a.meta != nil && !c.Key.IsHomeNetwork() {
			for _, e := range entries {
				lookups = append(lookups, artworkMetadataLookup{request: req, image: e.image})
			}
		}
	}
	if len(lookups) > 0 {
		ctx = a.meta.Preload(ctx, lookups)
	}
	out := make(map[core.RatingKey][]frontend.Image, len(listed))
	for _, item := range listed {
		images := make([]frontend.Image, 0, len(item.entries))
		for _, e := range item.entries {
			img := e.image
			if withMetadata && !item.req.Item.IsHomeNetwork() {
				metadataCtx := ctx
				if col, ok := frontend.ArtworkCollection(item.ctx, item.req.Item); ok {
					metadataCtx = frontend.WithArtworkCollection(ctx, col)
				}
				img = a.Metadata(metadataCtx, item.req, img)
			}
			images = append(images, img)
		}
		out[item.req.Item] = images
	}
	return out, nil
}

// collectionPagePosters mirrors the single-image fallback for a whole page,
// checking title policy and availability once for the combined candidates.
func (a Source) collectionPagePosters(ctx context.Context, viewer *core.Viewer, cols []core.Collection) (map[core.RatingKey]string, error) {
	batch, ok := a.Collections.(interface {
		CollectionPosterCandidates(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey][]core.Title, error)
	})
	if !ok || viewer == nil || frontend.CollectionCardArtwork(ctx) {
		return nil, nil
	}
	var keys []core.RatingKey
	for _, c := range cols {
		if c.Key.Kind() == core.KindSmart && !c.Key.IsHomeNetwork() && !c.Upcoming && c.PosterPath == "" {
			keys = append(keys, c.Key)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	if policy, ok := a.Visibility.Policy.(core.UserPolicySource); ok {
		current := policy.UserPolicy(viewer)
		if current == nil || current.ID != viewer.ID {
			return nil, nil
		}
		viewer = current
	}
	ctx = core.WithCatalogViewer(ctx, viewer)
	candidates, err := batch.CollectionPosterCandidates(ctx, viewer, keys)
	if err != nil {
		return nil, err
	}
	var all []core.Title
	for _, key := range keys {
		all = append(all, candidates[key]...)
	}
	ctx = a.Visibility.PrepareTitles(ctx, viewer, all)
	var titles []core.Title
	seen := make(map[core.RatingKey]bool)
	for _, key := range keys {
		for _, title := range candidates[key] {
			if !seen[title.Key] && a.Visibility.TitleAllowedContext(ctx, viewer, &title) {
				seen[title.Key] = true
				titles = append(titles, title)
			}
		}
	}
	visible := make(map[core.RatingKey]bool)
	if len(titles) > 0 {
		vis := a.Visibility
		vis.GetTitle = a.title
		for _, title := range vis.Available(ctx, viewer, titles) {
			visible[title.Key] = vis.Playable(ctx, viewer, &title)
		}
	}
	out := make(map[core.RatingKey]string, len(candidates))
	for key, titles := range candidates {
		out[key] = ""
		for _, title := range titles {
			if visible[title.Key] {
				out[key] = title.PosterPath
				break
			}
		}
	}
	return out, nil
}

func (a Source) List(ctx context.Context, req frontend.ArtworkRequest) ([]frontend.Image, bool, error) {
	entries, complete, err := a.entries(ctx, req)
	if err != nil {
		return nil, false, err
	}
	withMetadata := !req.Item.IsHomeNetwork() && !frontend.CollectionCardArtwork(ctx) && a.Metadata != nil && frontend.ArtworkMetadataWanted(ctx)
	if withMetadata && a.meta != nil && len(entries) > 1 {
		lookups := make([]artworkMetadataLookup, len(entries))
		for i, e := range entries {
			lookups[i] = artworkMetadataLookup{request: req, image: e.image}
		}
		ctx = a.meta.Preload(ctx, lookups)
	}
	out := make([]frontend.Image, 0, len(entries))
	for _, e := range entries {
		img := e.image
		if withMetadata {
			img = a.Metadata(ctx, req, img)
		}
		out = append(out, img)
	}
	return out, complete, nil
}

// ListChannelPage resolves the current logo descriptors for a page of channels
// before loading their metadata in bounded batches. Missing or unauthorized
// channels are omitted, as with an unsuccessful List call.
func (a Source) ListChannelPage(ctx context.Context, viewer *core.Viewer, device core.Device, channels []string) map[string][]frontend.Image {
	const batchSize = 128
	withMetadata := a.Metadata != nil && frontend.ArtworkMetadataWanted(ctx) && !frontend.CollectionCardArtwork(ctx)
	out := make(map[string][]frontend.Image, len(channels))
	for keys := range slices.Chunk(channels, batchSize) {
		var lookups []artworkMetadataLookup
		for _, id := range keys {
			if _, listed := out[id]; listed {
				continue
			}
			req := frontend.ArtworkRequest{Viewer: viewer, Device: device, Channel: id}
			entries, complete, err := a.entries(ctx, req)
			if err != nil || !complete {
				continue
			}
			out[id] = make([]frontend.Image, 0, len(entries))
			for _, entry := range entries {
				if withMetadata {
					lookups = append(lookups, artworkMetadataLookup{request: req, image: entry.image})
				} else {
					out[id] = append(out[id], entry.image)
				}
			}
		}
		batchCtx := a.meta.Preload(ctx, lookups)
		for _, lookup := range lookups {
			id := lookup.request.Channel
			out[id] = append(out[id], a.Metadata(batchCtx, lookup.request, lookup.image))
		}
	}
	return out
}

var _ frontend.Artwork = Source{}

func (a Source) generatedPoster(ctx context.Context, t, virtualSeason *core.Title, kind string) (artwork.TitlePoster, bool) {
	if a.Generated == nil || frontend.GeneratedArtworkSuppressed(ctx) || virtualSeason != nil || (kind != frontend.ImagePoster && kind != frontend.ImageThumb) {
		return artwork.TitlePoster{}, false
	}
	if frontend.CalendarArtwork(ctx) && t != nil && !validRemoteArtwork(t.PosterPath) {
		title := *t
		title.PosterPath = ""
		t = &title
	}
	return artwork.ForTitle(t)
}

// undatedSearchHit reports a long-tail search hit whose release date is not
// known yet (catalog.UndatedSearchHit): search shows it, so its artwork is
// served although it is not known to be released.
func (a Source) undatedOwnerSeason(ctx context.Context, title *core.Title) bool {
	return title.Type == core.TypeSeason && title.Released.IsZero() &&
		a.OwnerArtworkVersionContext(ctx, title, frontend.ImagePoster) != ""
}

func (a Source) undatedSearchHit(ctx context.Context, key core.RatingKey) bool {
	u, ok := a.Catalog.(interface {
		UndatedSearchHit(context.Context, core.RatingKey) bool
	})
	return ok && u.UndatedSearchHit(ctx, key)
}

// fallbackParents lists the series ArtPath reads for titles: those of
// episodes and seasons without their own image of a wanted kind.
func (a Source) fallbackParents(ctx context.Context, titles []core.Title) []core.RatingKey {
	thumb := frontend.ArtworkKindWanted(ctx, frontend.ImageThumb)
	poster := frontend.ArtworkKindWanted(ctx, frontend.ImagePoster) || (thumb && !a.LandscapeThumb)
	backdrop := frontend.ArtworkKindWanted(ctx, frontend.ImageBackdrop) || (thumb && a.LandscapeThumb)
	logo := frontend.ArtworkKindWanted(ctx, frontend.ImageLogo)
	var out []core.RatingKey
	for i := range titles {
		t := &titles[i]
		if (t.Key.Kind() != core.KindEpisode || t.Type != core.TypeEpisode) &&
			(t.Key.Kind() != core.KindSeason || t.Type != core.TypeSeason) {
			continue
		}
		ownPoster := t.PosterPath != "" || (t.Type == core.TypeEpisode && t.StillPath != "")
		if (!poster || ownPoster) && (!backdrop || t.BackdropPath != "") && (!logo || t.LogoPath != "") {
			continue
		}
		pk := t.ShowKey
		if pk == 0 {
			pk = t.Key.Parent()
			if t.Type == core.TypeEpisode {
				pk = pk.Parent()
			}
		}
		if pk.Kind() == core.KindShow {
			out = append(out, pk)
		}
	}
	return out
}

// WithLandscapeThumb returns a scoped copy with the adapter-selected thumb shape.
func (a Source) WithLandscapeThumb(landscape bool) frontend.Artwork {
	a.LandscapeThumb = landscape
	return &a
}

// WithPluginItem returns a scoped copy with a surface-bound plugin item lookup.
func (a Source) WithPluginItem(fn func(context.Context, *core.User, core.Device, core.RatingKey) (*core.Title, []frontend.Image, error)) frontend.Artwork {
	a.PluginItem = fn
	return &a
}
