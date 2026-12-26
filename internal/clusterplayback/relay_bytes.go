package clusterplayback

import (
	"io"
	"net/http"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

var representationHeaders = []string{"Range", "If-Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since"}

// Keep the original multiplicity and values so frontend precedence remains unchanged.
func copyDeliveryHeaders(dst, src http.Header, protocolHeaders []string) error {
	total := 0
	for _, name := range slices.Concat(representationHeaders, protocolHeaders) {
		values := src.Values(name)
		if len(values) > 16 {
			return ErrDenied
		}
		for _, value := range values {
			total += len(name) + len(value)
			if len(value) > 4096 || total > 16384 {
				return ErrDenied
			}
		}
		dst[name] = append([]string(nil), values...)
	}
	return nil
}

func copyRelayHeaders(w http.ResponseWriter, response *http.Response, unavailable string) bool {
	// Reject redirects before copying any headers from the private response.
	if response.StatusCode >= 300 && response.StatusCode < 400 && response.StatusCode != http.StatusNotModified {
		http.Error(w, unavailable, http.StatusBadGateway)
		return false
	}
	for _, h := range deliveryHeaders {
		if values := response.Header.Values(h); len(values) > 0 {
			w.Header()[h] = values
		}
	}
	// Pacing describes this transfer, so it is forwarded here without adding
	// it to the representation headers retained for immutable segment replay.
	if paced := response.Header.Get(core.EncoderPacedHeader); paced == "0" || paced == "1" {
		w.Header().Set(core.EncoderPacedHeader, paced)
	}
	return true
}

func copyRelayBody(w http.ResponseWriter, q *http.Request, response *http.Response) {
	if q.Method == http.MethodHead {
		return
	}
	if _, err := io.Copy(w, response.Body); err != nil && q.Context().Err() == nil {
		// Headers are committed. End the response with a transport error so
		// the client can detect a partial representation.
		panic(http.ErrAbortHandler)
	}
}
