package vela

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/contentrating"
)

func acceptLanguageRegions(header string) []string {
	return contentrating.AcceptLanguageRegions(header)
}

func (i *instance) preferredRatingRegions(r *http.Request) []string {
	var language, serverRegion string
	if r != nil {
		language = r.Header.Get("Accept-Language")
	}
	if i != nil && i.host.CatalogRegion != nil {
		serverRegion = i.host.CatalogRegion()
	}
	return contentrating.PreferredRegions(language, serverRegion)
}

func varyLanguage(w http.ResponseWriter) {
	w.Header().Set("Vary", "Authorization, X-Vela-Device-Id, X-Vela-Language, Accept-Language")
}
