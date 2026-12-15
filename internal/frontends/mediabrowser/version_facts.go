package mediabrowser

import (
	"github.com/braedonsaunders/ether/internal/frontend"
)

// versionSourceFacts adds source revision facts to the media source.
func (i *instance) versionSourceFacts(source map[string]any, version frontend.Version) {
	if i.protocol == "jellyfin" && version.ETag != "" {
		source["ETag"] = version.ETag
	}
}
func (i *instance) versionItemFacts(dto map[string]any, versions []frontend.Version) {
	// Jellyfin omits PartCount for standalone files. Android TV treats any
	// positive value as a signal to fetch and show an Additional Parts row.
	if i.protocol == "jellyfin" && len(versions) == 1 && versions[0].PartCount != nil && *versions[0].PartCount > 1 {
		dto["PartCount"] = *versions[0].PartCount
	}
}
