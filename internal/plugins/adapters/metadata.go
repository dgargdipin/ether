package adapters

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/stremio"
)

type metadataRegistry interface {
	RegisterMetadataProvider(string, core.MetadataProvider)
}

// AttachMetadata makes both native and adapted providers use the catalogue's
// shared registration, identity checks, persistence and materialization policy.
func AttachMetadata(mgr *plugins.Manager, registry metadataRegistry) {
	if mgr == nil || registry == nil {
		return
	}
	mgr.OnSync(func(_ context.Context, r plugins.Record) {
		id := extend.PluginID(r.ID, "metadata")
		if r.Enabled && r.Manifest.HasCapability(plugins.CapMetadata) {
			registry.RegisterMetadataProvider(id, &metadataProvider{mgr, r.ID})
		} else {
			registry.RegisterMetadataProvider(id, nil)
		}
	})
}

type metadataProvider struct {
	mgr *plugins.Manager
	id  string
}

func (p *metadataProvider) ResolveMetadata(ctx context.Context, req core.MetadataRequest) (*core.Title, error) {
	rec, err := p.mgr.Get(ctx, p.id)
	if err != nil {
		return nil, err
	}
	if !rec.Enabled {
		return nil, plugins.ErrDisabled
	}
	meta := rec.Manifest.EffectiveEther().Contributes.Metadata
	if !rec.Manifest.HasCapability(plugins.CapMetadata) || meta == nil {
		return nil, core.ErrNotAvailable
	}
	accepts := false
	for _, typ := range meta.Types {
		if typ == string(req.Type) {
			accepts = true
		}
	}
	if !accepts {
		return nil, core.ErrNotAvailable
	}
	if rec.Manifest.SpeaksStremio() {
		typ := string(req.Type)
		if req.Type == core.TypeShow {
			typ = "series"
		}
		response, err := p.mgr.StremioResource(ctx, p.id, "meta", typ, req.ID, nil)
		if err != nil {
			return nil, err
		}
		return decodeStremioMetadata(response.Body, req)
	}
	body, _ := json.Marshal(req)
	resp, err := p.mgr.Call(ctx, p.id, plugins.Request{Method: "POST", Path: "/ether/metadata/resolve", Body: body})
	if err != nil {
		return nil, err
	}
	if resp.Status != 200 {
		return nil, fmt.Errorf("metadata provider returned HTTP %d", resp.Status)
	}
	var result struct {
		Title *core.Title `json:"title"`
	}
	if err = json.Unmarshal(resp.Body, &result); err != nil {
		return nil, err
	}
	return result.Title, nil
}

// decodeStremioMetadata is the protocol boundary. No Stremio-shaped values
// escape into catalogue consumers. Unsupported identities fail explicitly.
func decodeStremioMetadata(body json.RawMessage, req core.MetadataRequest) (*core.Title, error) {
	var result struct {
		Meta *struct {
			stremio.MetaPreview
			Cast      []string `json:"cast"`
			Directors []string `json:"director"`
			Adult     bool     `json:"adult"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, err
	}
	m := result.Meta
	if m == nil {
		return nil, core.ErrNotFound
	}
	typ := core.TypeMovie
	if m.Type == "series" {
		typ = core.TypeShow
	} else if m.Type != "movie" {
		return nil, fmt.Errorf("metadata: unsupported content type %q", m.Type)
	}
	if m.ID != req.ID || typ != req.Type {
		return nil, fmt.Errorf("metadata: add-on returned a different identity")
	}
	parsedIMDB, parsedTMDB, parsedTVDB := m.Ref()
	id := parseAnyInt64(m.MovieDBID)
	if id == 0 {
		id = parseAnyInt64(m.TMDBID)
	}
	if id == 0 {
		id = parsedTMDB
	}
	imdb := stremio.IMDbID(m.IMDbID)
	if imdb == "" {
		imdb = parsedIMDB
	}
	tvdb := parseAnyInt64(m.TVDBID)
	if tvdb == 0 {
		tvdb = parsedTVDB
	}
	title := &core.Title{Type: typ, Title: m.Name, Summary: m.Description, IDs: core.IDs{TMDB: id, IMDB: imdb, TVDB: tvdb}, PosterPath: m.Poster, BackdropPath: m.Background, LogoPath: m.Logo, Genres: m.Genres, Adult: m.Adult}
	if match := yearPrefixRe.FindStringSubmatch(m.ReleaseInfo); len(match) == 2 {
		title.Year, _ = strconv.Atoi(match[1])
	}
	title.Released = parseStremioReleased(m.Released)
	if title.Year == 0 && !title.Released.IsZero() {
		title.Year = title.Released.Year()
	}
	// A year alone does not invent an exact release date.
	minutes := strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(m.Runtime, "min"), "m"))
	if n, err := strconv.Atoi(minutes); err == nil && n > 0 {
		title.Runtime = time.Duration(n) * time.Minute
	}
	title.Rating, _ = strconv.ParseFloat(m.IMDBRating, 64)
	for _, name := range m.Cast {
		title.Cast = append(title.Cast, core.Person{Name: name})
	}
	for _, name := range m.Directors {
		title.Directors = append(title.Directors, core.Person{Name: name})
	}
	return title, nil
}

func parseStremioReleased(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	if len(s) >= 10 {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

var yearPrefixRe = regexp.MustCompile(`^(\d{4})`)

func parseAnyInt64(v any) int64 {
	switch val := v.(type) {
	case float64:
		return int64(val)
	case int64:
		return val
	case int:
		return int64(val)
	case json.Number:
		n, _ := val.Int64()
		return n
	case string:
		s := strings.TrimSpace(val)
		s = strings.TrimPrefix(strings.ToLower(s), "tmdb:")
		s = strings.TrimPrefix(strings.ToLower(s), "tvdb:")
		n, _ := strconv.ParseInt(s, 10, 64)
		return n
	default:
		return 0
	}
}
