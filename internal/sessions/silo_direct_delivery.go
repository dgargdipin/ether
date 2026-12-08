package sessions

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// velaDirectDeliveryEnabled turns the browser's direct play into a redirect to
// the provider, so the file never crosses this host. ETHER_VELA_DIRECT=0 keeps
// the proxied file path.
var velaDirectDeliveryEnabled = sync.OnceValue(func() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ETHER_VELA_DIRECT"))) {
	case "0", "false", "off", "no":
		return false
	}
	return true
})

var siloDirectRange = regexp.MustCompile(`^bytes=([0-9]+-[0-9]*|-[1-9][0-9]*)$`)

func siloDirectRequest(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	for _, h := range []string{"If-Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since"} {
		if len(r.Header.Values(h)) != 0 {
			return false
		}
	}
	ranges := r.Header.Values("Range")
	return len(ranges) == 0 || len(ranges) == 1 && siloDirectRange.MatchString(ranges[0])
}

func siloTorBoxEdge(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || (u.Port() != "" && u.Port() != "443") {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if (strings.HasSuffix(host, ".tb-cdn.pw") || strings.HasSuffix(host, ".tb-cdn.st")) && strings.HasPrefix(u.EscapedPath(), "/dld/") {
		return host
	}
	return ""
}

// strictStreamRejection reports why a negotiated direct-only session cannot
// serve this start request. Only a plain original-file output is allowed; a
// conversion would start an encoder or issue an incompatible URL.
func strictStreamRejection(s *brokerSession, req frontend.StreamRequest) string {
	if s.live || req.Format != frontend.StreamDirect || req.PrepareOnly || req.AdaptiveHLS ||
		req.AudioStream != nil || req.SubtitleStream != nil || req.ReencodeVideo ||
		req.MaxHeight != nil || req.FullTimeline || req.Continuous || req.PrimeOpening || req.LazyStart {
		return frontend.DirectDeliveryOriginalRequired
	}
	return ""
}

// deliveryMarker reports the ether_delivery=redirect_only request marker. ok
// is false for an unknown shape, which the caller rejects.
func deliveryMarker(r *http.Request) (marked, ok bool) {
	values, present := r.URL.Query()["ether_delivery"]
	if !present {
		return false, true
	}
	if len(values) != 1 {
		return false, false
	}
	if values[0] != "redirect_only" {
		return false, false
	}
	return true, true
}

// serveStrictOriginal answers an opted-in Silo original-file request. It never
// falls through to byte serving: either the provider redirect is written or a
// bounded problem is.
func (b *Broker) serveStrictOriginal(w http.ResponseWriter, r *http.Request, s *brokerSession, viewer *core.Viewer, access *frontend.SessionAccess) {
	if s.live || s.originalReplaced || s.originalFailure || s.format != frontend.StreamDirect {
		writeDirectDeliveryProblem(w, http.StatusConflict, frontend.DirectDeliveryOriginalRequired)
		return
	}
	if !viewer.IsOwner || viewer.Delegated || access == nil || access.Device.ID != s.public.Device.ID {
		writeDirectDeliveryProblem(w, http.StatusConflict, frontend.DirectDeliveryOwnerRequired)
		return
	}
	if ok, reason := b.redirectSiloOriginalReason(w, r, s.playID); !ok {
		writeDirectDeliveryProblem(w, http.StatusConflict, reason)
	}
}

// writeDirectDeliveryProblem is the one bounded failure shape for an authorized
// direct-only request. It never carries the provider URL or host.
func writeDirectDeliveryProblem(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("X-Ether-Playback-Error", "direct_delivery_unavailable")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":   "urn:ether:problem:direct_delivery_unavailable",
		"code":   "direct_delivery_unavailable",
		"title":  "Direct delivery unavailable",
		"status": status,
		"reason": reason,
		"detail": directDeliveryDetail(reason),
	})
}

func directDeliveryDetail(reason string) string {
	switch reason {
	case frontend.DirectDeliveryOwnerRequired:
		return "Playback on this server requires a device approved by the owner."
	case frontend.DirectDeliveryOriginalRequired:
		return "This title cannot be played as its original file."
	case frontend.DirectDeliveryUnsupportedRequest:
		return "This media request cannot be delivered directly."
	case frontend.DirectDeliveryNotNegotiated:
		return "This session did not negotiate direct delivery."
	case frontend.DirectDeliveryDisabled:
		return "Direct delivery is disabled on this server."
	default:
		return "The provider link for this file is not available."
	}
}

// redirectSiloOriginal runs only after the broker has authorized an owner and
// their bound device for this exact original-file request. playID is the local
// source ID, not the public broker session ID.
func (b *Broker) redirectSiloOriginal(w http.ResponseWriter, r *http.Request, playID string) bool {
	ok, _ := b.redirectSiloOriginalReason(w, r, playID)
	return ok
}

func (b *Broker) redirectSiloOriginalReason(w http.ResponseWriter, r *http.Request, playID string) (bool, string) {
	if b.deps.SiloOwnerDirectDelivery == nil || !b.deps.SiloOwnerDirectDelivery() {
		return false, frontend.DirectDeliveryDisabled
	}
	return b.redirectOriginalFile(w, r, playID, "silo original redirected to provider")
}

// redirectVelaOriginal is the Vela counterpart. Same owner-only rule, because
// the signed provider URL carries the account credential; the difference is
// only who follows it. The bytes go CDN edge to viewer directly, which is the
// whole point: this host carries none of them.
func (b *Broker) redirectVelaOriginal(w http.ResponseWriter, r *http.Request, playID string) bool {
	if b.deps.SiloOwnerDirectDelivery == nil || !b.deps.SiloOwnerDirectDelivery() || !velaDirectDeliveryEnabled() {
		return false
	}
	ok, _ := b.redirectOriginalFile(w, r, playID, "vela original redirected to provider")
	return ok
}

func (b *Broker) redirectOriginalFile(w http.ResponseWriter, r *http.Request, playID, logMsg string) (bool, string) {
	if !siloDirectRequest(r) {
		return false, frontend.DirectDeliveryUnsupportedRequest
	}
	d, ok := b.deps.Playback.(core.DirectDeliverer)
	if !ok {
		return false, frontend.DirectDeliveryProviderUnavailable
	}
	link, ok := d.DirectDelivery(playID)
	if !ok {
		return false, frontend.DirectDeliveryProviderUnavailable
	}
	edge := siloTorBoxEdge(link.URL)
	if edge == "" {
		return false, frontend.DirectDeliveryProviderUnavailable
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Location", link.URL)
	w.WriteHeader(http.StatusTemporaryRedirect)
	if b.deps.Logger != nil {
		b.deps.Logger.Info(logMsg, "edge", edge)
	}
	return true, ""
}
