package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
)

// newLibraryPageExclusionsFor captures SQL availability generations alongside
// the viewer's policy, so the same decision is used for count and page reads.
func newLibraryPageExclusionsFor(a *App, stepAside *experience.StepAside, protocol core.Protocol) func(context.Context, *core.User, core.MediaType) experience.LibraryPageExclusions {
	return func(ctx context.Context, viewer *core.User, typ core.MediaType) experience.LibraryPageExclusions {
		return libraryPageExclusions(ctx, a, stepAside, protocol, viewer, typ, true)
	}
}

func libraryPageExclusions(ctx context.Context, a *App, stepAside *experience.StepAside, protocol core.Protocol, viewer *core.User, typ core.MediaType, readRecordingCopies bool) experience.LibraryPageExclusions {
	var out experience.LibraryPageExclusions
	if a != nil {
		// The app declares the catalogue's SQL policy even when the
		// availability service is disabled. Step Aside is compiled below.
		out.AvailabilityInSQL = true
	}
	if a != nil && a.availability != nil {
		out.Availability, out.Err = a.availability.PagingFilter(ctx, core.Filter{Type: typ})
		if viewer != nil && a.playback != nil {
			for _, session := range a.playback.OpenSessions() {
				if session != nil && session.UserID == viewer.ID {
					out.Availability.AvailabilityKeepKeys = append(out.Availability.AvailabilityKeepKeys, session.Key)
				}
			}
		}
	}
	if stepAside != nil && a != nil {
		filterCtx := core.WithCatalogViewer(ctx, viewer)
		out.Availability = a.mediaServerFilter(filterCtx, out.Availability, stepAside, protocol)
	}
	if readRecordingCopies && a != nil && a.state != nil && viewer != nil {
		out.RecordingCopiesInSQL = true
		if hidden, err := a.state.HiddenRecordingCopies(ctx, viewer.ID); err == nil {
			out.Keys = append(out.Keys, hidden...)
		}
	}
	if a != nil && a.safety != nil {
		out.ExcludeGenres, out.ExcludeKeywords = a.safety.BrowseBlocks(viewer)
		out.Movie = a.safety.BrowseShareFilter(viewer, core.TypeMovie)
		out.Television = a.safety.BrowseShareFilter(viewer, core.TypeShow)
	}
	return out
}
