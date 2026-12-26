package frontend

import (
	"context"
	"net/http"

	"github.com/braedonsaunders/ether/internal/core"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

// ArtworkImageFile describes one candidate remote artwork variant.
type ArtworkImageFile = core.ArtworkImageFile

// ArtworkImages groups candidate artwork variants for a title by kind.
type ArtworkImages = core.ArtworkImages

// ArtworkRequest identifies the viewer and presentation context for artwork.
// Implementations must apply the same item visibility policy as Experience.
type ArtworkRequest struct {
	Viewer *core.Viewer
	Device core.Device
	Item   core.RatingKey
	// Channel is a stable LiveTV channel ID. Exactly one of Item and Channel
	// identifies the subject.
	Channel string
	// Programme selects one airing on Channel. Its ID is carried by Image.Subject
	// in a channel-bound programme image capability; it never grants a title.
	Programme string
	// CatchUp scopes a portrait to an airing still playable in the archive.
	CatchUp bool
	// PluginNetwork applies the plugin's network permissions to remote artwork
	// redirects that leave the published URL's origin.
	PluginNetwork bool
}

// ArtworkTransform describes the requested output. Zero dimensions preserve
// the source's normal dimensions; Format is empty, "jpeg", or "png".
type ArtworkTransform = kitimages.RasterTransform

// Artwork is the host-side source of authorized descriptors and their bytes.
// An implementation reports complete when its currently selected artwork is
// authoritative, including on a cold cache. Alternatives may arrive later.
// It must recheck visibility and descriptor membership on Read;
// the descriptor is a reference, not an authorization credential.
type Artwork interface {
	List(context.Context, ArtworkRequest) (images []Image, complete bool, err error)
	Read(context.Context, ArtworkRequest, Image, ArtworkTransform) (data []byte, contentType string, err error)
	RemoteCache() ArtworkImageCache
	PaletteCache() ArtworkPaletteCache
	PosterRenderer() TitlePosterRenderer
	ImageURLFunc() ImageURLFunc
}

// ArtworkServed is told that a client was served an image's bytes. Work
// derived from an image (its BlurHash, ThumbHash and size) starts there,
// never from a listing that only describes it.
type ArtworkServed interface {
	ObserveArtwork(context.Context, ArtworkRequest, Image)
}

// ValidArtworkPath exposes the shared, pure artwork filename contract.
func ValidArtworkPath(path string) bool { return core.ValidArtworkPath(path) }

// NeedsGeneratedPoster exposes shared title fallback eligibility without I/O.
func NeedsGeneratedPoster(title *Title) bool { return core.NeedsGeneratedPoster(title) }

// ArtworkUploader accepts bounded owner artwork through protocol adapters.
type ArtworkUploader interface {
	Upload(context.Context, ArtworkRequest, string, []byte, string) error
}

type ArtworkUploadHandler interface {
	UploadRequest(http.ResponseWriter, *http.Request, ArtworkRequest, string, bool) error
}

type OwnerArtworkReader interface {
	OwnerArtwork(context.Context, ArtworkRequest, string) ([]byte, string, error)
}

// ArtworkPosterOrdering reports whether poster selection follows the configured source order.
type ArtworkPosterOrdering interface {
	UsesOrderedPosters() bool
}

// OwnerArtworkVersioner exposes a cheap cache identity for metadata image URLs.
type OwnerArtworkVersioner interface {
	OwnerArtworkVersion(*Title, string) string
}

// OwnerArtworkPageVersioner lets metadata renderers share stamp lookups.
type OwnerArtworkPageVersioner interface {
	WithOwnerArtworkPage(context.Context, []Title) context.Context
	OwnerArtworkVersionContext(context.Context, *Title, string) string
}

// PlaylistPosterArtwork lists and selects durable poster candidates scoped
// to the requesting playlist owner. An empty read tag uses the selection,
// while an empty selection tag restores the generated playlist artwork.
type PlaylistPosterArtwork interface {
	PlaylistPosterTags(context.Context, ArtworkRequest) ([]string, error)
	SelectPlaylistPoster(context.Context, ArtworkRequest, string) error
	ReadPlaylistPoster(context.Context, ArtworkRequest, string) ([]byte, string, error)
}
