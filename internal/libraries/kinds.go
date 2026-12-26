package libraries

import "github.com/braedonsaunders/ether/internal/core"

// CatalogueKind describes a registered content kind supported by catalogue and
// collection libraries.
type CatalogueKind struct {
	Key   core.MediaType `json:"key"`
	Label string         `json:"label"`
}

// CatalogueKinds returns the registered content kinds that catalogue and
// collection libraries can hold.
func CatalogueKinds() []CatalogueKind {
	return []CatalogueKind{
		{Key: core.TypeMovie, Label: "Movies"},
		{Key: core.TypeShow, Label: "TV shows"},
		{Key: core.TypeHomeVideo, Label: "Home videos"},
	}
}

// SupportsCatalogueKind reports whether mediaType is a registered catalogue or
// collection library content kind.
func SupportsCatalogueKind(mediaType core.MediaType) bool {
	for _, kind := range CatalogueKinds() {
		if kind.Key == mediaType {
			return true
		}
	}
	return false
}
