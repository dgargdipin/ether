package debrid

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
)

func (s *httpSource) MediaRelayReason() string {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	if s.f.pl.Kind == config.DebridTorBox {
		return "TorBox files always play through Ether."
	}
	return ""
}

// DirectURL implements core.DirectURLSource. The link is the file's current
// route and must still be fresh by the engine's own margin: an expired
// signature is worse for a client than a relayed read, because a player has no
// way to ask Ether for a new one.
func (s *httpSource) DirectURL() (core.DirectSourceLink, bool) {
	f := s.f
	f.mu.Lock()
	p, unavailable := f.pl, f.closed || f.expiredGen == f.gen
	f.mu.Unlock()
	if unavailable || !directKind(p) || (!p.IsDirect() && p.Provider == "") || p.OnReplayEdge || p.Zip != nil || !f.e.svc.fresh(p) {
		return core.DirectSourceLink{}, false
	}
	if p.directUnresolved || p.DirectRedirectUnsafe || !f.e.svc.safeProviderPayloadLinks(p) {
		return core.DirectSourceLink{}, false
	}
	dest, err := url.Parse(p.URL)
	if err != nil || dest.Scheme != "https" || dest.Host == "" || dest.User != nil {
		return core.DirectSourceLink{}, false
	}
	if p.IsDirect() {
		if !strings.HasPrefix(p.Link, "https://") || dest.ForceQuery || dest.RawQuery != "" || dest.Fragment != "" || strings.Contains(p.URL, "#") {
			return core.DirectSourceLink{}, false
		}
		initial, err := url.Parse(p.Link)
		if err != nil || initial.Host == "" {
			return core.DirectSourceLink{}, false
		}
		if proxy, _, err := egress.Current().Connection(egress.CapStremio, initial, false); err != nil || proxy != "" {
			return core.DirectSourceLink{}, false
		}
	}
	cached := f.nblocks > 0 && f.present(0)
	return core.DirectSourceLink{URL: p.URL, Provider: payloadOrigin(p), Edge: dest.Hostname(),
		Expires: p.Expires, Addon: p.IsDirect(), CachedHead: cached}, true
}

// DirectPlayURL implements core.DirectPlayURLSource for owner-only sessionless
// direct-play grants. General redirect delivery keeps TorBox on the server via
// DirectURL, while authenticated owner grants may receive the verified HTTPS
// media URL directly (restoring an attested TorBox token slot in memory only).
func (s *httpSource) DirectPlayURL() (core.DirectSourceLink, bool) {
	if s == nil || s.f == nil {
		return core.DirectSourceLink{}, false
	}
	if link, ok := s.DirectURL(); ok {
		return link, true
	}
	f := s.f
	f.mu.Lock()
	p, unavailable := f.pl, f.closed || f.expiredGen == f.gen
	f.mu.Unlock()
	if unavailable || p.Kind != config.DebridTorBox || p.Provider == "" || p.OnReplayEdge || p.Zip != nil || !f.e.svc.fresh(p) {
		return core.DirectSourceLink{}, false
	}
	if p.directUnresolved || p.DirectRedirectUnsafe || !f.e.svc.safeProviderPayloadLinks(p) {
		return core.DirectSourceLink{}, false
	}
	raw := p.URL
	if torBoxTokenPayload(p) {
		if p.TorBoxTokenHost == "" || !torBoxRelayEdge(p.TorBoxTokenHost, raw) {
			return core.DirectSourceLink{}, false
		}
		key := f.e.svc.torBoxTokenAccount(p)
		if key == "" || !f.e.svc.verifyProviderLink(p, key) {
			return core.DirectSourceLink{}, false
		}
		restored, ok := torBoxTokenSlot(raw, "", key)
		if !ok {
			return core.DirectSourceLink{}, false
		}
		raw = restored
	}
	dest, err := url.Parse(raw)
	if err != nil || dest.Scheme != "https" || dest.Host == "" || dest.User != nil {
		return core.DirectSourceLink{}, false
	}
	cached := f.nblocks > 0 && f.present(0)
	return core.DirectSourceLink{URL: raw, Provider: payloadOrigin(p), Edge: dest.Hostname(),
		Expires: p.Expires, Addon: false, CachedHead: cached}, true
}

// DirectPlayBinding implements core.DirectPlayBindingProvider. It reports a
// canonical immutable object/member binding only when the payload is bound to
// a torrent infohash and an exact provider-issued file mapping. The opaque
// grant representation_id is an HMAC of this record, never of the URL.
func (s *httpSource) DirectPlayBinding() (core.DirectPlaySourceBinding, bool) {
	if s == nil || s.f == nil {
		return core.DirectPlaySourceBinding{}, false
	}
	p, _ := s.f.payload()
	if p.IsDirect() || p.IsPluginProvider() || p.Zip != nil {
		return core.DirectPlaySourceBinding{}, false
	}
	hash := strings.ToLower(strings.TrimSpace(p.InfoHash))
	if len(hash) != 40 {
		return core.DirectPlaySourceBinding{}, false
	}
	for _, c := range hash {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return core.DirectPlaySourceBinding{}, false
		}
	}
	path := strings.TrimPrefix(strings.ReplaceAll(p.Path, "\\", "/"), "/")
	if p.Provider == "" || p.Kind == "" || p.FileID == "" || path == "" || p.Size <= 0 {
		return core.DirectPlaySourceBinding{}, false
	}
	if !config.DebridKindAllowed(p.Kind) {
		return core.DirectPlaySourceBinding{}, false
	}
	record := "torrent-member-v1\x00provider=" + p.Provider + "\x00kind=" + p.Kind +
		"\x00infohash=" + hash + "\x00fileid=" + p.FileID + "\x00path=" + path + "\x00size=" + strconv.FormatInt(p.Size, 10)
	return core.DirectPlaySourceBinding{
		RepresentationRecord: record,
		ByteLength:           p.Size,
		ContentEncoding:      "identity",
	}, true
}

// directKind reports whether the provider vouches that a player can fetch the
// link unaided.
func directKind(p Payload) bool {
	switch p.Kind {
	case KindHTTP:
		return p.PlainAddonStream && !p.MediaLink && !p.PluginStream && p.StreamProvider == "" && len(p.Headers) == 0
	case config.DebridDebridge:
		return p.Redirectable
	}
	return false
}
