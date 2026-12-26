package app

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// frontendVersion exposes only facts known for this candidate. Resolver names
// are release labels, not verified file names, and a release's aggregate size
// does not prove a particular file revision or part count. ID stays the
// candidate id; broker issuance replaces it before a client-facing handle.
func frontendVersion(title *core.Title, version core.ReleaseVariant) frontend.Version {
	offer := experience.VersionOfferFrom(title, version)
	out := frontend.Version{ID: offer.ID, ReleaseID: version.Release.ID, Name: offer.Name, Edition: offer.Edition, MenuEdition: version.MenuEdition, Media: offer.Media, PreferredAudioStream: version.PreferredAudioStream, AddedAt: offer.AddedAt, PublishedAt: offer.Publication, DisplayFacts: version.DisplayFacts}
	// A populated slot (explicit or Auto slot0) names its displayed concrete
	// representative internally so the offer boundary can bind playback to
	// that file instead of re-resolving the logical slot at start time. A
	// placeholder slot (Release is the slot itself) has none and stays logical.
	if (core.IsExplicitVersionSlotSelector(version.ID) || core.IsAutoVersionSelector(version.ID)) && version.ID != "" {
		if rep := version.Release.ID; rep != "" && !core.IsExplicitVersionSlotSelector(rep) && !core.IsAutoVersionSelector(rep) {
			out.Representative = rep
		}
	}
	if out.DisplayFacts == nil && version.Release.ID != "" && !core.IsExplicitVersionSlotSelector(version.Release.ID) {
		out.DisplayFacts = resolver.DisplayFactsForRelease(version.Release)
	}
	if strings.HasPrefix(version.Release.ID, "lab-") {
		out.Name = releaseparse.VersionLabelFromMedia(version.Release, version.Info)
	}
	if !offer.Media.Estimated {
		if name := probedFileName(offer.Name); name != "" {
			out.FileName = name
			out.Name = releaseparse.VersionLabelFromMedia(version.Release, version.Info)
			// The probed basename is that one file, so the version is a single part.
			one := 1
			out.PartCount = &one
		}
	}
	version.Label = out.Name
	out.Display = quality.VariantDisplay(version, title.Type == "movie")
	out.Name = quality.VariantLabel(version)
	return out
}
