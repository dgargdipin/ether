package discovery

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork/selection"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/overlays"
)

// ArtworkSelection contains shared selection facts; adapters own image URLs.
type ArtworkSelection = frontend.DiscoveryArtworkSelection

// SelectArtwork never waits for localization or remote catalogue/image work.
func (d *Features) SelectArtwork(ctx context.Context, viewer *core.User, t *core.Title, lang string) ArtworkSelection {
	out := ArtworkSelection{Title: t}
	if d == nil || d.Overlays == nil || viewer == nil || t == nil {
		return out
	}
	cfg, _ := d.Overlays.Settings(ctx)
	out.Enabled = cfg.Enabled
	out.PinnedChildPath = d.Overlays.PinnedChildArtworkPath(ctx, t)
	out.ReleaseFrame = cfg.Enabled && cfg.StatusFrame != nil && cfg.StatusFrame.Enabled
	if d.localizesArtwork(cfg, t) && lang != "" {
		localized := recoveredArtwork(ctx, t, lang)
		if localized == nil {
			localized = d.CachedLocalized(t, lang)
		}
		if localized != nil {
			out.Title = localized
		}
	}
	var version string
	versionLoaded := false
	overlayVersion := func() string {
		if !versionLoaded {
			version, out.ReleaseLabel = d.Overlays.VersionWithReleaseLabel(ctx, viewer, out.Title, lang)
			versionLoaded = true
		}
		return version
	}
	slot, path := frontend.ImagePoster, out.Title.PosterPath
	if out.Title.Type == core.TypeEpisode {
		slot, path = frontend.ImageStill, out.Title.StillPath
	}
	owner := d.Overlays.OwnerArtworkVersion(ctx, out.Title, slot) != ""
	hasBase := path != "" || out.PinnedChildPath != "" || owner
	hasOverlays := cfg.Enabled && (out.Title.Type != core.TypeEpisode || cfg.BadgesOnEpisodes())
	customPosters := d.Overlays.CustomPostersEnabled() && (out.Title.Type == core.TypeMovie || out.Title.Type == core.TypeShow)
	if hasOverlays && hasBase || customPosters {
		out.PosterVersion = overlayVersion()
	}
	if cfg.Enabled {
		_, out.BackdropPath, out.BackdropPinned = d.Overlays.PathsWithBackdropPin(ctx, viewer, out.Title, lang)
		if out.BackdropPath != "" && out.BackdropPath != t.BackdropPath {
			out.BackdropVersion = overlayVersion()
		}
		if out.Title.LogoPath != "" {
			out.LogoVersion = overlayVersion()
		}
	}
	return out
}

func (d *Features) localizesArtwork(cfg overlays.Settings, t *core.Title) bool {
	return cfg.Enabled && cfg.Localize && d.Localize != nil && (t.Type != core.TypeEpisode || cfg.BadgesOnEpisodes())
}

type recoveredArtworkKey struct{}

type recoveredLocalization struct {
	key    discoveryKey
	fields localizedFields
}

func recoveredArtwork(ctx context.Context, t *core.Title, lang string) *core.Title {
	if recovered, ok := ctx.Value(recoveredArtworkKey{}).(recoveredLocalization); ok &&
		recovered.key == localizedKey(t, selection.Locale(lang)) {
		return recovered.fields.apply(t)
	}
	return nil
}

// RecoverArtwork resolves the original locale of an authorized poster when its
// descriptor no longer matches the in-memory selection. The caller must check
// current access and match the descriptor again before it can serve bytes.
func (d *Features) RecoverArtwork(ctx context.Context, t *core.Title, lang string) (context.Context, bool) {
	lang = selection.Locale(lang)
	if d.Overlays == nil || lang == "" {
		return ctx, false
	}
	cfg, _ := d.Overlays.Settings(ctx)
	if !d.localizesArtwork(cfg, t) {
		return ctx, false
	}
	localized := d.CachedLocalized(t, lang)
	if localized == nil {
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		var err error
		localized, err = d.Localize(bounded, t, lang)
		if err != nil || localized == nil {
			return ctx, false
		}
	}
	result := recoveredLocalization{key: localizedKey(t, lang), fields: localizationFields(localized)}
	// Keep this answer for the match and render even if the LRU budget is zero.
	return context.WithValue(ctx, recoveredArtworkKey{}, result), true
}

// PrepareArtwork performs bounded localization for an authorized image read.
// Versioning precedes rendering, so protocol adapters can retain conditional GET.
func (d *Features) PrepareArtwork(ctx context.Context, viewer *core.User, t *core.Title, lang string) (*core.Title, string, error) {
	if d == nil || d.Overlays == nil {
		return nil, "", core.ErrNotFound
	}
	cfg, _ := d.Overlays.Settings(ctx)
	if d.localizesArtwork(cfg, t) {
		localized := recoveredArtwork(ctx, t, lang)
		if localized == nil {
			bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
			var err error
			localized, err = d.Localize(bounded, t, lang)
			cancel()
			if err != nil {
				localized = nil
			}
		}
		if localized != nil {
			t = localized
		}
	}
	return t, d.Overlays.Version(ctx, viewer, t, lang), nil
}

func (d *Features) RenderArtwork(ctx context.Context, viewer *core.User, t *core.Title, kind, lang string) ([]byte, string, error) {
	return d.RenderArtworkSized(ctx, viewer, t, kind, lang, 0)
}

func (d *Features) RenderArtworkSized(ctx context.Context, viewer *core.User, t *core.Title, kind, lang string, width int) ([]byte, string, error) {
	if d == nil || d.Overlays == nil {
		return nil, "", core.ErrNotFound
	}
	switch kind {
	case "backdrop":
		return d.Overlays.Backdrop(ctx, viewer, t, lang)
	case "logo":
		return d.Overlays.Logo(ctx, t)
	default:
		return d.Overlays.PosterSized(ctx, viewer, t, lang, width)
	}
}
