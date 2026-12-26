package debrid

import (
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"golang.org/x/net/publicsuffix"
)

type torBoxTokenTargetKey struct{}
type torBoxMediaProofKey struct{}

func torBoxTokenPayload(p Payload) bool {
	return p.Kind == config.DebridTorBox && (p.TorBoxTokenHost != "" || urlHasToken(p.URL))
}

func torBoxPublicURL(u *url.URL) bool {
	host := u.Hostname()
	return u.Scheme == "https" && u.User == nil && (u.Host == host || u.Host == host+":443") &&
		safefetch.IsPublicDNSName(host)
}

// torBoxTokenSlot replaces one exact token value while preserving every
// other query component and its order.
func torBoxTokenSlot(raw, old, next string) (string, bool) {
	if guardProviderURL("", raw, true) != nil {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || !torBoxPublicURL(u) {
		return "", false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query["token"]) != 1 || query["token"][0] != old {
		return "", false
	}
	fields := strings.Split(u.RawQuery, "&")
	for i, field := range fields {
		if strings.HasPrefix(field, "token=") {
			fields[i] = "token=" + url.QueryEscape(next)
			u.RawQuery = strings.Join(fields, "&")
			return u.String(), true
		}
	}
	return "", false
}

func urlHasToken(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return strings.Contains(strings.ToLower(raw), "token=")
	}
	for _, field := range strings.Split(u.RawQuery, "&") {
		name, _, _ := strings.Cut(field, "=")
		if decoded, err := url.QueryUnescape(name); err == nil && strings.EqualFold(decoded, "token") {
			return true
		}
	}
	return false
}

func torBoxRelayEdge(originalHost, target string) bool {
	u, err := url.Parse(target)
	if err != nil || !torBoxPublicURL(u) {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	domain, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return false
	}
	original, err := publicsuffix.EffectiveTLDPlusOne(strings.TrimSuffix(strings.ToLower(originalHost), "."))
	if err == nil && domain == original {
		return true
	}
	switch domain {
	case "tb-cdn.io", "tb-cdn.st", "tb-cdn.pw", "tb-cdn.cx", "tb-cdn.earth":
		return true
	}
	return false
}
