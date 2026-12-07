package app

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/llm"
)

var testImagesHTTP *http.Client

// collectionOptions wires the collection engine: TMDB for sources and
// lookups, the image store and poster renderer, catalogue/Trakt settings,
// and an LLM client for the natural-language generator that follows
// config edits.
func (a *App) collectionOptions(cfg config.Config) []collections.Option {
	dataDir := a.opts.DataDir
	a.images = artwork.NewImages(artwork.ImagesOptions{
		Dir:        filepath.Join(dataDir, "cache", "images"),
		HTTPClient: testImagesHTTP,
		ImageURL:   a.tmdb.ImageURLFunc(),
		Logger:     a.log.With("component", "images"),
		Posters:    func() config.Posters { return a.cfg.Read().Posters },
		Now:        parityClock(),
	})
	a.closers = append(a.closers, a.images.Close)
	memberArt := collectionMemberArtwork{app: a}
	renderer := artwork.NewRenderer(memberArt, filepath.Join(dataDir, "cache", "posters"), a.log.With("component", "artwork"))
	chat := llm.NewClient(llm.ClientOptions{Config: cfg.LLM, Logger: a.log.With("component", "llm")})
	a.cfg.Subscribe(func(c config.Config) { chat.UpdateConfig(c.LLM) })
	return append([]collections.Option{
		collections.WithTMDB(a.tmdb),
		collections.WithArtwork(renderer, a.images),
		collections.WithPluginMemberPoster(func(ctx context.Context, key core.RatingKey) string {
			_, _, img, err := memberArt.pluginPoster(ctx, key)
			if err != nil {
				return ""
			}
			return collectionPluginArtPrefix + key.String() + ":" + img.Tag
		}),
		collections.WithCatalogConfig(func() config.Catalog { return a.cfg.Read().Catalog }),
		collections.WithTraktConfig(func() config.Trakt { return a.cfg.Read().Trakt }),
		collections.WithSealer(a.cfg),
		collections.WithLLM(chat),
		collections.WithUserAgent(httpclient.FormatUserAgent(a.opts.Version)),
		collections.WithOnRebuilt(a.onCollectionRebuilt),
	}, parityCollectionOptions()...)
}

// collectionMemberArtwork handles image references recorded from authorized
// plugin members. The renderer continues to use the usual TMDB image store
// for catalogue titles.
type collectionMemberArtwork struct{ app *App }

const collectionPluginArtPrefix = "collection-plugin-art:"

func (s collectionMemberArtwork) Get(ctx context.Context, path string, width int) ([]byte, string, error) {
	ref, plugin := strings.CutPrefix(path, collectionPluginArtPrefix)
	if !plugin {
		return s.app.images.Get(ctx, path, width)
	}
	raw, tag, ok := strings.Cut(ref, ":")
	key, err := core.ParseRatingKey(raw)
	if !ok || err != nil || !key.IsPluginKey() {
		return nil, "", artwork.ErrInvalidPath
	}
	source, req, image, err := s.pluginPoster(ctx, key)
	if err != nil {
		return nil, "", err
	}
	if image.Tag != tag {
		return nil, "", artwork.ErrNotFound
	}
	return source.Read(ctx, req, image, frontend.ArtworkTransform{Width: width})
}

func (s collectionMemberArtwork) pluginPoster(ctx context.Context, key core.RatingKey) (frontend.Artwork, frontend.ArtworkRequest, frontend.Image, error) {
	if s.app.frontends == nil || s.app.frontends.velaExperience == nil || s.app.frontends.velaExperience.artwork == nil {
		return nil, frontend.ArtworkRequest{}, frontend.Image{}, artwork.ErrNotFound
	}
	owner, err := s.app.users.Owner(ctx)
	if err != nil || owner == nil {
		return nil, frontend.ArtworkRequest{}, frontend.Image{}, artwork.ErrNotFound
	}
	source := s.app.frontends.velaExperience.artwork
	req := frontend.ArtworkRequest{Viewer: owner, Item: key}
	images, _, err := source.List(frontend.WithoutArtworkMetadata(ctx), req)
	if err != nil {
		return nil, req, frontend.Image{}, err
	}
	for _, img := range images {
		if img.Kind == frontend.ImagePoster || img.Kind == frontend.ImageThumb {
			return source, req, img, nil
		}
	}
	return nil, req, frontend.Image{}, artwork.ErrNotFound
}
