package sessions

import (
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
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

// redirectSiloOriginal runs only after the broker has authorized an owner and
// their bound device for this exact original-file request. playID is the local
// source ID, not the public broker session ID.
func (b *Broker) redirectSiloOriginal(w http.ResponseWriter, r *http.Request, playID string) bool {
	if b.deps.SiloOwnerDirectDelivery == nil || !b.deps.SiloOwnerDirectDelivery() {
		return false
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
	return b.redirectOriginalFile(w, r, playID, "vela original redirected to provider")
}

func (b *Broker) redirectOriginalFile(w http.ResponseWriter, r *http.Request, playID, logMsg string) bool {
	if !siloDirectRequest(r) {
		return false
	}
	d, ok := b.deps.Playback.(core.DirectDeliverer)
	if !ok {
		return false
	}
	link, ok := d.DirectDelivery(playID)
	if !ok {
		return false
	}
	edge := siloTorBoxEdge(link.URL)
	if edge == "" {
		return false
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Location", link.URL)
	w.WriteHeader(http.StatusTemporaryRedirect)
	if b.deps.Logger != nil {
		b.deps.Logger.Info(logMsg, "edge", edge)
	}
	return true
}
