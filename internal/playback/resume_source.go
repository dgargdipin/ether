package playback

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

func (m *Manager) alwaysUsenet() bool {
	cfg := m.config().Resolver
	return cfg.SourceAlwaysFirst && strings.EqualFold(strings.TrimSpace(cfg.SourcePreference), "usenet")
}

// Cached resolutions and backups can outlive a routing change. Native local
// files remain eligible through the resolver's local-file path.
func (m *Manager) sourceAllowedByAlwaysUsenet(release core.Release) bool {
	return release.Protocol == core.ProtocolUsenet || release.GrantedLocalFile() || !m.alwaysUsenet()
}

// A remembered release must not bypass an owner's explicit source choice.
// Resolve again when it belongs to the other source: the resolver still applies
// quality policy, pins and availability, and can fall back when needed.
func (m *Manager) resumeSourceAllowed(release core.Release) bool {
	cfg := m.config().Resolver
	switch strings.ToLower(strings.TrimSpace(cfg.SourcePreference)) {
	case "debrid":
		return release.Protocol == core.ProtocolTorrent || release.Protocol == core.ProtocolHTTP
	case "usenet":
		if cfg.SourceAlwaysFirst {
			return release.Protocol == core.ProtocolUsenet
		}
		return release.Protocol != core.ProtocolTorrent && release.Protocol != core.ProtocolHTTP
	default:
		return true
	}
}
