package silo

import (
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const (
	etherDeliveryQuery        = "ether_delivery"
	etherDeliveryRedirectOnly = "redirect_only"
)

// appendDeliveryMarker adds the visible strict-delivery marker to an issued
// media URL. The broker's session flag enforces the guarantee without it; the
// marker lets the request show which mode it was issued for.
func appendDeliveryMarker(raw string, strict bool) string {
	if !strict {
		return raw
	}
	sep := "?"
	if strings.Contains(raw, "?") {
		sep = "&"
	}
	return raw + sep + etherDeliveryQuery + "=" + etherDeliveryRedirectOnly
}

// directDeliveryProblem is the bounded client-facing failure for a request
// that negotiated strict delivery but cannot be delivered that way.
func directDeliveryProblem(w http.ResponseWriter, status int, reason string) {
	requestID, err := controlCommandID()
	if err != nil {
		http.Error(w, "Direct delivery unavailable", status)
		return
	}
	w.Header().Set("X-Request-ID", requestID)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Ether-Playback-Error", "direct_delivery_unavailable")
	problemReply(w, status, map[string]any{
		"type":     "urn:ether:problem:direct_delivery_unavailable",
		"code":     "direct_delivery_unavailable",
		"title":    "Direct delivery unavailable",
		"status":   status,
		"reason":   reason,
		"detail":   directDeliveryMessage(reason),
		"instance": "urn:silo:request:" + requestID,
	})
}

func directDeliveryMessage(reason string) string {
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
