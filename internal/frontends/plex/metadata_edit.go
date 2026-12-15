package plex

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/go-chi/chi/v5"
)

var plexEditableFields = []struct{ wire, catalog string }{
	{"title", "title"}, {"originalTitle", "originalTitle"}, {"summary", "summary"},
	{"tagline", "tagline"}, {"year", "year"}, {"originallyAvailableAt", "releaseDate"},
	{"contentRating", "contentRating"}, {"thumb", "poster"}, {"art", "backdrop"},
}

func (s *Server) handleMetadataEdit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pr := FromContext(ctx)
	if pr.User.Delegated {
		writeHTTPError(w, http.StatusForbidden)
		return
	}
	editor := s.getHost().TitleEditor
	if editor == nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	key, err := keyParam(r)
	var section int
	if chi.URLParam(r, "section") != "" {
		sec, ok := s.sectionParam(w, r)
		if !ok {
			return
		}
		section = sec.ID
		key, err = frontend.ParseRatingKey(r.Form.Get("id"))
	}
	if err != nil || (key.Kind() != frontend.KindMovie && key.Kind() != frontend.KindShow && key.Kind() != frontend.KindEpisode) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	title, err := editor.EditableTitle(ctx, key)
	if err != nil || title == nil || !s.titleVisible(ctx, pr.User, title) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if section != 0 {
		if sec, ok := s.sectionForTitle(withPreferredSections(ctx, section), title); !ok || sec.ID != section {
			writeHTTPError(w, http.StatusNotFound)
			return
		}
	}
	fields := map[string]json.RawMessage{}
	var lock, unlock []string
	for _, field := range plexEditableFields {
		if values, ok := r.Form[field.wire+".locked"]; ok {
			if len(values) != 1 {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
			switch values[0] {
			case "1", "true":
				lock = append(lock, field.catalog)
			case "0", "false":
				unlock = append(unlock, field.catalog)
			default:
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
		}
		if field.wire == "thumb" || field.wire == "art" {
			continue
		}
		if values, ok := r.Form[field.wire+".value"]; ok {
			if len(values) != 1 {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
			if field.wire == "year" {
				year, err := strconv.Atoi(values[0])
				if err != nil && values[0] != "" {
					writeHTTPError(w, http.StatusBadRequest)
					return
				}
				fields[field.catalog], _ = json.Marshal(year)
			} else {
				fields[field.catalog], _ = json.Marshal(values[0])
			}
		}
	}
	if len(fields)+len(lock)+len(unlock) == 0 {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	if err := editor.EditOwnerTitle(ctx, key, fields, lock, unlock); err != nil {
		switch {
		case errors.Is(err, frontend.ErrUnsupported):
			writeHTTPError(w, http.StatusBadRequest)
		case errors.Is(err, frontend.ErrNotFound):
			writeHTTPError(w, http.StatusNotFound)
		default:
			writeHTTPError(w, http.StatusInternalServerError)
		}
		return
	}
	s.writeEmpty(w, r)
}

func (s *Server) projectMetadataLocks(ctx context.Context, pr *Request, key frontend.RatingKey, md *model.Metadata) {
	editor := s.getHost().TitleEditor
	if editor == nil || pr.User == nil || !pr.User.IsOwner || pr.User.Delegated {
		return
	}
	locks, err := editor.TitleLocks(ctx, key)
	if err != nil {
		return
	}
	for _, field := range plexEditableFields {
		if slices.Contains(locks, field.catalog) {
			md.Fields = append(md.Fields, model.MetadataField{Name: field.wire, Locked: true})
		}
	}
}
