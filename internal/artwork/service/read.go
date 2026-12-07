package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"strings"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// Read re-enumerates under current policy and descriptors before touching bytes.
func (a Source) Read(ctx context.Context, req frontend.ArtworkRequest, img frontend.Image, transform frontend.ArtworkTransform) ([]byte, string, error) {
	ctx = kitimages.TrackCachePolicy(ctx)
	if a.LandscapeThumb {
		req.Device.Language = ""
	}
	if transform.Width < 0 || transform.Width > 4000 || transform.Height < 0 || transform.Height > 4000 || (transform.Format != "" && transform.Format != "jpeg" && transform.Format != "png") {
		return nil, "", core.ErrNotAvailable
	}
	base, rank, wide, rankErr := frontend.UnrankArtwork(img)
	if rankErr != nil {
		return nil, "", rankErr
	}
	if rank > 0 {
		if a.Discovery == nil || a.Discovery.Overlays == nil {
			return nil, "", core.ErrNotAvailable
		}
		sourceWidth := transform.Width
		if !wide && transform.Height > 0 {
			sourceWidth = max(sourceWidth, (transform.Height*2+2)/3)
		}
		source := frontend.ArtworkTransform{}
		if sourceWidth > 500 {
			source.Width = kitimages.PosterWidthBucket(sourceWidth)
		}
		data, _, err := a.Read(ctx, req, base, source)
		if err != nil {
			return nil, "", err
		}
		data, ct, err := a.Discovery.Overlays.Ranked(ctx, data, rank, wide, sourceWidth)
		if err != nil {
			return nil, "", err
		}
		return a.transform(ctx, img.Path, data, ct, transform)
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
	if req.Item.IsPluginKey() && (strings.HasPrefix(img.Path, "https://") || strings.HasPrefix(img.Path, "http://")) {
		return a.readPluginItemArt(ctx, req, img, transform)
	}
	if img.Subject == frontend.CollectionCardArtworkSubject {
		ctx = frontend.WithCollectionCardArtwork(ctx)
	}
	entries, _, err := a.entries(ctx, req)
	if err != nil {
		return nil, "", err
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
		opts := artwork.RasterOptions{Width: transform.Width, Height: transform.Height, Format: transform.Format, Blur: transform.Blur}
		if entry.channel && entry.channelLogo == "" && (transform.Format != "" || transform.Blur) {
			return a.Raster.ChannelLogo(ctx, img.Path, entry.channelNumber, entry.channelName, opts)
		}
		if entry.channel && entry.channelLogo != "" {
			if a.URLImages == nil {
				return nil, "", core.ErrNotAvailable
			}
			fetchCtx := ctx
			if trust, ok := a.LiveTV.(interface {
				ChannelLogoContext(context.Context, livetv.Channel, string, bool) context.Context
			}); ok {
				fetchCtx = trust.ChannelLogoContext(ctx, livetv.Channel{SourceID: entry.channelSourceID}, entry.channelLogo, false)
			}
			data, ct, err := a.URLImages.GetUntrustedURL(fetchCtx, entry.channelLogo)
			if err != nil {
				return nil, "", err
			}
			return a.transform(ctx, img.Path, data, ct, transform)
		}
		if entry.virtualSeason != nil {
			ctx = context.WithValue(ctx, artworkVirtualSeasonKey{}, entry.virtualSeason)
		}
		if entry.personKind != "" {
			thumb, decErr := base64.RawURLEncoding.DecodeString(entry.personID)
			if decErr != nil || len(thumb) == 0 {
				return nil, "", core.ErrNotFound
			}
			width := transform.Width
			if width <= 0 {
				width = 185
			}
			data, ct, err := a.remote(ctx, string(thumb), width)
			if err != nil || len(data) == 0 || len(data) > MaxImageBytes {
				return nil, "", core.ErrNotAvailable
			}
			return a.transform(ctx, img.Path, data, ct, transform)
		}
		data, ct, err := a.readEntry(ctx, req, entry, transform.Width)
		if err != nil || len(data) > MaxImageBytes {
			return nil, "", core.ErrNotAvailable
		}
		if len(data) == 0 {
			return nil, "", core.ErrNotFound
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
		if err != nil || len(data) > MaxImageBytes {
			return nil, "", core.ErrNotAvailable
		}
		if len(data) == 0 {
			return nil, "", core.ErrNotFound
		}
		return a.transform(ctx, img.Path, data, ct, transform)
	}
	return nil, "", core.ErrNotFound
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
			return a.URLImages.GetUntrustedURL(ctx, entry.programmePath)
		}
		return a.remote(ctx, entry.programmePath, width)
	case entry.ownerKind != "":
		return a.OwnerArtwork(ctx, req, entry.ownerKind)
	case entry.channel:
		// Recheck this channel only. Listing every channel here made a home
		// row reread the whole guide once per logo.
		c, err := a.oneChannel(ctx, req.Viewer, req.Channel)
		if err != nil {
			return nil, "", err
		}
		return []byte(fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 640 360"><rect width="640" height="360" rx="24" fill="#182d45"/><text x="40" y="125" fill="#64dfc7" font-size="68" font-family="sans-serif">%s</text><text x="40" y="220" fill="white" font-size="30" font-family="sans-serif">%s</text></svg>`, html.EscapeString(c.Number), html.EscapeString(c.Name))), "image/svg+xml", nil
	case entry.remotePath != "":
		return a.remote(ctx, entry.remotePath, width)
	case entry.generated != nil:
		p := *entry.generated
		p.Width = width
		return a.Generated.Title(ctx, p)
	case entry.discovery:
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
		if entry.image.Kind == frontend.ImageThumb {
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
				}
			}
		}
		path, defaultWidth, err := a.ArtPath(ctx, req, entry.element)
		if err != nil || path == "" {
			return nil, "", core.ErrNotFound
		}
		if width <= 0 && entry.image.Kind != frontend.ImageBackdrop && entry.image.Kind != frontend.ImageThumb && entry.image.Kind != frontend.ImageLogo {
			width = defaultWidth
		}
		return a.remote(ctx, path, width)
	}
}
func (a Source) transform(ctx context.Context, reference string, data []byte, contentType string, transform frontend.ArtworkTransform) ([]byte, string, error) {
	if strings.HasPrefix(contentType, "image/svg+xml") {
		if transform.Format == "" && !transform.Blur {
			return data, contentType, nil
		}
		key := fmt.Sprintf("svg-raster-v1/%d/%d/%s/%t", transform.Width, transform.Height, transform.Format, transform.Blur)
		return a.Images.Variant(ctx, data, contentType, key, func(ctx context.Context) ([]byte, string, error) {
			return a.Raster.Rasterize(ctx, reference, data, artwork.RasterOptions{Width: transform.Width, Height: transform.Height, Format: transform.Format, Blur: transform.Blur})
		})
	}
	return kitimages.RasterVariant(ctx, a.Images, data, contentType, transform)
}

// readPluginItemArt serves a plugin library item's own artwork URL. Plugin
// items grant their images by the URL the plugin returned, not by a
// catalogue artwork reference; the URL must be one of the item's own.
func (a Source) readPluginItemArt(ctx context.Context, req frontend.ArtworkRequest, img frontend.Image, transform frontend.ArtworkTransform) ([]byte, string, error) {
	if req.Viewer == nil {
		return nil, "", core.ErrUnauthorized
	}
	t, err := a.title(ctx, req.Item)
	if err != nil || t == nil {
		return nil, "", core.ErrNotFound
	}
	own := false
	for _, p := range []string{t.PosterPath, t.BackdropPath, t.StillPath, t.LogoPath} {
		if p != "" && p == img.Path {
			own = true
			break
		}
	}
	if !own {
		return nil, "", core.ErrUnauthorized
	}
	data, ct, err := a.remote(ctx, img.Path, transform.Width)
	if err != nil || len(data) == 0 || len(data) > MaxImageBytes {
		return nil, "", core.ErrNotAvailable
	}
	return a.transform(ctx, img.Path, data, ct, transform)
}
