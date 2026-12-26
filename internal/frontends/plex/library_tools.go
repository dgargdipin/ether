package plex

import (
	"context"
	"slices"
	"strings"
)

// monitoringOnlyClient identifies tools that should skip the generated
// catalogue during library sync.
func monitoringOnlyClient(pr *Request) bool {
	return pr != nil && strings.EqualFold(strings.TrimSpace(pr.Product), "Tracearr")
}

func (sec Section) hiddenFrom(pr *Request) bool {
	return sec.GeneratedCatalogue && monitoringOnlyClient(pr)
}

// browsableSections applies the tool policy to library listings. Direct item
// lookups and playback reporting keep using the canonical section identities.
func (s *Server) browsableSections(ctx context.Context, pr *Request) []Section {
	sections := s.userSectionsCtx(ctx, pr.User)
	if monitoringOnlyClient(pr) {
		// userSectionsCtx returns a private slice.
		sections = slices.DeleteFunc(sections, func(sec Section) bool { return sec.GeneratedCatalogue })
	}
	return sections
}

// libraryToolProducts are X-Plex-Product values sent by monitoring and
// library-management tools. They read metadata in bulk to mirror or
// reconcile a library and never play anything, so their reads must not be
// taken as a viewer opening a title: no version discovery, no warm-ups, no
// source probes and no session intent. PlexAPI is the python-plexapi
// default, used by scripts and by tools that do not set their own product.
var libraryToolProducts = []string{"tautulli", "tracearr", "kometa", "plex meta manager", "plexapi"}

// libraryToolClient reports whether pr comes from a monitoring or
// library-management tool rather than a player.
func libraryToolClient(pr *Request) bool {
	if pr == nil {
		return false
	}
	product := strings.ToLower(strings.TrimSpace(pr.Product))
	for _, p := range libraryToolProducts {
		if product == p {
			return true
		}
	}
	return false
}
