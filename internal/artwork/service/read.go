package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// Read re-enumerates under current policy and descriptors before touching bytes.
func (a Source) Read(ctx context.Context, req frontend.ArtworkRequest, img frontend.Image, transform frontend.ArtworkTransform) ([]byte, string, error) {
	ctx = kitimages.TrackCachePolicy(ctx)
	ctx = artwork.WithArtworkRole(ctx, img.Kind)
	// The hashing worker reads an image a client was just served; the keep
	// decision was made for that read.
	if a.Keep != nil && req.Viewer != nil && req.Item != 0 && !metadataRead(ctx) && a.Keep(ctx, req.Item) {
		ctx = artwork.WithKeptArtwork(ctx)
	}
	viewerLang := req.Device.Language
	if a.LandscapeThumb {
		req.Device.Language = ""
	}
	if transform.Width < 0 || transform.Width > 4000 || transform.Height < 0 || transform.Height > 4000 || (transform.Format != "" && transform.Format != "jpeg" && transform.Format != "png") {
		return nil, "", core.ErrNotAvailable
	}
	if transform.Fit {
		ctx = kitimages.WithRasterFit(ctx)
	}
	base, rank, wide, rankErr := frontend.UnrankArtwork(img)
	if rankErr != nil {
		return nil, "", rankErr
	}
	if rank > 0 {
		if a.Discovery == nil || a.Discovery.Overlays == nil {
			return nil, "", core.ErrNotAvailable
		}
		sourceWidth := artworkSourceWidth(transform)
		if !wide && transform.Height > 0 {
			sourceWidth = max(sourceWidth, (transform.Height*2+2)/3)
		}
		source := frontend.ArtworkTransform{}
		sourceCtx := ctx
		if !wide && sourceWidth > 0 {
			sourceCtx = kitimages.WithPosterRenderSource(ctx)
			source = frontend.ArtworkTransform{Width: sourceWidth}
		} else if sourceWidth > 500 {
			source.Width = kitimages.PosterWidthBucket(sourceWidth)
			source.Fit = true
		}
		data, _, err := a.Read(sourceCtx, req, base, source)
		if err != nil {
			return nil, "", err
		}
		var ct string
		if wide {
			data, ct, err = a.Discovery.Overlays.Ranked(ctx, data, rank, true, sourceWidth)
		} else {
			data, ct, err = a.Discovery.Overlays.RankedPoster(ctx, data, rank, sourceWidth)
		}
		if err != nil {
			return nil, "", err
		}
		return a.transform(ctx, img.Path, data, ct, transform)
	}
	wcBase, wideCard, wcErr := frontend.UnwrapWideCardArtwork(img)
	if wcErr != nil {
		return nil, "", wcErr
	}
	if wideCard {
		return a.readWideCard(ctx, req, wcBase, img, transform, viewerLang)
	}
	if strings.HasPrefix(img.Path, frontend.ViewerAvatarPrefix) {
		if a.ViewerAvatar == nil {
			return nil, "", core.ErrNotAvailable
		}
		current, ok := frontend.ViewerAvatarImage(req.Viewer)
		if !ok || !frontend.SameImage(current, img) {
			return nil, "", core.ErrUnauthorized
		}
		data, ct, err := a.ViewerAvatar(ctx, req.Viewer)
		if err != nil {
			return nil, "", err
		}
		return a.transform(ctx, img.Path, data, ct, transform)
	}
	if strings.HasPrefix(img.Path, frontend.LibraryLiveThumbPrefix) {
		if a.LibraryLiveThumb == nil || a.URLImages == nil {
			return nil, "", core.ErrNotAvailable
		}
		rawURL, err := a.LibraryLiveThumb(ctx, req.Viewer, img.Subject, img.Path)
		if err != nil {
			return nil, "", err
		}
		data, ct, err := a.URLImages.GetUntrustedURL(ctx, rawURL)
		if err != nil {
			return nil, "", err
		}
		return a.transform(ctx, img.Path, data, ct, transform)
	}
	if strings.HasPrefix(img.Path, frontend.PluginImagePrefix) {
		if a.PluginImage == nil || a.URLImages == nil {
			return nil, "", core.ErrNotAvailable
		}
		rawURL, err := a.PluginImage(ctx, req.Viewer, img.Subject, img.Path)
		if err != nil {
			return nil, "", err
		}
		data, ct, err := a.URLImages.GetUntrustedURL(ctx, rawURL)
		if err != nil {
			return nil, "", err
		}
		return a.transform(ctx, img.Path, data, ct, transform)
	}
	if strings.HasPrefix(img.Path, frontend.LibraryCollagePrefix) {
		data, err := a.readLibraryCollage(img.Path)
		if err != nil {
			return nil, "", err
		}
		return a.transform(ctx, img.Path, data, "image/jpeg", transform)
	}
	if req.Item.IsPluginKey() && (strings.HasPrefix(img.Path, core.KindArtworkBlobPrefix) ||
		strings.HasPrefix(img.Path, "https://") || strings.HasPrefix(img.Path, "http://")) {
		return a.readPluginItemArt(ctx, req, img, transform)
	}
	if img.Subject == frontend.CollectionCardArtworkSubject {
		ctx = frontend.WithCollectionCardArtwork(ctx)
	}
	if req.Item.IsHomeNetwork() {
		ctx = context.WithValue(ctx, includeNetworkFallbackKey{}, true)
	}
	var title *core.Title
	var coldTitle **core.Title
	if (img.Kind == frontend.ImagePoster || img.Kind == frontend.ImageThumb) && req.Device.Language != "" &&
		!metadataRead(ctx) && a.RefreshArtworkAccess != nil && a.Discovery != nil && a.Discovery.RecoverArtworkFn != nil {
		coldTitle = &title
	}
	entries, _, err := a.entriesForPageViewer(ctx, req, nil, coldTitle)
	if err != nil {
		return nil, "", err
	}
	if title != nil && !slices.ContainsFunc(entries, func(e frontendArtworkEntry) bool { return frontend.SameImage(e.image, img) }) {
		if recovered, ok := a.Discovery.RecoverArtworkFn(ctx, title, req.Device.Language); ok {
			// The lookup may have crossed provider I/O. Recheck durable access
			// and the current title before comparing the same image descriptor.
			ctx = context.WithValue(frontend.WithFreshRequestMemo(reqmemo.With(recovered)), visMemoKey{}, &visMemo{})
			ctx, req.Viewer, err = a.RefreshArtworkAccess(ctx, req)
			if err != nil {
				return nil, "", err
			}
			entries, _, err = a.entries(ctx, req)
			if err != nil {
				return nil, "", err
			}
		}
	}
	for _, entry := range entries {
		if !frontend.SameImage(entry.image, img) {
			continue
		}
		if policy, ok := a.Visibility.Policy.(core.UserPolicySource); ok {
			viewer := policy.UserPolicy(req.Viewer)
			if viewer == nil || viewer.ID != req.Viewer.ID {
				return nil, "", core.ErrUnauthorized
			}
			req.Viewer = viewer
		}
		if entry.ultra != nil {
			return RenderUltraBlur(*entry.ultra, transform)
		}
		if channel := entry.channel; channel != nil {
			data, ct, err := a.readChannelLogo(ctx, *channel)
			if err != nil {
				return nil, "", err
			}
			if len(data) > 0 {
				return a.transform(ctx, img.Path, data, ct, transform)
			}
			if transform.Format != "" || transform.Blur {
				opts := artwork.RasterOptions{Width: transform.Width, Height: transform.Height, Format: transform.Format, Blur: transform.Blur}
				return a.Raster.ChannelLogo(ctx, img.Path, channel.Number, channel.Name, opts)
			}
		}
		if entry.virtualSeason != nil {
			ctx = context.WithValue(ctx, artworkVirtualSeasonKey{}, entry.virtualSeason)
		}
		if entry.personKind != "" {
			thumb, decErr := base64.RawURLEncoding.DecodeString(entry.personID)
			if decErr != nil || len(thumb) == 0 {
				return nil, "", core.ErrNotFound
			}
			width := artworkSourceWidth(transform)
			if width <= 0 {
				width = 185
			}
			data, ct, err := a.remote(ctx, string(thumb), width)
			if err != nil {
				return nil, "", artworkReadError(err)
			}
			if len(data) == 0 {
				return nil, "", core.ErrNotFound
			}
			if len(data) > MaxImageBytes {
				return nil, "", core.ErrNotAvailable
			}
			return a.transform(ctx, img.Path, data, ct, transform)
		}
		data, ct, err := a.readEntry(ctx, req, entry, artworkSourceWidth(transform))
		if err != nil {
			return nil, "", artworkReadError(err)
		}
		if len(data) > MaxImageBytes {
			return nil, "", core.ErrNotAvailable
		}
		if len(data) == 0 {
			return nil, "", core.ErrNotFound
		}
		if strings.HasPrefix(ct, "image/svg+xml") && transform.Format == "" &&
			(req.Item.IsHomeNetwork() || img.Subject == frontend.CollectionCardArtworkSubject) {
			transform.Format = "png"
		}
		if kitimages.HasPosterRenderSource(ctx) && (img.Kind == frontend.ImagePoster || img.Kind == frontend.ImageThumb) {
			return data, ct, nil
		}
		return a.transform(ctx, img.Path, data, ct, transform)
	}
	if img.Kind == frontend.ImagePerson {
		if data, ct, err := a.readFreshPortrait(ctx, req, img, transform); err == nil || !errors.Is(err, core.ErrNotFound) {
			return data, ct, err
		}
	}
	return nil, "", core.ErrUnauthorized
}

func artworkReadError(err error) error {
	if errors.Is(err, core.ErrNotFound) || errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, artwork.ErrNotFound) || errors.Is(err, ErrRemoteImageNotFound) {
		return core.ErrNotFound
	}
	return core.ErrNotAvailable
}

// Resolve the guide icon on image reads so listing channel cards stays cheap.
func (a Source) readChannelLogo(ctx context.Context, channel livetv.Channel) ([]byte, string, error) {
	if a.URLImages == nil {
		if channel.Logo != "" {
			return nil, "", core.ErrNotAvailable
		}
		return nil, "", nil
	}
	trust, _ := a.LiveTV.(interface {
		ChannelLogoContext(context.Context, livetv.Channel, string, bool) context.Context
	})
	fetch := func(raw string, guide bool) ([]byte, string, error) {
		fetchCtx := ctx
		if trust != nil {
			fetchCtx = trust.ChannelLogoContext(ctx, channel, raw, guide)
		}
		return a.URLImages.GetUntrustedURL(fetchCtx, raw)
	}
	var err error
	if channel.Logo != "" {
		var data []byte
		var ct string
		data, ct, err = fetch(channel.Logo, false)
		if err == nil && len(data) > 0 {
			return data, ct, nil
		}
	}
	if guide, ok := a.LiveTV.(interface {
		GuideChannelLogo(context.Context, livetv.Channel) string
	}); ok && channel.GuideID != "" {
		if logo := guide.GuideChannelLogo(ctx, channel); logo != "" && logo != channel.Logo {
			return fetch(logo, true)
		}
	}
	return nil, "", err
}

// readFreshPortrait loads the stored title again when the minute cache does
// not yet list a credit that was just written, then fetches that thumb the
// same way other remote artwork does.
func (a Source) readFreshPortrait(ctx context.Context, req frontend.ArtworkRequest, img frontend.Image, transform frontend.ArtworkTransform) ([]byte, string, error) {
	fresh, ok := a.Catalog.(interface {
		RefreshStoredTitle(context.Context, core.RatingKey) (*core.Title, error)
	})
	if !ok {
		return nil, "", core.ErrNotFound
	}
	title, err := fresh.RefreshStoredTitle(ctx, req.Item)
	if err != nil || title == nil || !title.IsReleased(a.now()) || !a.visible(ctx, req.Viewer, title) {
		if err == nil {
			err = core.ErrNotFound
		}
		return nil, "", err
	}
	for _, portrait := range creditedPortraits(*title) {
		ref := artworkReference(req, frontend.ImagePerson, portrait.source)
		candidate := frontend.Image{Kind: frontend.ImagePerson, Path: ref, Tag: ref, Subject: portrait.subject}
		if !frontend.SameImage(candidate, img) {
			continue
		}
		data, ct, err := a.remote(ctx, portrait.thumb, 185)
		if err != nil {
			return nil, "", artworkReadError(err)
		}
		if len(data) > MaxImageBytes {
			return nil, "", core.ErrNotAvailable
		}
		if len(data) == 0 {
			return nil, "", core.ErrNotFound
		}
		return a.transform(ctx, img.Path, data, ct, transform)
	}
	return nil, "", core.ErrNotFound
}

// Width alone cannot select the source for height-only and cover requests.
func artworkSourceWidth(transform frontend.ArtworkTransform) int {
	if transform.Height > 0 && (transform.Width == 0 || transform.Cover) {
		return 4000 // request native pixels and let the final transform fit the box
	}
	return transform.Width
}

// ReadProjectedPluginArtwork is for protocol readers that have already
// authorized access and selected an image from the projected item.
func (a Source) ReadProjectedPluginArtwork(ctx context.Context, pluginID, path string) ([]byte, string, error) {
	if a.PluginItemArtwork == nil {
		return nil, "", core.ErrNotAvailable
	}
	return a.PluginItemArtwork(ctx, pluginID, path)
}

func (a Source) remote(ctx context.Context, path string, width int) ([]byte, string, error) {
	// Plugin items (and any other source) can carry absolute artwork URLs;
	// fetch those through the untrusted-URL client, like programme and
	// channel art, instead of treating them as a TMDB path.
	if strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
		if a.URLImages == nil {
			return nil, "", core.ErrNotAvailable
		}
		return a.URLImages.GetUntrustedURL(ctx, path)
	}
	if a.Images == nil || a.ImageURL == nil {
		return nil, "", core.ErrNotAvailable
	}
	image, err := a.Images.Get(ctx, a.ImageURL(path, TMDBSize(width)), a.now())
	if err != nil {
		return nil, "", err
	}
	return image.Data, image.ContentType, nil
}
func (a Source) readEntry(ctx context.Context, req frontend.ArtworkRequest, entry frontendArtworkEntry, width int) ([]byte, string, error) {
	switch {
	case entry.personalFileID > 0:
		if a.PersonalPoster == nil {
			return nil, "", core.ErrNotAvailable
		}
		return a.PersonalPoster(ctx, req.Viewer, entry.personalFileID)
	case req.CatchUp && entry.programme != nil:
		return a.readCatchUpPoster(ctx, req, *entry.programme)
	case entry.programmeTitle != "":
		if a.Raster == nil {
			return nil, "", core.ErrNotAvailable
		}
		return a.Raster.ChannelLogo(ctx, entry.image.Path, "", entry.programmeTitle, artwork.RasterOptions{Format: "png", Width: width})
	case entry.programmePath != "":
		if key, element, ok := livetv.ParseArtworkRef(entry.programmePath); ok {
			titleReq := frontend.ArtworkRequest{Viewer: req.Viewer, Device: req.Device, Item: key}
			images, _, err := a.List(frontend.WithoutArtworkMetadata(ctx), titleReq)
			if err != nil {
				return nil, "", err
			}
			for _, img := range images {
				if element == "poster" && img.Kind == frontend.ImagePoster ||
					element == "art" && (img.Kind == frontend.ImageBackdrop || img.Kind == frontend.ImageStill) {
					return a.Read(ctx, titleReq, img, frontend.ArtworkTransform{Width: width})
				}
			}
			return nil, "", core.ErrNotFound
		}
		if strings.HasPrefix(entry.programmePath, "https://") || strings.HasPrefix(entry.programmePath, "http://") {
			if a.URLImages == nil {
				return nil, "", core.ErrNotAvailable
			}
			if trust, ok := a.LiveTV.(interface {
				ProgrammeArtworkContext(context.Context, livetv.Programme, string) context.Context
			}); ok && entry.programme != nil {
				ctx = trust.ProgrammeArtworkContext(ctx, *entry.programme, entry.programmePath)
			}
			return a.URLImages.GetUntrustedURL(ctx, entry.programmePath)
		}
		return a.remote(ctx, entry.programmePath, width)
	case entry.ownerKind != "":
		if entry.discovery && a.Discovery != nil {
			if t, err := a.title(ctx, req.Item); err == nil && a.visible(ctx, req.Viewer, t) {
				ctx := a.Discovery.WithArtworkCredits(ctx, t)
				if data, ct, err := a.Discovery.RenderArtworkSized(ctx, req.Viewer, t, "poster", req.Device.Language, kitimages.PosterWidthBucket(width)); err == nil {
					return data, ct, nil
				}
			}
		}
		return a.OwnerArtwork(ctx, req, entry.ownerKind)
	case entry.channel != nil:
		// Recheck this channel only. Listing every channel here made a home
		// row reread the whole guide once per logo.
		c, err := a.oneChannel(ctx, req.Viewer, req.Channel)
		if err != nil {
			return nil, "", err
		}
		return []byte(fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 640 360"><rect width="640" height="360" rx="24" fill="#182d45"/><text x="40" y="125" fill="#64dfc7" font-size="68" font-family="sans-serif">%s</text><text x="40" y="220" fill="white" font-size="30" font-family="sans-serif">%s</text></svg>`, html.EscapeString(c.Number), html.EscapeString(c.Name))), "image/svg+xml", nil
	case entry.remotePath != "":
		if strings.HasPrefix(entry.remotePath, core.KindArtworkBlobPrefix) && entry.pluginLibrary > 0 && a.PluginArtworkURL != nil {
			return a.PluginArtworkURL(ctx, entry.pluginLibrary, entry.remotePath)
		}
		hasQuerySecret := core.HasPluginQuerySecret(entry.remotePath)
		if strings.HasPrefix(entry.remotePath, "https://") || strings.HasPrefix(entry.remotePath, "http://") {
			if entry.pluginID != "" && a.PluginItemArtwork != nil {
				return a.PluginItemArtwork(ctx, entry.pluginID, entry.remotePath)
			}
			if (req.PluginNetwork || hasQuerySecret) && a.PluginArtworkURL != nil {
				return a.PluginArtworkURL(ctx, entry.pluginLibrary, entry.remotePath)
			}
		}
		if hasQuerySecret {
			return nil, "", core.ErrNotAvailable
		}
		return a.remote(ctx, entry.remotePath, width)
	case entry.generated != nil:
		p := *entry.generated
		p.Width = width
		return a.Generated.Title(ctx, p)
	case entry.discovery:
		if entry.discoveryContext != nil {
			ctx = entry.discoveryContext
		}
		t, err := a.title(ctx, req.Item)
		if err != nil || req.Viewer == nil || !a.visible(ctx, req.Viewer, t) {
			return nil, "", core.ErrNotFound
		}
		t, _, err = a.Discovery.PrepareArtwork(ctx, req.Viewer, t, req.Device.Language)
		if err != nil {
			return nil, "", err
		}
		// Backdrops and logos bypass fixed-size renderers; cache the selected
		// source variant and preserve its bytes until a transform is needed.
		if entry.discoveryKind == "backdrop" {
			_, path := a.Discovery.Overlays.Paths(ctx, req.Viewer, t, req.Device.Language)
			return a.remote(ctx, path, width)
		}
		if entry.image.Kind == frontend.ImageThumb && (!a.UsesOrderedPosters() ||
			(t.Type != core.TypeMovie && t.Type != core.TypeShow)) {
			path, _ := a.Discovery.Overlays.Paths(ctx, req.Viewer, t, req.Device.Language)
			return a.remote(ctx, path, width)
		}
		if entry.discoveryKind == "logo" {
			return a.remote(ctx, t.LogoPath, width)
		}
		return a.Discovery.RenderArtworkSized(ctx, req.Viewer, t, entry.discoveryKind, req.Device.Language, kitimages.PosterWidthBucket(width))
	case entry.personKind != "":
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		t, err := a.title(ctx, req.Item)
		if err != nil || t == nil || !t.IsReleased(a.now()) || !a.visible(ctx, req.Viewer, t) {
			return nil, "", core.ErrNotFound
		}
		var people []core.Person
		switch entry.personKind {
		case "actor":
			people = t.Cast
		case "director":
			people = t.Directors
		case "writer":
			people = t.Writers
		default:
			return nil, "", core.ErrNotFound
		}
		raw, err := base64.RawURLEncoding.DecodeString(entry.personID)
		if err != nil || len(raw) == 0 {
			return nil, "", core.ErrNotFound
		}
		for _, person := range people {
			if person.ThumbPath == string(raw) {
				return a.remote(ctx, person.ThumbPath, 185)
			}
		}
		return nil, "", core.ErrNotFound
	default:
		if req.Item.Kind() == core.KindSmart {
			if art, ok := a.Collections.(interface {
				CollectionArtwork(context.Context, *core.User, core.RatingKey, string, int) ([]byte, string, bool, error)
			}); ok {
				if _, err := a.collection(ctx, req); err == nil {
					data, ct, ok, err := art.CollectionArtwork(ctx, req.Viewer, req.Item, entry.element, width)
					if err == nil && ok && len(data) > 0 {
						return data, ct, nil
					}
					if req.Item.IsHomeNetwork() && err != nil {
						return nil, "", err
					}
				}
			}
		}
		if req.Item.IsHomeNetwork() {
			return nil, "", core.ErrNotFound
		}
		path, defaultWidth, err := a.ArtPath(ctx, req, entry.element)
		if err != nil || path == "" {
			return nil, "", core.ErrNotFound
		}
		if width <= 0 && entry.image.Kind != frontend.ImageBackdrop && entry.image.Kind != frontend.ImageThumb && entry.image.Kind != frontend.ImageLogo {
			width = defaultWidth
		}
		if (entry.image.Kind == frontend.ImagePoster || entry.image.Kind == frontend.ImageThumb) &&
			(req.Item.Kind() == core.KindMovie || req.Item.Kind() == core.KindShow) {
			if cache, ok := a.Images.(frontend.CatalogPosterCache); ok {
				if title, err := a.title(ctx, req.Item); err == nil && title.PosterPath == path {
					data, ct, err := cache.GetCatalogPoster(ctx, title, path, req.Device.Language, width)
					if err == nil {
						return data, ct, nil
					}
				}
			}
		}
		return a.remote(ctx, path, width)
	}
}
func (a Source) transform(ctx context.Context, reference string, data []byte, contentType string, transform frontend.ArtworkTransform) ([]byte, string, error) {
	if cache, ok := a.Images.(interface {
		BucketForRole(context.Context, int) int
	}); ok && !strings.HasPrefix(reference, frontend.ViewerAvatarPrefix) && !transform.Cover && !transform.Upscale {
		transform.Width = cache.BucketForRole(ctx, transform.Width)
		transform.Height = cache.BucketForRole(ctx, transform.Height)
	}
	cache, _ := a.Images.(kitimages.VariantCache)
	if strings.HasPrefix(contentType, "image/svg+xml") {
		if transform.Format == "" && !transform.Blur {
			return data, contentType, nil
		}
		render := func(ctx context.Context) ([]byte, string, error) {
			return a.Raster.Rasterize(ctx, reference, data, artwork.RasterOptions{Width: transform.Width, Height: transform.Height, Format: transform.Format, Blur: transform.Blur})
		}
		if cache == nil {
			return render(ctx)
		}
		key := fmt.Sprintf("svg-raster-v1/%d/%d/%s/%t", transform.Width, transform.Height, transform.Format, transform.Blur)
		return cache.Variant(ctx, data, contentType, key, render)
	}
	return kitimages.RasterVariant(ctx, cache, data, contentType, transform)
}

// readPluginItemArt serves a plugin library item's own artwork URL. Plugin
// items grant their images by the URL the plugin returned, not by a
// catalogue artwork reference; the URL must be one of the item's own.
func (a Source) readPluginItemArt(ctx context.Context, req frontend.ArtworkRequest, img frontend.Image, transform frontend.ArtworkTransform) ([]byte, string, error) {
	if req.Viewer == nil {
		return nil, "", core.ErrUnauthorized
	}
	var t *core.Title
	var rawImages []frontend.Image
	var err error
	pluginOwned := a.PluginItemArtwork != nil || strings.HasPrefix(img.Path, core.KindArtworkBlobPrefix)
	if pluginOwned && a.PluginItem == nil {
		return nil, "", core.ErrNotAvailable
	}
	if a.PluginItem != nil && (req.PluginNetwork || pluginOwned) {
		t, rawImages, err = a.PluginItem(ctx, req.Viewer, req.Device, req.Item)
	} else {
		t, err = a.title(ctx, req.Item)
	}
	if err != nil || t == nil || t.Key != req.Item {
		return nil, "", core.ErrNotFound
	}
	own := false
	for _, p := range []string{t.PosterPath, t.ThumbPath, t.BackdropPath, t.StillPath, t.LogoPath} {
		if p != "" && p == img.Path {
			own = true
			break
		}
	}
	if !own {
		for _, raw := range rawImages {
			if strings.TrimSpace(raw.Path) == img.Path {
				own = true
				break
			}
		}
	}
	if !own && req.PluginNetwork {
		for _, caaURL := range t.CoverArtArchiveURLs() {
			if caaURL == img.Path {
				own = true
				break
			}
		}
	}
	if !own {
		return nil, "", core.ErrUnauthorized
	}
	path := frontendArtworkEntry{remotePath: img.Path, pluginLibrary: t.LibraryID, pluginID: t.ItemRef.Plugin()}
	data, ct, err := a.readEntry(ctx, req, path, transform.Width)
	if err != nil || len(data) == 0 || len(data) > MaxImageBytes {
		return nil, "", core.ErrNotAvailable
	}
	return a.transform(ctx, img.Path, data, ct, transform)
}
