package resolver

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const defaultEdition = releaseparse.DefaultVersionEdition

func menuEdition(rel core.Release) string {
	if rel.ID == "" || core.IsAutoVersionSelector(rel.ID) || core.IsExplicitVersionSlotSelector(rel.ID) {
		return ""
	}
	if rel.Info.Edition == "" {
		return defaultEdition
	}
	return releaseparse.VersionEditionLabel(rel.Info.Edition)
}

// positionalMenu reports whether the client uses the stable version layout.
// Plex needs it for mediaIndex; Vela uses handles for the same configured
// rows and cuts. Auto can follow the viewer's choice or play history without
// changing the file named by any other selector.
func positionalMenu(req core.ResolveRequest) bool {
	return req.Client.Protocol == "plex" || (req.Client.Protocol == "vela" && !req.Client.Download)
}

// withEditionVersions uses the ranked lists already assembled for this menu.
// The viewer's profile supplies the first pick. A relaxable profile can fill
// an edition that the strict profile could not offer.
//
// In a positional (Plex) menu the lists are in the menu's stable order and
// Auto is still the anchor here (the first file of that order), so each
// cut's row is the first file of that cut. Rows are only added, never
// traded for room: positionalLayout lists them behind the fixed rows.
func (s *Service) withEditionVersions(ctx context.Context, req core.ResolveRequest, versions []core.ReleaseVariant, strict, pool []candidate, profile core.QualityProfile, wanted []string, searchWarm bool, limit int) []core.ReleaseVariant {
	if len(versions) == 0 || !versions[0].Auto || limit == 1 || req.Client.Download {
		return versions
	}
	positional := positionalMenu(req)
	seen := make(map[string]bool)
	var picks []core.Release
	add := func(rel core.Release) {
		edition := menuEdition(rel)
		if edition != "" && !seen[edition] {
			seen[edition] = true
			picks = append(picks, rel)
		}
	}
	for _, ranked := range [][]candidate{strict, pool} {
		for _, c := range ranked {
			if !releaseparse.IsStereo(c.rel.Info.Stereo3D) {
				add(c.rel)
			}
		}
	}
	add(versions[0].Release)
	if len(picks) < 2 {
		return versions
	}
	for i := 1; i < len(versions); i++ {
		versions[i].MenuEdition = menuEdition(versions[i].Release)
	}
	var missing []core.Release
	for _, rel := range picks {
		// An already-listed copy serves as this edition's choice. Keep its
		// configured selector and any selected language or probe facts.
		if i := slices.IndexFunc(versions, func(v core.ReleaseVariant) bool {
			return sameReleaseFile(v.Release, rel)
		}); i >= 0 {
			versions[i].EditionSlot = true
			continue
		}
		missing = append(missing, rel)
	}
	replace := len(versions) - 1
	for _, rel := range missing {
		if limit > 0 && len(versions) >= min(limit, core.MaxVariants) && !positional {
			// Reserve a choice for each cut within the requested limit,
			// keeping Auto and the highest-priority ordinary choices.
			for replace > 0 && versions[replace].EditionSlot {
				replace--
			}
			if replace == 0 {
				break
			}
			versions = slices.Delete(versions, replace, replace+1)
			replace--
		}
		info, ok := s.probedMediaIn(ctx, rel)
		if !ok {
			info = estimateVariantInfo(req.Title, sizedForEpisode(rel), wanted)
		}
		availability, note := s.classifyVariantAvailability(ctx, req.Title.Key, rel, false, searchWarm)
		versions = append(versions, core.ReleaseVariant{
			ID: rel.ID, Release: rel, Info: info, Label: variantLabel(rel, "edition"),
			Edition: rel.Info.Edition, MenuEdition: menuEdition(rel), EditionSlot: true,
			Availability: availability, AvailabilityNote: note,
			AboveProfileLimit: profile.MaxHeight > 0 && rel.Info.Height > profile.MaxHeight,
		})
	}
	return labelEditionAuto(versions, positional)
}

// Auto's advertised source may change after the ranked menu was built,
// for example on resume or when the last playback decision is known.
// keepRows (a positional menu) labels Auto with its cut and keeps every
// edition row in place, even the one for the file Auto now plays.
func labelEditionAuto(versions []core.ReleaseVariant, keepRows bool) []core.ReleaseVariant {
	if len(versions) == 0 || !versions[0].Auto {
		return versions
	}
	auto := &versions[0]
	if keepRows {
		auto.EditionSlot = false
		auto.MenuEdition = ""
		if slices.ContainsFunc(versions[1:], func(v core.ReleaseVariant) bool { return v.MenuEdition != "" }) {
			auto.MenuEdition = menuEdition(auto.Release)
		}
		return versions
	}
	// An overlay may have moved Auto onto a reserved edition source.
	// Carry its edition onto Auto and keep just one row for that file.
	choices := slices.DeleteFunc(versions[1:], func(v core.ReleaseVariant) bool {
		if v.EditionSlot && sameReleaseFile(auto.Release, v.Release) {
			auto.EditionSlot = true
			return true
		}
		return false
	})
	versions = versions[:1+len(choices)]
	auto.MenuEdition = ""
	if edition := menuEdition(auto.Release); auto.EditionSlot || (edition != defaultEdition &&
		slices.ContainsFunc(versions[1:], func(v core.ReleaseVariant) bool { return v.MenuEdition != "" })) {
		auto.MenuEdition = edition
	}
	return versions
}

func limitVersions(versions []core.ReleaseVariant, limit int) []core.ReleaseVariant {
	if limit > 0 && len(versions) > limit {
		return versions[:limit]
	}
	return versions
}

// List responses project already-ranked edition choices from the detail
// snapshot. A cold list read keeps the existing lightweight menu. keepRows
// (a positional menu) never lets Auto stand in for an edition row.
func appendCachedEditionVersions(slots, cached []core.ReleaseVariant, keepRows bool) []core.ReleaseVariant {
	for _, version := range cached {
		if version.MenuEdition == "" {
			continue
		}
		i := slices.IndexFunc(slots, func(v core.ReleaseVariant) bool {
			return v.Auto && version.Auto || v.ID == version.ID ||
				(version.EditionSlot && !(keepRows && v.Auto) && sameReleaseFile(v.Release, version.Release))
		})
		switch {
		case i >= 0:
			slots[i].MenuEdition = version.MenuEdition
			slots[i].EditionSlot = version.EditionSlot
			if version.Auto {
				slots[i].Label = version.Label
			}
		case version.EditionSlot && !version.Auto:
			slots = append(slots, version)
		}
	}
	return slots
}
