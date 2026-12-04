package mediabrowser

import (
	"context"
	"strconv"
	"strings"
)

// Emby item links use one compact namespace for named facets. Storing the
// name in the reference lets a detail lookup probe the vocabulary by name.
const embyNamedFacetKind = "facet-named"

func (i *instance) embyFacetNumber(ctx context.Context, kind, name string) (int32, error) {
	return i.host.IDs.Compact(ctx, "emby", embyNamedFacetKind, kind+":"+name)
}

func (i *instance) embyFacetRef(ctx context.Context, id string) (kind, name string, err error) {
	n, err := strconv.ParseInt(id, 10, 32)
	if err != nil || n <= 0 || i.protocol != "emby" {
		return "", "", strconv.ErrSyntax
	}
	ref, err := i.host.IDs.Resolve(ctx, "emby", embyNamedFacetKind, int32(n))
	if err != nil {
		return "", "", err
	}
	kind, name, ok := strings.Cut(ref, ":")
	if !ok || name == "" || (kind != "genre" && kind != "musicgenre" && kind != "studio") {
		return "", "", strconv.ErrSyntax
	}
	return kind, name, nil
}
