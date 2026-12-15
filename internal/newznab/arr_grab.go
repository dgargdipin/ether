package newznab

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// ResolveArrURL handles URLs submitted by an authenticated download client.
// Only enabled Newznab/Torznab origins can grant a fetch their trust context.
func (m *Manager) ResolveArrURL(ctx context.Context, rawURL, name, protocol string) (core.Release, []byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return core.Release{}, nil, errors.New("Invalid release URL")
	}
	var selected *Client
	longest := -1
	for _, c := range m.Clients() {
		cfg := c.Config()
		if !cfg.Enabled || cfg.UsesBackend() || (cfg.Protocol == core.ProtocolTorrent) != (protocol == core.ProtocolTorrent) {
			continue
		}
		if !sameAuthOrigin(cfg.URL, rawURL) {
			continue
		}
		base, _ := url.Parse(strings.TrimSpace(cfg.URL))
		prefix := indexerDownloadRoot(base.EscapedPath())
		target := u.EscapedPath()
		// Some feeds use same-origin download links outside the API path.
		// Keep the first such indexer as a fallback when no prefix matches.
		match := 0
		if target == prefix || strings.HasPrefix(target, prefix+"/") {
			match = len(prefix) + 1
		}
		if match > longest {
			selected, longest = c, match
		}
	}
	if selected == nil {
		return core.Release{}, nil, errors.New("The release URL does not match an enabled Ether indexer")
	}
	r := selected.feedReleases([]core.Release{{Name: name, NZBURL: rawURL, Protocol: protocol}})[0]
	if protocol == core.ProtocolTorrent {
		resolved, err := m.ResolveTorrent(ctx, r)
		return resolved, nil, err
	}
	data, err := m.FetchNZB(ctx, r)
	return r, data, err
}

func indexerDownloadRoot(path string) string {
	return strings.TrimSuffix(strings.TrimSuffix(strings.TrimRight(path, "/"), "/api/newznab"), "/api")
}
