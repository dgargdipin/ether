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
	for _, c := range m.Clients() {
		cfg := c.Config()
		if !cfg.Enabled || cfg.UsesBackend() || (cfg.Protocol == core.ProtocolTorrent) != (protocol == core.ProtocolTorrent) {
			continue
		}
		base, err := url.Parse(cfg.URL)
		if err != nil || base.Scheme != u.Scheme || !strings.EqualFold(base.Host, u.Host) {
			continue
		}
		r := c.feedReleases([]core.Release{{Name: name, NZBURL: rawURL, Protocol: protocol}})[0]
		if protocol == core.ProtocolTorrent {
			resolved, err := m.ResolveTorrent(ctx, r)
			return resolved, nil, err
		}
		data, err := m.FetchNZB(ctx, r)
		return r, data, err
	}
	return core.Release{}, nil, errors.New("The release URL does not match an enabled Ether indexer")
}
