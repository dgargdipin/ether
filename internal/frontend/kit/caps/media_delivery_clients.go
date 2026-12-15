package caps

import (
	"net/http"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
)

type measuredDeliveryClient struct {
	protocol            core.Protocol
	userAgentProduct    string   // exact product/version token
	credentialHeaders   []string // exact set of headers observed on the request and dropped off-origin
	plexProduct         string   // X-Plex-Product on the measured part request, if any
	plexPlatform        string   // X-Plex-Platform on the measured part request, if any
	mediaBrowserClient  string   // Client field in the measured authorization header, if needed
	mediaBrowserVersion string   // Version field in that header
}

// Each entry must be backed by a cross-origin 307 measurement for this frontend,
// client version, and complete set of credential headers. A clean same-origin
// hop alone says nothing about which headers the player sends to the provider.
var measuredDeliveryClients = []measuredDeliveryClient{}

var deliveryCredentialHeaders = [...]string{
	"Authorization", "Cookie", "X-Emby-Authorization", "X-Emby-Token", "X-MediaBrowser-Token", "X-Plex-Token",
}

// RequestHeaderCredential reports whether r carries a known account credential header.
func RequestHeaderCredential(r *http.Request) bool {
	if r != nil {
		for _, header := range deliveryCredentialHeaders {
			if len(r.Header.Values(header)) > 0 {
				return true
			}
		}
	}
	return false
}

// DirectRequestHeadersSafe reports whether the request has no credential headers
// or the measured client drops all of its observed credential headers off-origin.
func DirectRequestHeadersSafe(r *http.Request, protocol core.Protocol) bool {
	if !RequestHeaderCredential(r) {
		return true
	}
	for _, client := range measuredDeliveryClients {
		if client.protocol == protocol && client.matches(r.Header) {
			return true
		}
	}
	return false
}

func (c measuredDeliveryClient) matches(headers http.Header) bool {
	if c.userAgentProduct == "" || len(c.credentialHeaders) == 0 {
		return false
	}
	for _, name := range deliveryCredentialHeaders {
		values := headers.Values(name)
		if slices.Contains(c.credentialHeaders, name) {
			if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
				return false
			}
		} else if len(values) != 0 {
			return false
		}
	}
	if c.protocol == "plex" &&
		(!matchesMeasuredHeader(headers.Values("X-Plex-Product"), c.plexProduct) ||
			!matchesMeasuredHeader(headers.Values("X-Plex-Platform"), c.plexPlatform)) {
		return false
	}
	if c.mediaBrowserClient != "" || c.mediaBrowserVersion != "" {
		identity, _ := authhdr.MediaBrowser(headers.Get("Authorization"))
		if len(identity) == 0 {
			identity, _ = authhdr.MediaBrowser(headers.Get("X-Emby-Authorization"))
		}
		if identity["Client"] != c.mediaBrowserClient || identity["Version"] != c.mediaBrowserVersion {
			return false
		}
	}
	agents := headers.Values("User-Agent")
	if len(agents) != 1 {
		return false
	}
	products := strings.FieldsFunc(agents[0], func(r rune) bool {
		return r == ' ' || r == '\t' || r == '(' || r == ')'
	})
	return slices.Contains(products, c.userAgentProduct)
}

func matchesMeasuredHeader(values []string, measured string) bool {
	if measured == "" {
		return len(values) == 0
	}
	return len(values) == 1 && values[0] == measured
}
