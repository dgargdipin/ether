package config

import (
	"os"
	"slices"
	"strings"
)

const HomeNetworkCollectionsEnv = "ETHER_HOME_NETWORK_COLLECTIONS"

// Keep the original starter cards first, followed by the remaining network templates by name.
var defaultHomeNetworkCollections = []string{
	"HBO Max", "Netflix", "Disney+", "Hulu", "Prime Video",
	"Apple TV+", "Paramount+", "Peacock", "Starz", "AMC+",
	"ABC", "Adult Swim", "AMC", "BBC One", "BBC Two",
	"Cartoon Network", "CBS", "Channel 4", "Comedy Central", "Crunchyroll",
	"Discovery", "Disney Channel", "FOX", "FX", "HBO",
	"ITV", "National Geographic", "NBC", "Nickelodeon", "PBS",
	"Showtime", "Syfy", "The CW", "TNT", "USA Network",
}

func HomeNetworkCollectionsEnvironmentSet() bool {
	_, ok := os.LookupEnv(HomeNetworkCollectionsEnv)
	return ok
}

// EffectiveHomeNetworkCollections keeps nil (the starter set) distinct from
// an explicitly empty list (hide the row).
func (p Personalize) EffectiveHomeNetworkCollections() []string {
	if raw, ok := os.LookupEnv(HomeNetworkCollectionsEnv); ok {
		names := []string{}
		for entry := range strings.SplitSeq(raw, ",") {
			if name := strings.TrimSpace(entry); name != "" {
				names = append(names, name)
			}
		}
		return names
	}
	if p.HomeNetworkCollections == nil {
		return slices.Clone(defaultHomeNetworkCollections)
	}
	return p.HomeNetworkCollections
}
