package plex

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// Plex's Bedrock guide can fetch channel logos through Plex's cloud image
// service (#391). Clients can also wrap the published URL in the server's
// photo transcoder. The URL can leave the network, so it carries no viewer token.

// signedLogoPrefix serves a channel's logo without a Plex token, to a URL
// signed by this server.
const signedLogoPrefix = "/livetv/logos/"

func cloudGuideLogoClient(pr *Request) bool {
	// Plex's own Apple TV, iOS/iPadOS, and Android apps share the Bedrock
	// guide and fetch channel logos through Plex's cloud. Third-party apps on
	// the same platforms (Plezy sends Platform iOS/tvOS/Android) and Plex Web
	// load logos from this server directly or through /photo/:/transcode and
	// need its ordinary logo URL.
	if pr == nil || strings.EqualFold(pr.Product, "Plex Web") {
		return false
	}
	if strings.EqualFold(pr.Product, "Plex for Apple TV") || strings.EqualFold(pr.Product, "Plex for iOS") || plexAndroidClient(pr) {
		return true
	}
	cloud := strings.EqualFold(pr.Platform, "tvOS") || strings.EqualFold(pr.Platform, "iOS") || strings.EqualFold(pr.Platform, "iPadOS") || strings.EqualFold(pr.Platform, "Android")
	return cloud && (pr.Product == "" || strings.HasPrefix(strings.ToLower(pr.Product), "plex"))
}

func liveChannelImages(c frontend.LiveTVChannel, logo string) []model.Image {
	return []model.Image{{Alt: c.Name, Type: "logo", URL: logo}}
}

// Airings with no programme artwork can use their own channel's logo as a tile.
func applyLiveArtworkFallback(md *model.Metadata, logo string) {
	if md.Thumb == "" && md.GrandparentThumb == "" {
		md.Thumb = logo
	}
	if md.Art == "" && md.GrandparentArt == "" {
		md.Art = logo
	}
}

type guideLogosKey struct{}

func (s *Server) guideChannelLogo(ctx context.Context, c frontend.LiveTVChannel) string {
	if logos, batched := ctx.Value(guideLogosKey{}).(map[string]string); batched {
		return logos[c.ID]
	}
	return s.svc().liveTV.GuideChannelLogo(ctx, c)
}

func (s *Server) withGuideLogos(r *http.Request, channels []frontend.LiveTVChannel) *http.Request {
	ctx := r.Context()
	if !cloudGuideLogoClient(FromContext(ctx)) || r.Host == "" || s.svc().liveTV == nil {
		return r
	}
	var missing []frontend.LiveTVChannel
	for _, c := range channels {
		if c.Logo != "" || c.GuideID == "" {
			continue
		}
		missing = append(missing, c)
	}
	if len(missing) <= 1 {
		return r
	}
	logos := s.svc().liveTV.GuideChannelLogos(ctx, missing)
	return r.WithContext(context.WithValue(ctx, guideLogosKey{}, logos))
}

func (s *Server) withProgrammeGuideLogos(r *http.Request, programmes []frontend.LiveTVProgramme, byID map[string]frontend.LiveTVChannel) *http.Request {
	if !cloudGuideLogoClient(FromContext(r.Context())) {
		return r
	}
	seen := make(map[string]bool)
	var channels []frontend.LiveTVChannel
	for _, programme := range programmes {
		c, ok := byID[programme.ChannelID]
		if ok && !seen[c.ID] {
			seen[c.ID] = true
			channels = append(channels, c)
		}
	}
	return s.withGuideLogos(r, channels)
}

// cloudGuideLogo is the logo URL for a client whose guide fetches logos
// through Plex's cloud: the channel's own logo when that is already public
// (as PMS publishes XMLTV icons), a shipped channel's logo from Ether's
// public repository at this build's release, else this server's signed,
// token-free logo URL on its public address when remote access publishes
// one, or on origin.
func (s *Server) cloudGuideLogo(ctx context.Context, c frontend.LiveTVChannel, origin string) string {
	if logo, _ := s.publicGuideLogo(ctx, c); logo != "" {
		if viewer := FromContext(ctx).User; viewer != nil {
			s.publishedLogos.add(publishedLiveLogoKey{viewer.ID, logo}, c.ID)
		}
		return logo
	}
	base := origin
	if s.getHost().PublicOrigin != nil {
		if public := strings.TrimRight(s.getHost().PublicOrigin(), "/"); public != "" {
			base = public
		}
	}
	return base + signedLogoPrefix + url.PathEscape(c.ID) + "/" + s.liveLogoSignature(c.ID) + ".png"
}

func (s *Server) publicGuideLogo(ctx context.Context, c frontend.LiveTVChannel) (logo string, matchedGuide bool) {
	if publicLogoURL(c.Logo) {
		return c.Logo, false
	}
	if path, _, ok := frontend.ShowcaseLogo(c); ok && s.getHost().RepoFileURL != nil {
		if u := s.getHost().RepoFileURL(path); u != "" {
			return u, false
		}
	}
	if c.Logo == "" && s.svc().liveTV != nil {
		if guide := s.guideChannelLogo(ctx, c); publicLogoURL(guide) {
			return guide, true
		}
	}
	return "", false
}

// publicLogoURL reports an http(s) image URL on a public host that Plex's
// cloud can fetch and draw as is (not SVG, which only this server rasterizes).
// Hosts are judged by name, without a DNS lookup on the request path.
func publicLogoURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Host == "" || strings.HasSuffix(strings.ToLower(u.Path), ".svg") {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip := net.ParseIP(host); ip != nil {
		return clientnet.IsPublicIP(ip)
	}
	if ip, _, ok := clientnet.ParsePlexDirectHost(host); ok {
		return clientnet.IsPublicIP(ip)
	}
	if !strings.Contains(host, ".") {
		return false
	}
	for _, suffix := range []string{".local", ".lan", ".home", ".home.arpa", ".internal", ".localdomain", ".localhost", ".corp", ".intranet"} {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}
	return true
}

type publishedLiveLogoKey struct {
	viewerID int64
	url      string
}

// Viewers can receive the same URL for different channels. Scope entries to
// the viewer so one lineup cannot overwrite the channel in another lineup.
type publishedLiveLogoIndex struct {
	mu    sync.Mutex
	items *lru.Cache[publishedLiveLogoKey, string]
}

func (i *publishedLiveLogoIndex) add(key publishedLiveLogoKey, channelID string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.items == nil {
		i.items = lru.New(lru.Options[publishedLiveLogoKey, string]{
			MaxEntries: 64 * 1024,
			MaxCost:    16 * 1024 * 1024,
			Cost:       func(k publishedLiveLogoKey, id string) int64 { return int64(len(k.url) + len(id)) },
		})
	}
	i.items.Add(key, channelID)
}

func (i *publishedLiveLogoIndex) channel(key publishedLiveLogoKey) string {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.items == nil {
		return ""
	}
	id, _ := i.items.Get(key)
	return id
}

// A published URL locates a single channel, whose access and current logo
// are checked before the regular logo pipeline fetches anything.
func (s *Server) servePublishedLiveLogo(w http.ResponseWriter, r *http.Request, raw string) bool {
	ctx := r.Context()
	pr := FromContext(ctx)
	if pr.User == nil {
		return false
	}
	id := s.publishedLogos.channel(publishedLiveLogoKey{pr.User.ID, raw})
	if id == "" || !publicLogoURL(raw) || !s.liveTVEnabled() {
		return false
	}
	if p, ok := s.policy().(frontend.PlaybackAccessPolicy); ok && !p.CanPlay(pr.User, pr.Remote, s.now()) {
		return false
	}
	// A single-ID permission lookup checks the channel and current airing.
	// AllowedChannel also accepts channel numbers and scans on an ID miss.
	channels, err := s.svc().liveTV.PermittedChannels(ctx, pr.User, []string{id})
	c, allowed := channels[id]
	if err != nil || !allowed {
		return false
	}
	logo, matchedGuide := s.publicGuideLogo(ctx, c)
	if logo != raw {
		return false
	}
	if matchedGuide {
		r = r.WithContext(context.WithValue(ctx, guideLogosKey{}, map[string]string{id: logo}))
	}
	s.writeChannelLogo(w, r, c, true, "private, max-age=300")
	return true
}

// liveLogoSignature authorizes signedLogoPrefix for one channel. The key is
// derived per node and survives restarts, so cached guide URLs stay valid.
func (s *Server) liveLogoSignature(id string) string {
	return s.artworkSignature("ether-live-logo-v1", id)
}

func (s *Server) artworkSignature(scope, reference string) string {
	var key []byte
	if s.svc().liveTV != nil {
		key = s.svc().liveTV.LogoKey()
	}
	if len(key) == 0 {
		s.liveLogoKeyOnce.Do(func() {
			s.liveLogoKey = make([]byte, 32)
			_, _ = rand.Read(s.liveLogoKey)
		})
		key = s.liveLogoKey
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(scope + "\x00" + reference))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil)[:18])
}

// handleSignedLiveLogo serves a channel's logo to a signed URL, without a
// viewer: the signature was minted for a viewer allowed that channel, and a
// logo reveals nothing beyond what the guide that carried it did.
func (s *Server) handleSignedLiveLogo(w http.ResponseWriter, r *http.Request) {
	sig, ok := strings.CutSuffix(chi.URLParam(r, "signature"), ".png")
	if !ok {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	s.serveSignedLiveLogo(w, r, chi.URLParam(r, "channel"), sig)
}

// serveSignedLiveLogo serves one channel's logo when sig is this server's
// signature for it.
func (s *Server) serveSignedLiveLogo(w http.ResponseWriter, r *http.Request, id, sig string) {
	if !s.liveTVEnabled() || !hmac.Equal([]byte(sig), []byte(s.liveLogoSignature(id))) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	c, err := s.svc().liveTV.Channel(r.Context(), id)
	if err != nil || !c.Enabled {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	s.writeChannelLogo(w, r, c, true, "public, max-age=86400")
}
