package playback

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

const redirectStartup = 30 * time.Second

type redirectAttempt struct {
	byteRange string
	host      string
	at        time.Time
	position  time.Duration
	confirmed bool
	relay     bool
}

// delivered reports whether the player is, or was, reading the source directly.
// A redirect abandoned before playback advanced proves nothing: the relay that
// replaces it counts its own bytes.
func (a redirectAttempt) delivered() bool {
	return a.host != "" && (a.confirmed || !a.relay)
}

func (a redirectAttempt) pending() bool {
	return a.host != "" && !a.confirmed && !a.relay
}

func (m *Manager) relayOriginal(s *session) {
	s.mu.Lock()
	pending := s.redirect.pending()
	if pending {
		s.redirect.relay = true
	}
	s.mu.Unlock()
	if pending {
		m.reg.poke()
	}
}

type redirectHost struct {
	goodUntil, failedUntil time.Time
}

// DirectDelivery implements core.DirectDeliverer. It reports the provider URL a
// direct play of this session can be redirected to: the file the client was
// given byte coordinates for, with a link the engine still considers fresh.
func (m *Manager) DirectDelivery(sessionID string) (core.DirectSourceLink, bool) {
	if sessionID == "" {
		return core.DirectSourceLink{}, false
	}
	s := m.lookup(sessionID)
	if s == nil {
		return core.DirectSourceLink{}, false
	}
	g, ok := s.directDeliveryGeneration()
	if !ok {
		return core.DirectSourceLink{}, false
	}
	src, ok := g.src.(core.DirectURLSource)
	if !ok {
		return core.DirectSourceLink{}, false
	}
	link, ok := src.DirectURL()
	if !ok || link.URL == "" {
		return core.DirectSourceLink{}, false
	}
	now := m.now()
	if s.markDirectPlay() {
		m.emitStreamDecision(s, "", core.Decision{
			Kind:      core.DecisionDirectPlay,
			VideoCopy: true,
			AudioCopy: true,
			Reason:    "Direct URL delivery",
		})
	}
	s.touchMedia(now)
	return link, true
}

// MediaRedirect is called only after admission for an original-file request.
// Preview is for the Plex authorization hop and does not spend an attempt.
func (m *Manager) MediaRedirect(ctx context.Context, id string, remote, preview bool, byteRange string) (_ core.DirectSourceLink, redirected bool) {
	cfg := m.config()
	s := m.lookup(id)
	if s == nil {
		return core.DirectSourceLink{}, false
	}
	defer func() {
		if !preview && !redirected {
			m.relayOriginal(s)
		}
	}()
	if !cfg.Server.DirectMediaEnabled() {
		m.NoteMediaRelay(id, "all apps are set to relay")
		return core.DirectSourceLink{}, false
	}
	// A retry relays immediately, even if the offered URL has since expired.
	if !preview && m.failRedirect(s, false, byteRange) {
		return core.DirectSourceLink{}, false
	}
	g, ok := s.directDeliveryGeneration()
	if !ok {
		return core.DirectSourceLink{}, false
	}
	src, ok := g.src.(core.DirectURLSource)
	if !ok {
		m.NoteMediaRelay(id, "no direct link for this file")
		return core.DirectSourceLink{}, false
	}
	link, ok := src.DirectURL()
	if !ok || link.URL == "" {
		reason := ""
		if relay, ok := g.src.(interface{ MediaRelayReason() string }); ok {
			reason = relay.MediaRelayReason()
		}
		m.NoteMediaRelay(id, cmp.Or(reason, "no direct link for this file"))
		return core.DirectSourceLink{}, false
	}

	auto := cfg.Server.MediaDelivery == config.DeliveryAuto
	relayReason := ""
	if remote && (cfg.Transcode.RemoteUploadBudgetKbps > 0 || cfg.Transcode.RemoteMaxBitrateKbps > 0) {
		relayReason = "configured bandwidth limits"
	} else {
		relayReason = m.deliveryRelayReason(s, g, link)
	}
	if relayReason != "" {
		m.noteMediaDelivery(s, "Relay: "+relayReason)
		return core.DirectSourceLink{}, false
	}
	if link.Addon {
		var extraURLs, extraSecrets []string
		if m.deps.AddonSecrets != nil {
			var err error
			extraURLs, extraSecrets, err = m.deps.AddonSecrets(ctx)
			if err != nil {
				m.noteMediaDelivery(s, "Relay: add-on credentials could not be checked")
				return core.DirectSourceLink{}, false
			}
		}
		if sensitiveAddonURLWith(link.URL, cfg, extraURLs, extraSecrets) {
			m.noteMediaDelivery(s, "Relay: add-on link may carry credentials")
			return core.DirectSourceLink{}, false
		}
	}
	dest, err := url.Parse(link.URL)
	if err != nil || dest.Scheme != "https" || dest.Hostname() == "" || dest.User != nil {
		m.noteMediaDelivery(s, "Relay: destination is not a plain HTTPS URL")
		return core.DirectSourceLink{}, false
	}
	checkCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if m.validatePublicURL(checkCtx, link.URL) != nil {
		m.noteMediaDelivery(s, "Relay: destination could not be verified as public")
		return core.DirectSourceLink{}, false
	}

	now := m.now()
	host := strings.ToLower(cmp.Or(link.Edge, dest.Hostname()))
	reason := "redirect mode"
	m.deliveryMu.Lock()
	status := m.deliveryHosts[host]
	m.deliveryMu.Unlock()
	switch {
	case now.Before(status.failedUntil):
		reason = ""
	case auto && remote:
		reason = "remote viewer"
	case auto && !link.CachedHead && now.Before(status.goodUntil):
		reason = "uncached start on a proven host"
	case auto:
		reason = ""
	}
	if reason == "" {
		if now.Before(status.failedUntil) {
			m.noteMediaDelivery(s, "Relay: source host recently failed direct delivery")
		} else if link.CachedHead {
			m.noteMediaDelivery(s, "Relay: local viewer, cached opening bytes")
		} else {
			m.noteMediaDelivery(s, "Relay: local viewer, direct delivery benefit unproven")
		}
		return core.DirectSourceLink{}, false
	}

	s.mu.Lock()
	if s.closed || s.cur != g || s.cur != s.virtualGen || s.originalRevision != "" || s.requiresRemux || s.directBitrateRestart.Load() || s.redirect.relay ||
		(s.decision != "" && s.decision != core.DecisionDirectPlay) {
		s.mu.Unlock()
		return core.DirectSourceLink{}, false
	}
	// A second request before the player advances is a fallback, even
	// when it changes or omits Range. Only an identical retry quarantines the host.
	if !preview && s.redirect.pending() {
		s.mu.Unlock()
		if !m.failRedirect(s, false, byteRange) {
			m.noteMediaDelivery(s, "Relay: retry after direct URL delivery")
		}
		return core.DirectSourceLink{}, false
	}
	if !preview && s.redirect.host != host {
		s.redirect = redirectAttempt{host: host, at: now, position: s.viewerPosition, byteRange: byteRange, confirmed: s.redirect.confirmed}
	}
	s.mu.Unlock()
	if preview {
		return link, true
	}

	if link.Addon {
		reason += ", add-on link"
	} else {
		reason += ", provider link"
	}
	s.markDirectPlay()
	if m.noteMediaDelivery(s, "Direct URL delivery: "+reason) {
		m.log.Info("debrid playback throughput", "session", id, "release", g.releaseID(),
			"delivery", "redirect", "reason", reason, "edge", host)
	}
	s.touchMedia(now)
	m.reg.poke()
	return link, true
}

func (m *Manager) validatePublicURL(ctx context.Context, rawURL string) error {
	if m.opts.ValidatePublicURL != nil {
		return m.opts.ValidatePublicURL(ctx, rawURL)
	}
	return safefetch.ValidatePublicURL(ctx, rawURL)
}

// NoteMediaRelay publishes a relay reason for original-file delivery.
func (m *Manager) NoteMediaRelay(id, reason string) {
	if s := m.lookup(id); s != nil {
		if _, ok := s.directDeliveryGeneration(); ok {
			m.noteMediaDelivery(s, "Relay: "+reason)
		}
	}
}

func (m *Manager) noteMediaDelivery(s *session, reason string) bool {
	s.mu.Lock()
	changed := s.mediaDeliveryReason != reason
	s.mediaDeliveryReason = reason
	s.mu.Unlock()
	if changed {
		decision := core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, AudioCopy: true, Reason: reason}
		m.recordTimeline(s, TimelineEvent{
			Kind: "decision", Level: "info", Message: timelineDecisionSummary(decision), Detail: reason,
		})
		m.emitStreamDecision(s, "", decision)
	}
	return changed
}

func (m *Manager) deliveryRelayReason(s *session, g *generation, link core.DirectSourceLink) string {
	s.mu.Lock()
	capped := (s.caps.MaxBitrateKbps > 0 && !s.caps.DefaultRemoteBitrate) ||
		s.caps.UploadBudgetCapKbps > 0 || s.caps.QualityRuleMaxBitrateKbps > 0
	s.mu.Unlock()
	if capped {
		return "client bandwidth limit"
	}
	if shared, ok := g.share.(*sharedSource); ok {
		m.sharedMu.Lock()
		multiple := shared.hold.refs > 1
		m.sharedMu.Unlock()
		if multiple {
			return "viewers are sharing the source read"
		}
	}
	capability := egress.CapDebrid
	if link.Addon {
		capability = egress.CapStremio
	}
	dest, err := url.Parse(link.URL)
	if err != nil {
		return "invalid source address"
	}
	policy := m.opts.DeliveryOutboundPolicy
	if policy == nil {
		policy = egress.Current
	}
	address, _, err := policy().Connection(capability, dest, false)
	if err != nil || address != "" {
		return "source uses Ether outbound routing"
	}
	return ""
}

// RedirectFailed records an authenticated player error even after startup.
func (m *Manager) RedirectFailed(id string) bool {
	s := m.lookup(id)
	return s != nil && m.failRedirect(s, true, "")
}

func (m *Manager) failRedirect(s *session, reported bool, byteRange string) bool {
	now := m.now()
	s.mu.Lock()
	attempt := s.redirect
	if attempt.relay || attempt.host == "" || (!reported && (attempt.confirmed || attempt.byteRange != byteRange)) {
		s.mu.Unlock()
		return attempt.relay
	}
	s.redirect.relay = true
	directPlay := s.decision == "" || s.decision == core.DecisionDirectPlay
	s.mu.Unlock()
	m.reg.poke()
	if reported || now.Sub(attempt.at) <= redirectStartup {
		m.updateRedirectHost(attempt.host, redirectHost{failedUntil: now.Add(15 * time.Minute)}, now)
	}
	if directPlay {
		m.noteMediaDelivery(s, "Relay: retry after direct URL delivery")
	}
	return true
}

func (m *Manager) updateRedirectHost(host string, state redirectHost, now time.Time) {
	m.deliveryMu.Lock()
	defer m.deliveryMu.Unlock()
	if len(m.deliveryHosts) >= 1024 {
		for k, v := range m.deliveryHosts {
			if !now.Before(v.goodUntil) && !now.Before(v.failedUntil) {
				delete(m.deliveryHosts, k)
			}
		}
	}
	if m.deliveryHosts == nil {
		m.deliveryHosts = make(map[string]redirectHost)
	}
	if previous := m.deliveryHosts[host]; now.Before(previous.failedUntil) && state.failedUntil.IsZero() {
		return
	}
	if len(m.deliveryHosts) < 1024 || !state.failedUntil.IsZero() {
		if len(m.deliveryHosts) >= 1024 {
			for k := range m.deliveryHosts {
				delete(m.deliveryHosts, k)
				break
			}
		}
		m.deliveryHosts[host] = state
	}
}

// ConfirmMediaRedirect checks the current source before the frontend saves
// the first advancing timeline report for a redirected play.
func (m *Manager) ConfirmMediaRedirect(id string, position time.Duration, state string) bool {
	s := m.lookup(id)
	if s == nil {
		return false
	}
	s.mu.Lock()
	g := m.confirmRedirect(s, position, state, m.now())
	delivered := !s.closed && s.exp.failure == "" && s.mediaDeliveredLocked()
	s.mu.Unlock()
	if g != nil {
		m.recordDeliveredRelease(context.Background(), s, g)
	}
	return delivered
}

// Called with s.mu held for an authenticated playback report.
func (m *Manager) confirmRedirect(s *session, position time.Duration, state string, now time.Time) *generation {
	attempt := &s.redirect
	if s.closed || s.exp.failure != "" || !attempt.pending() || state != "playing" || position <= attempt.position {
		return nil
	}
	attempt.confirmed = true
	m.reg.poke()
	m.updateRedirectHost(attempt.host, redirectHost{goodUntil: now.Add(time.Hour)}, now)
	m.log.Info("debrid playback throughput", "session", s.id, "delivery", "redirect",
		"edge", attempt.host, "playbackObservedMs", now.Sub(attempt.at).Milliseconds())
	return s.cur
}

// observeRedirectPictureLocked uses the advancing report that confirmed the
// redirect as first-picture evidence for clients without an explicit start.
func (s *session) observeRedirectPictureLocked(now time.Time) {
	if s.redirect.confirmed && s.exp.pictureAt.IsZero() && s.exp.failure == "" {
		s.exp.pictureAt = now
	}
}

// Add-on destinations are unsigned public media addresses. Reject every query
// (including unknown signing schemes), plus any configured credential found
// in either form of the path or hostname.
func sensitiveAddonURLWith(raw string, cfg config.Config, extraURLs, extraSecrets []string) bool {
	dest, err := url.Parse(raw)
	if err != nil || dest.Scheme != "https" || dest.Host == "" || dest.User != nil ||
		dest.ForceQuery || dest.RawQuery != "" || dest.Fragment != "" || strings.Contains(raw, "#") {
		return true
	}

	secrets := config.ProtectedValues(cfg)
	for _, s := range extraSecrets {
		if s != "" {
			secrets = append(secrets, s)
		}
	}

	manifestURLs := make([]string, 0, len(cfg.Indexers)+len(cfg.Subtitles.Providers)+len(extraURLs))
	for _, idx := range cfg.Indexers {
		if idx.Kind == config.IndexerKindStremio && strings.TrimSpace(idx.URL) != "" {
			manifestURLs = append(manifestURLs, idx.URL)
		}
	}
	for _, sub := range cfg.Subtitles.Providers {
		if sub.Kind == config.SubtitleProviderStremio && strings.TrimSpace(sub.URL) != "" {
			manifestURLs = append(manifestURLs, sub.URL)
		}
	}
	for _, extra := range extraURLs {
		if strings.TrimSpace(extra) != "" {
			manifestURLs = append(manifestURLs, extra)
		}
	}

	destHost := strings.ToLower(dest.Hostname())
	for _, manifestURL := range manifestURLs {
		u, err := url.Parse(manifestURL)
		if err != nil {
			return true
		}
		if mhost := strings.ToLower(u.Hostname()); mhost != "" {
			labels := strings.Split(mhost, ".")
			if len(labels) >= 3 {
				if destHost == mhost {
					return true
				}
				for _, label := range labels[:len(labels)-2] {
					if len(label) >= 4 && !genericAddonSubdomain(label) {
						secrets = appendManifestSecrets(secrets, label)
					}
				}
			}
		}
		if u.User != nil {
			password, _ := u.User.Password()
			secrets = append(secrets, u.User.Username(), password)
		}
		for _, values := range u.Query() {
			for _, value := range values {
				secrets = appendManifestSecrets(secrets, value)
				secrets = appendKVSecrets(secrets, value)
			}
		}
		if u.Fragment != "" {
			secrets = appendManifestSecrets(secrets, u.Fragment)
			secrets = appendKVSecrets(secrets, u.Fragment)
		}
		// Split EscapedPath before unescaping so %2F inside base64 or JSON
		// config segments does not fracture the segment.
		for _, rawSeg := range strings.Split(strings.Trim(u.EscapedPath(), "/"), "/") {
			if rawSeg == "" || strings.EqualFold(rawSeg, "manifest.json") {
				continue
			}
			seg, err := url.PathUnescape(rawSeg)
			if err != nil {
				return true
			}
			if strings.EqualFold(seg, "manifest.json") {
				continue
			}
			secrets = appendManifestSecrets(secrets, rawSeg)
			if seg != rawSeg {
				secrets = appendManifestSecrets(secrets, seg)
			}
			secrets = appendKVSecrets(secrets, seg)
		}
	}

	haystacks, ok := addonURLHaystacks(raw, dest)
	if !ok {
		return true
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		lowerSecret := strings.ToLower(secret)
		b64URL := base64.RawURLEncoding.EncodeToString([]byte(secret))
		b64Std := base64.RawStdEncoding.EncodeToString([]byte(secret))
		hexSecret := ""
		if len(secret) >= 4 {
			hexSecret = hex.EncodeToString([]byte(secret))
		}
		for _, h := range haystacks {
			if strings.Contains(h.raw, secret) ||
				strings.Contains(h.raw, b64URL) ||
				strings.Contains(h.raw, b64Std) {
				return true
			}
			if len(secret) >= 4 && (strings.Contains(h.lower, lowerSecret) || strings.Contains(h.lower, hexSecret)) {
				return true
			}
		}
	}
	return false
}

type addonHaystack struct {
	raw   string
	lower string
}

func addonURLHaystacks(raw string, dest *url.URL) ([]addonHaystack, bool) {
	seen := make(map[string]struct{}, 16)
	var out []addonHaystack
	add := func(s string) {
		if s == "" {
			return
		}
		if _, exists := seen[s]; exists {
			return
		}
		seen[s] = struct{}{}
		out = append(out, addonHaystack{raw: s, lower: strings.ToLower(s)})
	}
	addDecodedToken := func(tok string) {
		if len(tok) < 4 {
			return
		}
		if decoded, ok := decodeBase64Any(tok); ok {
			add(decoded)
			if unesc, err := url.PathUnescape(decoded); err == nil && unesc != decoded {
				add(unesc)
			}
		}
	}

	// Inspect raw escaped path segments before unescaping %2F so standard
	// base64 blobs containing %2F decode intact.
	for _, rawSeg := range strings.Split(strings.Trim(dest.EscapedPath(), "/"), "/") {
		if rawSeg == "" {
			continue
		}
		addDecodedToken(rawSeg)
		if seg, err := url.PathUnescape(rawSeg); err == nil {
			add(seg)
			addDecodedToken(seg)
		}
	}
	for _, label := range strings.Split(dest.Hostname(), ".") {
		addDecodedToken(label)
	}

	cur := raw
	for i := 0; i < 4; i++ {
		add(cur)
		for _, tok := range strings.FieldsFunc(cur, func(r rune) bool {
			return r == '/' || r == '?' || r == '#' || r == '&' || r == '|' || r == ';' || r == ',' || r == '=' || r == ':' || r == ' '
		}) {
			addDecodedToken(tok)
		}
		decoded, err := url.PathUnescape(cur)
		if err != nil {
			return nil, false
		}
		if decoded == cur {
			return out, true
		}
		cur = decoded
	}
	return nil, false
}

func genericAddonSubdomain(label string) bool {
	switch label {
	case "www", "api", "app", "cdn", "media", "stream", "streams", "addon", "addons",
		"stremio", "play", "video", "videos", "files", "dl", "download", "public":
		return true
	}
	return false
}

func appendKVSecrets(secrets []string, s string) []string {
	for _, field := range strings.FieldsFunc(s, func(r rune) bool { return r == '|' || r == '&' || r == ';' || r == ',' || r == '\n' }) {
		if _, v, found := strings.Cut(field, "="); found && v != "" {
			secrets = appendManifestSecrets(secrets, v)
		}
	}
	return secrets
}

// Manifest configuration can be a JSON object inside a path segment or a
// URL-safe/standard base64 value (JSON or k=v/raw text). Protect extracted
// values as well as the whole blob.
func appendManifestSecrets(secrets []string, segment string) []string {
	if segment == "" {
		return secrets
	}
	secrets = append(secrets, segment)
	if appendJSONSecrets(&secrets, []byte(segment)) {
		return secrets
	}
	if decoded, ok := decodeBase64Any(segment); ok {
		secrets = append(secrets, decoded)
		if !appendJSONSecrets(&secrets, []byte(decoded)) {
			secrets = appendKVSecrets(secrets, decoded)
		}
	}
	return secrets
}

func appendJSONSecrets(secrets *[]string, raw []byte) bool {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			if v != "" {
				*secrets = append(*secrets, v)
				*secrets = appendKVSecrets(*secrets, v)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		case map[string]any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(value)
	return true
}

func decodeBase64Any(s string) (string, bool) {
	trimmed := strings.TrimRight(s, "=")
	if len(trimmed) < 4 {
		return "", false
	}
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.RawStdEncoding} {
		decoded, err := enc.DecodeString(trimmed)
		if err == nil && len(decoded) > 0 && utf8.Valid(decoded) {
			return string(decoded), true
		}
	}
	return "", false
}

// directDeliveryGeneration reports the generation a redirect may name: the one
// the session was adopted with, whose bytes are the coordinates the client holds.
// The relay can keep serving a later generation at those coordinates because it
// maps them (toSource); a redirect hands the client's Range to the provider's
// file as it stands, so only the original file answers correctly. That is
// deliberately stricter than directRangeGeneration, which stays satisfied
// only while the generation still represents the file the player opened.
// A remux handoff is excluded for the same reason as the relay: it owes the
// client a 409 and a new decision, not somebody else's bytes.
func (s *session) directDeliveryGeneration() (*generation, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur, !s.closed && s.cur != nil && !s.requiresRemux && !s.directBitrateRestart.Load() && s.cur == s.virtualGen && s.originalRevision == "" &&
		(s.decision == "" || s.decision == core.DecisionDirectPlay)
}
