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
	if i.protocol == "jellyfin" && len(versions) == 1 && versions[0].PartCount != nil {
		dto["PartCount"] = *versions[0].PartCount
	}
}
