package sessions

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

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
	if b.deps.SiloOwnerDirectDelivery == nil || !b.deps.SiloOwnerDirectDelivery() || !siloDirectRequest(r) {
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
		b.deps.Logger.Info("silo original redirected to provider", "edge", edge)
	}
	return true
}
