package xtream

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/frontend"
)

const pageSize = 250

func jsonEncoder(w http.ResponseWriter, v any) error { return json.NewEncoder(w).Encode(v) }

// walk keeps one policy-filtered page in memory and never fetches item details
// per listing row. Category selection is pushed down to the library query.
// emit gets the login whose ids hold its title's page.
func (i *instance) walk(r *http.Request, l login, kind string, emit func(*http.Request, login, frontend.Title) error) error {
	views, err := i.host.Experience.Views(r.Context(), l.viewer)
	if err != nil {
		return err
	}
	cat := r.URL.Query().Get("category_id")
	for _, v := range views {
		if string(v.Type) != kind || cat != "" && cat != "0" && cat != v.ID {
			continue
		}
		if exporter, ok := i.host.Experience.(frontend.LibraryExporter); ok {
			err := walkExportPages(r.Context(), exporter, l.viewer, l.device, v.ID, pageSize, func(ctx context.Context, page frontend.LibraryExportPage) (login, error) {
				pl := l.forPage()
				if kind == "show" {
					return pl, nil
				}
				return pl, i.preparePage(ctx, pl, page.Items)
			}, func(page frontend.LibraryExportPage, pl login) error {
				pageRequest := r
				if kind == "show" {
					if batch, ok := i.host.Experience.(interface {
						PrepareExportChildren(context.Context, *frontend.Viewer, []frontend.Title) (context.Context, error)
					}); ok {
						shows := make([]frontend.Title, 0, len(page.Items))
						for _, title := range page.Items {
							if title.Key.Kind() == frontend.KindShow && !title.Key.Allocated() {
								shows = append(shows, title)
							}
						}
						ctx, err := batch.PrepareExportChildren(r.Context(), l.viewer, shows)
						if err != nil {
							return err
						}
						pageRequest = r.WithContext(ctx)
					}
				}
				for _, t := range page.Items {
					if string(t.Type) == kind {
						if err := emit(pageRequest, pl, t); err != nil {
							return err
						}
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			continue
		}
		for offset := 0; ; {
			if err := r.Context().Err(); err != nil {
				return err
			}
			page, err := i.host.Experience.LibraryItems(r.Context(), l.viewer, l.device, v.ID, frontend.ItemQuery{Offset: offset, Limit: pageSize, Sort: "title"})
			if err != nil {
				return err
			}
			if len(page.Items) > pageSize {
				return errors.New("unbounded catalogue response")
			}
			if kind != "show" {
				if err := i.preparePage(r.Context(), l, page.Items); err != nil {
					return err
				}
			}
			for _, t := range page.Items {
				if string(t.Type) == kind {
					if err := emit(r, l, t); err != nil {
						return err
					}
				}
			}
			offset += len(page.Items)
			if offset >= page.Total {
				break
			}
			if len(page.Items) == 0 {
				return errors.New("incomplete catalogue response")
			}
		}
	}
	return nil
}

func (i *instance) children(r *http.Request, l login, key frontend.RatingKey, emit func(frontend.Title) error) error {
	for offset := 0; offset < 20000; {
		p, err := i.host.Experience.Children(r.Context(), l.viewer, l.device, key, frontend.ItemQuery{Offset: offset, Limit: pageSize})
		if err != nil {
			return err
		}
		if len(p.Items) > pageSize {
			return errors.New("unbounded child response")
		}
		for _, t := range p.Items {
			if err := emit(t); err != nil {
				return err
			}
		}
		offset += len(p.Items)
		if offset >= p.Total {
			return nil
		}
		if len(p.Items) == 0 {
			return errors.New("incomplete children")
		}
	}
	return errors.New("series capacity exceeded")
}

// preparePage assigns protocol IDs to one page of titles.
func (i *instance) preparePage(ctx context.Context, l login, titles []frontend.Title) error {
	clear(l.ids)
	refs := make([]string, len(titles))
	for j, t := range titles {
		refs[j] = strconv.FormatInt(int64(t.Key), 10)
	}
	allocated, err := i.host.IDs.CompactBatch(ctx, "xtream", "item", refs)
	if err != nil {
		return err
	}
	for j, t := range titles {
		l.ids[t.Key] = allocated[refs[j]]
	}
	return nil
}

func parseCompactID(raw string) (int32, error) {
	n, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != raw {
		return 0, errors.New("invalid identifier")
	}
	return int32(n), nil
}

func (i *instance) resolveItem(r *http.Request, id string) (frontend.RatingKey, error) {
	n, err := parseCompactID(id)
	if err != nil {
		return 0, err
	}
	ref, err := i.host.IDs.Resolve(r.Context(), "xtream", "item", n)
	if err != nil {
		return 0, err
	}
	key, err := strconv.ParseInt(ref, 10, 64)
	return frontend.RatingKey(key), err
}
