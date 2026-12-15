package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
)

// catalogTags is what serves owner tags: the catalog when wired, else the
// catalog helper (tests pass one value for both).
func (h *Handler) catalogTags() any {
	if h.deps.CatalogTags != nil {
		return h.deps.CatalogTags
	}
	return h.deps.CatalogHelper
}

type catalogTagger interface {
	TitleTags(context.Context, core.RatingKey) ([]string, error)
	SetTitleTags(context.Context, core.RatingKey, []string) error
}

var (
	_ catalogTagger     = (*catalog.Catalog)(nil)
	_ catalogTagLister  = (*catalog.Catalog)(nil)
	_ catalogBulkTagger = (*catalog.Catalog)(nil)
)

func (h *Handler) handleCatalogTags(w http.ResponseWriter, r *http.Request) {
	tagger, ok := h.catalogTags().(catalogTagger)
	if !ok {
		writeError(w, 503, "unavailable", "Tags are unavailable")
		return
	}
	key, err := core.ParseRatingKey(r.PathValue("key"))
	if err != nil {
		writeError(w, 404, "not_found", "no such title")
		return
	}
	if r.Method == http.MethodPut {
		var input struct {
			Tags []string `json:"tags"`
		}
		if err = json.NewDecoder(io.LimitReader(r.Body, 8193)).Decode(&input); err != nil || len(input.Tags) > 16 {
			writeError(w, 400, "invalid_tags", "Use at most 16 tags")
			return
		}
		for _, tag := range input.Tags {
			if strings.TrimSpace(tag) == "" || utf8.RuneCountInString(tag) > 64 {
				writeError(w, 400, "invalid_tags", "Each tag must contain between 1 and 64 characters")
				return
			}
		}
		if err = tagger.SetTitleTags(r.Context(), key, input.Tags); err != nil {
			h.writeServiceError(w, err)
			return
		}
	}
	tags, err := tagger.TitleTags(r.Context(), key)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"tags": tags})
}

type catalogTagLister interface {
	OwnerTagCounts(context.Context) ([]catalog.OwnerTagCount, error)
}

// handleCatalogTagList lists every owner tag in use with its title count,
// for the rules and bulk tagging pickers.
func (h *Handler) handleCatalogTagList(w http.ResponseWriter, r *http.Request) {
	lister, ok := h.catalogTags().(catalogTagLister)
	if !ok {
		writeError(w, 503, "unavailable", "Tags are unavailable")
		return
	}
	tags, err := lister.OwnerTagCounts(r.Context())
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"tags": tags})
}

type catalogBulkTagger interface {
	BulkTags(context.Context, []core.RatingKey, []string, []string) (catalog.BulkTagResult, error)
}

// handleCatalogBulkTags adds and removes owner tags on many titles at once.
func (h *Handler) handleCatalogBulkTags(w http.ResponseWriter, r *http.Request) {
	tagger, ok := h.catalogTags().(catalogBulkTagger)
	if !ok {
		writeError(w, 503, "unavailable", "Tags are unavailable")
		return
	}
	var input struct {
		Keys   []string `json:"keys"`
		Add    []string `json:"add"`
		Remove []string `json:"remove"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&input); err != nil {
		writeError(w, 400, "invalid_tags", "Send keys and the tags to add or remove")
		return
	}
	if len(input.Keys) == 0 || len(input.Keys) > 5000 {
		writeError(w, 400, "invalid_tags", "Choose between 1 and 5000 titles")
		return
	}
	if len(input.Add) == 0 && len(input.Remove) == 0 {
		writeError(w, 400, "invalid_tags", "Choose a tag to add or remove")
		return
	}
	if len(input.Add) > 16 || len(input.Remove) > 16 {
		writeError(w, 400, "invalid_tags", "Use at most 16 tags")
		return
	}
	for _, tag := range append(append([]string(nil), input.Add...), input.Remove...) {
		if _, ok := catalog.NormalizeTag(tag); !ok {
			writeError(w, 400, "invalid_tags", "Each tag must contain between 1 and 64 characters")
			return
		}
	}
	keys := make([]core.RatingKey, 0, len(input.Keys))
	for _, raw := range input.Keys {
		key, err := core.ParseRatingKey(raw)
		if err != nil {
			writeError(w, 400, "invalid_tags", "Unknown title")
			return
		}
		keys = append(keys, key)
	}
	result, err := tagger.BulkTags(r.Context(), keys, input.Add, input.Remove)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	writeJSON(w, 200, result)
}
