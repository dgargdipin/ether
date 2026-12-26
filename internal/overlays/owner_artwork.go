package overlays

import (
	"context"
	"maps"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
)

func studioArtworkKind(t *core.Title, landscape bool) string {
	if t.Type == core.TypeEpisode {
		return "still"
	}
	if landscape {
		return "backdrop"
	}
	return "poster"
}

func (s *Service) ownerArtwork(ctx context.Context, t *core.Title, kind string) ([]byte, string, error) {
	if s.o.OwnerArtwork == nil {
		return nil, "", core.ErrNotFound
	}
	return s.o.OwnerArtwork(ctx, t, kind)
}

// Credit the owner image that actually won source selection. This is called
// only for the Studio canvas, before composition can alter the original bytes.
func (s *Service) creditMediuxArtwork(ctx context.Context, preview *canvasPreview, t *core.Title, kind string, data []byte) {
	if preview != nil && s.o.MediuxAttribution != nil && len(data) != 0 {
		preview.MediuxAttribution = s.o.MediuxAttribution(ctx, t, kind, data)
	}
}

func (s *Service) skipTitleLayers(ctx context.Context, t *core.Title, kind string) bool {
	return s.o.SkipTitleLayers != nil && s.o.SkipTitleLayers(ctx, t, kind)
}

func withoutTitleLayers(cfg Settings) Settings {
	cfg.Vignette = ""
	if cfg.Canvas != nil {
		design := *cfg.Canvas
		design.Objects = maps.Clone(design.Objects)
		if design.Objects == nil {
			design.Objects = make(map[string]ObjectPlacement)
		}
		ids := []string{"logo", "vignette"}
		if design.LandscapeLook != nil {
			ids = append(ids, "landscape-shade")
		}
		for _, id := range ids {
			object := design.Objects[id]
			object.Hidden = true
			design.Objects[id] = object
		}
		cfg.Canvas = &design
	}
	return cfg
}

func (s *Service) stillPath(ctx context.Context, t *core.Title) string {
	if path := s.PinnedChildArtworkPath(ctx, t); path != "" {
		return path
	}
	return t.StillPath
}

// Apply pin-only requests without clearing the saved variants from older clients.
func (s *Service) patchArtwork(ctx context.Context, key core.RatingKey, poster, backdrop, still *string) (Artwork, error) {
	v, err := s.Artwork(ctx, key)
	if err != nil {
		return v, err
	}
	if poster != nil {
		v.PinnedPoster = *poster
	}
	if backdrop != nil {
		v.PinnedBackdrop = *backdrop
	}
	if still != nil {
		v.PinnedStill = *still
	}
	return v, s.SaveArtwork(ctx, key, v)
}

// PinnedChildArtworkPath supplies the explicitly selected metadata image for
// season and episode artwork. Owners' uploaded images still take precedence.
func (s *Service) PinnedChildArtworkPath(ctx context.Context, t *core.Title) string {
	if t == nil || t.Type != core.TypeSeason && t.Type != core.TypeEpisode {
		return ""
	}
	v, err := s.Artwork(ctx, t.Key)
	if err != nil {
		return ""
	}
	if t.Type == core.TypeEpisode {
		return v.PinnedStill
	}
	return v.PinnedPoster
}

type studioPosterSource interface {
	GetPosterForStudio(context.Context, *core.Title, string, string, int, func(context.Context) string) (artwork.PosterImage, error)
}

func (s *Service) orderedStudioPosterSource(t *core.Title) studioPosterSource {
	if t.Key.Kind() == core.KindCollection || t.Key.Kind() == core.KindSmart || t.Type != core.TypeMovie && t.Type != core.TypeShow {
		return nil
	}
	source, _ := s.o.Images.(studioPosterSource)
	return source
}

func (s *Service) orderedStudioPoster(ctx context.Context, source studioPosterSource, u *core.User, t *core.Title, cfg Settings, lang string, width int, studio bool) (artwork.PosterImage, []byte, error) {
	path := t.PosterPath
	var fanartPin string
	if cfg.Enabled {
		art := s.resolveArtwork(ctx, u, t, cfg, lang, false, artworkTargetPoster)
		path = art.FallbackPoster
		if art.PosterPinned && fanartArtworkPath(path) && validVariantPath(path) {
			fanartPin, path = path, t.PosterPath
		}
	}
	var logo []byte
	var textless func(context.Context) string
	if studio && cfg.ArtworkMode == ArtworkModeTextlessOnly {
		textless = func(ctx context.Context) string {
			art := s.resolveArtwork(ctx, u, t, cfg, lang, true, artworkTargetPoster)
			if art.PosterTextless {
				return art.Poster
			}
			return ""
		}
	} else if studio && cfg.ArtworkMode == ArtworkModeTextless && (cfg.Canvas == nil || !cfg.Canvas.isHidden("logo")) {
		textless = func(ctx context.Context) string {
			art := s.resolveArtwork(ctx, u, t, cfg, lang, true, artworkTargetPoster)
			if art.PosterTextless {
				logo = s.loadClearlogo(ctx, t)
				if len(logo) != 0 || cfg.wantsStudioTitle(t) {
					return art.Poster
				}
			}
			return ""
		}
	}
	image, err := source.GetPosterForStudio(ctx, t, path, fanartPin, width, textless)
	if !image.Textless {
		logo = nil
	}
	return image, logo, err
}

func (cfg Settings) wantsStudioTitle(t *core.Title) bool {
	return t != nil && t.Type != core.TypeEpisode && sanitizeLabel(t.Title) != "" &&
		cfg.ArtworkMode == ArtworkModeTextless &&
		(cfg.Layers != nil && (cfg.Layers.Logo != nil || cfg.Layers.TitleText != nil) || cfg.usesLandscapeLook()) &&
		(cfg.Canvas == nil || !cfg.Canvas.isHidden("logo"))
}

// studioTitleTreatment supplies a readable name for textless artwork that
// has no logo. On the fallback poster, keep the printed title visible.
func studioTitleTreatment(cfg Settings, t *core.Title, textless bool, hasLogo bool) (Settings, string) {
	if !cfg.wantsStudioTitle(t) {
		return cfg, ""
	}
	if textless {
		if !hasLogo {
			return cfg, sanitizeLabel(t.Title)
		}
		return cfg, ""
	}
	keepShade := cfg.Layers != nil && cfg.Layers.ShadeOnOriginal
	if !keepShade {
		cfg.Vignette = ""
	}
	if cfg.Layers != nil {
		layers := *cfg.Layers
		if !keepShade {
			layers.TopShade, layers.BottomShade = nil, nil
		}
		if layers.Info != nil {
			// Keep the facts in a compact chip above the usual credit area.
			// A broad plate at the edge obscures printed titles or credits.
			info := *layers.Info
			info.Y = min(.82, max(.2, info.Y))
			if info.Plate != nil {
				info.Y = min(.82, 1-info.Plate.Bottom-info.Plate.Height/2)
			}
			info.Kind, info.Plate, info.Bar = "clean", nil, nil
			info.compactOriginal = true
			info.Size = min(info.Size, .044)
			layers.Info = &info
		}
		if layers.Notch != nil && layers.Notch.Position == "center" && cfg.RibbonShape == RibbonShapeNotch {
			cfg.RibbonShape = RibbonShapeOff
		}
		cfg.Layers = &layers
	}
	if cfg.usesLandscapeLook() && !keepShade {
		canvas := *cfg.Canvas
		look := *canvas.LandscapeLook
		look.Shade = "off"
		canvas.LandscapeLook = &look
		cfg.Canvas = &canvas
	}
	return cfg, ""
}
