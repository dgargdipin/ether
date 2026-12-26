package catalogue

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func marketplaceError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func (m *Marketplaces) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !m.options.OperatorPolicy.AdmitHTTP(w, operatorpolicy.Marketplace) {
		return
	}
	if r.Method == http.MethodPost {
		stale := r.URL.Query().Get("ifStale") == "1"
		if _, err := m.refresh(r.Context(), stale, !stale, ""); err != nil {
			if errors.Is(err, ErrSignatureInvalid) {
				marketplaceError(w, http.StatusBadGateway, "signature_invalid", errMarketplaceSignature.Error())
			} else {
				marketplaceError(w, http.StatusBadGateway, "refresh_failed", errMarketplaceRefresh.Error())
			}
			return
		}
	}
	if id := r.PathValue("entry"); id != "" {
		item, err := m.Detail(r.Context(), id)
		switch {
		case errors.Is(err, plugins.ErrNotFound):
			marketplaceError(w, http.StatusNotFound, "marketplace_plugin_not_found", "Plugin not found.")
		case err != nil:
			marketplaceError(w, http.StatusInternalServerError, "marketplace_read", "Could not load the marketplace.")
		default:
			writeJSON(w, http.StatusOK, item)
		}
		return
	}
	q := r.URL.Query()
	items, err := m.Search(r.Context(), Filter{
		Query: firstNonEmpty(q.Get("q"), q.Get("query"), q.Get("search")),
		Kind:  q.Get("kind"), Category: q.Get("category"), Capability: q.Get("capability"),
		IncludeRevoked: q.Get("includeRevoked") == "1" || q.Get("revoked") == "1",
	})
	if err != nil {
		marketplaceError(w, http.StatusInternalServerError, "marketplace_read", "Could not load the marketplace.")
		return
	}
	var fetched int64
	var configured bool
	var lastError string
	for _, market := range m.snapshot() {
		service := market.service
		if service == nil {
			continue
		}
		service.mu.RLock()
		at, failed := service.fetchedAt, service.lastErr != ""
		service.mu.RUnlock()
		unix := int64(0)
		if !at.IsZero() {
			unix = at.Unix()
		}
		if !configured || unix < fetched {
			fetched = unix
		}
		configured = true
		if failed {
			lastError = errMarketplaceRefresh.Error()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries": items, "configured": configured, "fetchedAt": fetched, "lastError": lastError,
	})
}

func (m *Marketplaces) SettingsHTTP(w http.ResponseWriter, r *http.Request) {
	if !m.options.OperatorPolicy.AdmitHTTP(w, operatorpolicy.Marketplace) {
		return
	}
	var err error
	switch r.Method {
	case http.MethodPost:
		var req struct {
			Link      string `json:"link"`
			PublicKey string `json:"publicKey"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req) != nil || strings.TrimSpace(req.Link) == "" {
			marketplaceError(w, http.StatusBadRequest, "marketplace_input", "Enter a marketplace link that ends in index.json.")
			return
		}
		err = m.Add(r.Context(), req.Link, req.PublicKey)
	case http.MethodDelete:
		err = m.Remove(r.Context(), r.PathValue("marketplace"))
	case http.MethodPut:
		var req struct {
			ShowAdultContent *bool `json:"showAdultContent"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req) != nil || req.ShowAdultContent == nil {
			marketplaceError(w, http.StatusBadRequest, "marketplace_input", "Choose whether to show adult content.")
			return
		}
		err = m.SetAdultContent(r.Context(), *req.ShowAdultContent)
	}
	switch {
	case errors.Is(err, plugins.ErrNotFound):
		marketplaceError(w, http.StatusNotFound, "marketplace_not_found", "Marketplace not found.")
	case errors.Is(err, errMarketplaceLocked):
		marketplaceError(w, http.StatusConflict, "marketplace_locked", err.Error())
	case errors.Is(err, errMarketplaceRefresh), errors.Is(err, errMarketplaceSignature):
		marketplaceError(w, http.StatusBadGateway, "marketplace_refresh", err.Error())
	case err != nil:
		var input *marketplaceInputError
		if errors.As(err, &input) || errors.Is(err, errDuplicateMarketplace) {
			marketplaceError(w, http.StatusBadRequest, "marketplace_input", err.Error())
		} else {
			marketplaceError(w, http.StatusInternalServerError, "marketplace_save", "Could not save marketplace settings.")
		}
	default:
		writeJSON(w, http.StatusOK, m.Settings())
	}
}
