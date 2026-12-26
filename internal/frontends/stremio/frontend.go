// Package stremio presents Ether's viewer-specific Stremio addon.
package stremio

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/frontend/kit/support"
)

// writeJSON encodes before writing the status, so an unencodable value is a
// 500, never an empty 200.
func writeJSON(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	status := http.StatusOK
	if err != nil {
		slog.Error("encode response", "component", "stremio", "err", err)
		b, status = []byte(`{"error":{"code":"encode_failed","message":"the server could not encode this response"}}`), http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

const MountPath = "/stremio"

// AddonBasePath adds the mount to a public path prefix unless it already
// ends in the mount.
func AddonBasePath(prefix string) string {
	prefix = strings.TrimRight(prefix, "/")
	if strings.HasSuffix(prefix, MountPath) {
		return prefix
	}
	return prefix + MountPath
}

// Frontend is mounted on the main listener under /stremio.
type Frontend struct{}

func (Frontend) Describe() frontend.Descriptor {
	return frontend.Descriptor{ID: "stremio", Name: "Stremio", Version: "1.0.0", Clients: []string{"Stremio"}, SettingsSchema: frontend.AccountSchema("addon")}
}

func (Frontend) Mount(_ context.Context, host frontend.Host) (frontend.Instance, error) {
	if host.Identity == nil || host.Experience == nil || host.Sessions == nil {
		return nil, errors.New("stremio requires identity, experience and sessions")
	}
	i := &instance{host: host}
	if err := i.registerRoutes(); err != nil {
		return nil, err
	}
	return i, nil
}

// RegisteredRoutes enumerates the same routes mounted by the frontend.
func RegisteredRoutes() ([]route.Route, error) {
	i := &instance{}
	if err := i.registerRoutes(); err != nil {
		return nil, err
	}
	return i.router.Routes(), nil
}

func (i *instance) registerRoutes() error {
	i.router = &route.Router{}
	if err := i.router.Handle(http.MethodGet, "/{credential}/manifest.json", http.HandlerFunc(i.manifest)); err != nil {
		return err
	}
	for _, pattern := range []string{"/{credential}/catalog/{type}/{id}", "/{credential}/catalog/{type}/{id}/{extra...}"} {
		if err := i.router.Handle(http.MethodGet, pattern, http.HandlerFunc(i.catalog)); err != nil {
			return err
		}
	}
	if err := i.router.Handle(http.MethodGet, "/{credential}/meta/{type}/{id}", http.HandlerFunc(i.meta)); err != nil {
		return err
	}
	if err := i.router.Handle(http.MethodGet, "/image/{secret}", http.HandlerFunc(i.image)); err != nil {
		return err
	}
	if err := i.router.Handle(http.MethodGet, "/{credential}/stream/{type}/{id}", http.HandlerFunc(i.stream)); err != nil {
		return err
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		if err := i.router.Handle(method, frontend.LazyStreamPathPrefix+"{rest...}", http.HandlerFunc(i.serveLazy)); err != nil {
			return err
		}
	}
	return nil
}

type instance struct {
	host   frontend.Host
	router *route.Router
	pages  catalogPages
}

const catalogPageTTL = 15 * time.Second

// catalogPages keeps authorized catalogue cards per viewer, device and page freshness
// for up to catalogPageTTL. A catalogue, policy, or grant change drops it
// immediately; the TTL ensures model builds and hourly rotations expire it.
// Artwork is rendered separately for each request.
type catalogPages struct {
	mu      sync.Mutex
	entries map[catalogQueryKey]catalogPage
}

type catalogPage struct {
	fresh       frontend.PageFreshness
	at          time.Time
	until       time.Time
	cards       []catalogCard
	impressions []frontend.NeutralImpression
}

func (i *instance) Handler() http.Handler {
	next := support.Wrap(i.host.Support, "stremio", func(r *http.Request) (*frontend.Viewer, frontend.Device) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if len(parts) < 2 || parts[0] == "image" || parts[0] == "sessions" {
			return nil, frontend.Device{}
		}
		v, err := i.host.Identity.Resolve(r.Context(), parts[0])
		if err != nil || v == nil {
			return nil, frontend.Device{}
		}
		return v, deviceFor(parts[0])
	}, func(path string) string {
		parts := strings.Split(path, "/")
		if len(parts) > 1 {
			parts[1] = "*"
		}
		return strings.Join(parts, "/")
	}, i.router)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Expose-Headers", frontend.EncoderPacedHeader)
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Range")
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			ctx := r.Context()
			if !reqmemo.Active(ctx) {
				ctx = reqmemo.With(ctx)
			}
			if frontend.RequestMemoFrom(ctx) == nil {
				ctx = frontend.WithRequestMemo(ctx)
			}
			r = r.WithContext(ctx)
		}
		if strings.HasPrefix(r.URL.Path, MountPath+"/") {
			r = r.Clone(r.Context())
			u := *r.URL
			escaped := u.EscapedPath()
			u.Path = strings.TrimPrefix(u.Path, MountPath)
			_, rest, _ := strings.Cut(strings.TrimPrefix(escaped, "/"), "/")
			u.RawPath = "/" + rest
			r.URL = &u
		}
		next.ServeHTTP(w, r)
	})
}
func (Frontend) ReservedPaths() []string { return []string{MountPath} }

func (*instance) Listeners() []frontend.ListenerSpec {
	return frontend.SharedListenerSpecs(Frontend{}.ReservedPaths())
}
func (*instance) Discovery() []frontend.Announcer { return nil }
func (*instance) Status(context.Context) frontend.Status {
	return frontend.Status{TargetVersion: "1.0", Conformance: "partial"}
}
func (*instance) Close(context.Context) error { return nil }
func (i *instance) Routes() []route.Route     { return i.router.Routes() }

func (i *instance) observeClient(r *http.Request, credential string, viewer *frontend.Viewer) {
	if i.host.ClientSeen != nil {
		i.host.ClientSeen(deviceFor(credential).ID)
	}
	support.Seen(r, i.host.Support, "stremio", viewer, deviceFor(credential))
}

func (i *instance) manifest(w http.ResponseWriter, r *http.Request) {
	credential := r.PathValue("credential")
	viewer, err := i.host.Identity.Resolve(r.Context(), credential)
	if err != nil || viewer == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	i.observeClient(r, credential, viewer)
	views, err := i.host.Experience.Views(r.Context(), viewer)
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	catalogs := []any{}
	genres := map[string][]string{}
	// Genres are read in full on the request's own context from the
	// maintained facet tallies: a picker is never cut short by a timer.
	genreCtx := frontend.WithIndexedFacetReads(r.Context())
	for _, catalog := range catalogDescriptors(views) {
		extras := make([]any, 0, len(catalog.extras))
		for _, name := range catalog.extras {
			extra := map[string]any{"name": name}
			if name == "genre" {
				// Stremio shows a genre picker only for an extra that lists
				// its options; without them Discover offers no genre filter.
				options, ok := genres[catalog.typ]
				if !ok {
					options, err = i.genreOptions(genreCtx, viewer, deviceFor(credential), views, catalog.typ)
					if err != nil {
						slog.Error("read genre options", "component", "stremio", "type", catalog.typ, "err", err)
						http.Error(w, "Unavailable", http.StatusServiceUnavailable)
						return
					}
					genres[catalog.typ] = options
				}
				if len(options) > 0 {
					extra["options"] = options
				}
			}
			extras = append(extras, extra)
		}
		catalogs = append(catalogs, map[string]any{"type": catalog.typ, "id": catalog.id, "name": catalog.name, "extra": extras})
	}
	collections, err := i.collectionCatalogs(r, viewer, deviceFor(credential))
	if err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	catalogs = append(catalogs, collections...)
	writeJSON(w, map[string]any{
		"id": "org.ether.viewer", "version": "1.0.0", "name": "Ether",
		"types": []string{"movie", "series", "channel", "tv"}, "resources": []string{"catalog", "meta", "stream"},
		"idPrefixes": []string{"tmdb:", "tt", "pk:", catalogKeyPrefix},
		"catalogs":   catalogs,
	})
}

// maxGenreOptions bounds the genre picker a catalogue declares.
const maxGenreOptions = 100

// genreOptions lists the genres of the catalogue libraries of one Stremio
// type, as the values the catalog's genre extra filters by. A library
// without a genre facet adds none; no genres leaves the extra as it was. Any
// other read failure fails the manifest rather than listing genres missing.
func (i *instance) genreOptions(ctx context.Context, viewer *frontend.Viewer, device frontend.Device, views []frontend.View, typ string) ([]string, error) {
	read := i.host.Experience.Facets
	if reader, ok := i.host.Experience.(frontend.FilterFacetReader); ok {
		read = reader.FilterFacets
	}
	counts := make(map[string]int)
	for _, view := range views {
		if view.PluginID != "" || stremioLibraryType(view) != typ {
			continue
		}
		facets, err := read(ctx, viewer, device, view.ID, "genre")
		if errors.Is(err, frontend.ErrNotFound) || errors.Is(err, frontend.ErrNotAvailable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, facet := range facets {
			if facet.Key != "" {
				counts[facet.Key] += facet.Count
			}
		}
	}
	out := make([]string, 0, len(counts))
	for key := range counts {
		out = append(out, key)
	}
	slices.SortFunc(out, func(a, b string) int {
		if order := cmp.Compare(counts[b], counts[a]); order != 0 {
			return order
		}
		return strings.Compare(a, b)
	})
	if len(out) > maxGenreOptions {
		out = out[:maxGenreOptions]
	}
	slices.Sort(out)
	return out, nil
}
