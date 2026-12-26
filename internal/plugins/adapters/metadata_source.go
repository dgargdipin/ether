package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// PluginMetadataSourcePrefix namespaces plugin-contributed MetadataSource IDs
// in core.MetadataSources ("plugin:<pluginID>").
const PluginMetadataSourcePrefix = "plugin:"

// PluginMetadataSourceID returns the MetadataSourceID registered for pluginID.
func PluginMetadataSourceID(pluginID string) core.MetadataSourceID {
	return core.MetadataSourceID(PluginMetadataSourcePrefix + pluginID)
}

// AttachMetadataSources registers installed plugins that declare CapMetadata
// with contributes.metadata.source: true into sources as full
// core.MetadataSource implementations ("plugin:<pluginID>").
func AttachMetadataSources(mgr *plugins.Manager, sources *core.MetadataSources) {
	if mgr == nil || sources == nil {
		return
	}
	var mu sync.Mutex
	registered := make(map[string]*pluginMetadataSource)

	remove := func(pluginID string) {
		mu.Lock()
		delete(registered, pluginID)
		mu.Unlock()
		sources.Unregister(PluginMetadataSourceID(pluginID))
	}

	mgr.OnSync(func(_ context.Context, r plugins.Record) {
		meta, ok := rawMetadataSourceMeta(r.Manifest)
		if !ok {
			remove(r.ID)
			return
		}
		snap := buildMetadataSourceSnapshot(r, meta)
		mu.Lock()
		src := registered[r.ID]
		if src == nil {
			src = &pluginMetadataSource{mgr: mgr, id: r.ID, sourceID: PluginMetadataSourceID(r.ID), snap: snap}
			registered[r.ID] = src
		} else {
			src.setSnapshot(snap)
		}
		mu.Unlock()
		sources.Register(src)
	})

	mgr.OnRemove(func(_ context.Context, id string) {
		remove(id)
	})
}

func rawMetadataSourceMeta(man plugins.Manifest) (*plugins.MetadataMeta, bool) {
	if man.Ether == nil || man.SpeaksStremio() {
		return nil, false
	}
	if !slices.Contains(man.Ether.Capabilities, plugins.CapMetadata) {
		return nil, false
	}
	meta := man.Ether.Contributes.Metadata
	if meta == nil || !meta.Source {
		return nil, false
	}
	return meta, true
}

type metadataSourceSnapshot struct {
	name       string
	enabled    bool
	mediaTypes []core.MediaType
	caps       core.MetadataCaps
}

func buildMetadataSourceSnapshot(r plugins.Record, meta *plugins.MetadataMeta) metadataSourceSnapshot {
	name := strings.TrimSpace(r.Name)
	if name == "" {
		name = strings.TrimSpace(r.Manifest.Name)
	}
	if name == "" {
		name = r.ID
	}
	seen := make(map[core.MediaType]bool, len(meta.Types))
	mediaTypes := make([]core.MediaType, 0, len(meta.Types))
	for _, raw := range meta.Types {
		typ := core.MediaType(strings.TrimSpace(raw))
		if typ != "" && !seen[typ] {
			seen[typ] = true
			mediaTypes = append(mediaTypes, typ)
		}
	}
	movies := seen[core.TypeMovie]
	shows := seen[core.TypeShow]
	var orders []string
	if shows {
		if len(meta.EpisodeOrders) > 0 {
			orders = append([]string(nil), meta.EpisodeOrders...)
		} else {
			orders = []string{core.OrderAired}
		}
	}
	return metadataSourceSnapshot{
		name:       name,
		enabled:    r.Enabled && r.Manifest.HasCapability(plugins.CapMetadata),
		mediaTypes: mediaTypes,
		caps: core.MetadataCaps{
			Movies:        movies,
			Shows:         shows,
			People:        meta.People,
			Images:        meta.Images,
			Search:        meta.Search,
			Lists:         meta.Lists,
			EpisodeOrders: orders,
		},
	}
}

type pluginMetadataSource struct {
	mgr      *plugins.Manager
	id       string
	sourceID core.MetadataSourceID

	mu   sync.RWMutex
	snap metadataSourceSnapshot
}

func (p *pluginMetadataSource) setSnapshot(snap metadataSourceSnapshot) {
	p.mu.Lock()
	p.snap = snap
	p.mu.Unlock()
}

func (p *pluginMetadataSource) snapshot() metadataSourceSnapshot {
	p.mu.RLock()
	snap := p.snap
	p.mu.RUnlock()
	return snap
}

func (p *pluginMetadataSource) ID() core.MetadataSourceID { return p.sourceID }

func (p *pluginMetadataSource) Name() string { return p.snapshot().name }

func (p *pluginMetadataSource) Enabled() bool { return p.snapshot().enabled }

func (p *pluginMetadataSource) Configured() bool { return p.snapshot().enabled }

func (p *pluginMetadataSource) Capabilities() core.MetadataCaps {
	caps := p.snapshot().caps
	if len(caps.EpisodeOrders) > 0 {
		caps.EpisodeOrders = append([]string(nil), caps.EpisodeOrders...)
	}
	return caps
}

func (p *pluginMetadataSource) MediaTypes() []core.MediaType {
	return append([]core.MediaType(nil), p.snapshot().mediaTypes...)
}

func (p *pluginMetadataSource) supportsType(typ core.MediaType) bool {
	if typ == "" {
		return false
	}
	return slices.Contains(p.snapshot().mediaTypes, typ)
}

func (p *pluginMetadataSource) supportsEpisodeOrder(kind string) bool {
	if kind == "" {
		return false
	}
	for _, supported := range p.snapshot().caps.EpisodeOrders {
		if supported == kind || (supported == "group:*" && len(kind) > len("group:") && len(kind) <= 128 && strings.HasPrefix(kind, "group:")) {
			return true
		}
	}
	return false
}

func (p *pluginMetadataSource) normalizeRef(ref core.ProviderRef, defaultType core.MediaType) core.ProviderRef {
	if ref.Source == "" || ref.Source == core.MetadataSourceID(p.id) || ref.Source == p.sourceID {
		ref.Source = p.sourceID
	}
	if ref.Type == "" && defaultType != "" {
		ref.Type = defaultType
	}
	return ref
}

func (p *pluginMetadataSource) call(ctx context.Context, path string, reqBody any) (plugins.Response, error) {
	if !p.Enabled() {
		return plugins.Response{}, plugins.ErrDisabled
	}
	h, err := p.mgr.HealthOf(ctx, p.id)
	if err != nil {
		return plugins.Response{}, err
	}
	if h.Status == "disabled" {
		return plugins.Response{}, plugins.ErrDisabled
	}
	if h.Sidecar == "waiting" {
		return plugins.Response{}, plugins.ErrUnavailable
	}
	if !core.MetadataRefreshRequested(ctx) && !h.NextRetry.IsZero() && time.Now().Before(h.NextRetry) {
		return plugins.Response{}, plugins.ErrUnavailable
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return plugins.Response{}, err
	}
	resp, err := p.mgr.Call(ctx, p.id, plugins.Request{Method: "POST", Path: path, Body: body})
	if err != nil {
		return resp, err
	}
	switch resp.Status {
	case 200:
		return resp, nil
	case 404:
		return resp, core.ErrNotFound
	case 400, 405, 501:
		return resp, core.ErrUnsupported
	default:
		msg := fmt.Sprintf("metadata source %s returned HTTP %d", path, resp.Status)
		p.mgr.RecordResponseFailure(ctx, p.id, resp, msg)
		return resp, errors.New(msg)
	}
}

func (p *pluginMetadataSource) decode(ctx context.Context, path string, resp plugins.Response, dst any) error {
	if err := json.Unmarshal(resp.Body, dst); err != nil {
		msg := fmt.Sprintf("metadata source %s returned malformed JSON: %v", path, err)
		p.mgr.RecordResponseFailure(ctx, p.id, resp, msg)
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func (p *pluginMetadataSource) Search(ctx context.Context, q core.MetadataSearch) ([]core.MetadataHit, error) {
	snap := p.snapshot()
	if !snap.caps.Search || (q.Type != "" && !slices.Contains(snap.mediaTypes, q.Type)) {
		return nil, core.ErrUnsupported
	}
	const path = "/ether/metadata/search"
	resp, err := p.call(ctx, path, q)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var result struct {
		Hits []wireMetadataHit `json:"hits"`
	}
	if err := p.decode(ctx, path, resp, &result); err != nil {
		return nil, err
	}
	return p.decodeHits(result.Hits, q.Type), nil
}

func (p *pluginMetadataSource) Lookup(ctx context.Context, ref core.ProviderRef) (*core.Title, error) {
	if !p.supportsType(ref.Type) {
		return nil, core.ErrUnsupported
	}
	if strings.TrimSpace(ref.ID) == "" {
		return nil, core.ErrNotFound
	}
	const path = "/ether/metadata/lookup"
	req := struct {
		ID      string                `json:"id"`
		Type    core.MediaType        `json:"type"`
		Source  core.MetadataSourceID `json:"source"`
		Refresh bool                  `json:"refresh,omitempty"`
	}{
		ID:      ref.ID,
		Type:    ref.Type,
		Source:  p.sourceID,
		Refresh: core.MetadataRefreshRequested(ctx),
	}
	resp, err := p.call(ctx, path, req)
	if err != nil {
		return nil, err
	}
	var result struct {
		Title *wireMetadataTitle `json:"title"`
	}
	if err := p.decode(ctx, path, resp, &result); err != nil {
		return nil, err
	}
	if result.Title == nil {
		return nil, core.ErrNotFound
	}
	return result.Title.toTitle(ref.Type), nil
}

func (p *pluginMetadataSource) Seasons(ctx context.Context, ref core.ProviderRef, order core.EpisodeOrder) ([]core.SeasonSummary, error) {
	snap := p.snapshot()
	if !snap.caps.Shows || !p.supportsEpisodeOrder(order.Kind) {
		return nil, core.ErrUnsupported
	}
	const path = "/ether/metadata/seasons"
	req := struct {
		Ref     core.ProviderRef  `json:"ref"`
		Order   core.EpisodeOrder `json:"order"`
		Refresh bool              `json:"refresh,omitempty"`
	}{
		Ref:     p.normalizeRef(ref, core.TypeShow),
		Order:   core.EpisodeOrder{Source: p.sourceID, Kind: order.Kind},
		Refresh: core.MetadataRefreshRequested(ctx),
	}
	resp, err := p.call(ctx, path, req)
	if err != nil {
		return nil, err
	}
	var result struct {
		Seasons []wireSeasonSummary `json:"seasons"`
	}
	if err := p.decode(ctx, path, resp, &result); err != nil {
		return nil, err
	}
	out := make([]core.SeasonSummary, len(result.Seasons))
	for i, s := range result.Seasons {
		row := s.SeasonSummary
		if row.Ref.ID == "" && s.ID != "" {
			row.Ref.ID = s.ID
		}
		row.Ref = p.normalizeRef(row.Ref, core.TypeSeason)
		out[i] = row
	}
	return out, nil
}

func (p *pluginMetadataSource) Episodes(ctx context.Context, ref core.ProviderRef, order core.EpisodeOrder, season int) ([]core.EpisodeDetail, error) {
	snap := p.snapshot()
	if !snap.caps.Shows || !p.supportsEpisodeOrder(order.Kind) {
		return nil, core.ErrUnsupported
	}
	const path = "/ether/metadata/episodes"
	req := struct {
		Ref     core.ProviderRef  `json:"ref"`
		Order   core.EpisodeOrder `json:"order"`
		Season  int               `json:"season"`
		Refresh bool              `json:"refresh,omitempty"`
	}{
		Ref:     p.normalizeRef(ref, core.TypeShow),
		Order:   core.EpisodeOrder{Source: p.sourceID, Kind: order.Kind},
		Season:  season,
		Refresh: core.MetadataRefreshRequested(ctx),
	}
	resp, err := p.call(ctx, path, req)
	if err != nil {
		return nil, err
	}
	var result struct {
		Episodes []wireEpisodeDetail `json:"episodes"`
	}
	if err := p.decode(ctx, path, resp, &result); err != nil {
		return nil, err
	}
	out := make([]core.EpisodeDetail, len(result.Episodes))
	for i, ep := range result.Episodes {
		row := ep.EpisodeDetail
		if row.Ref.ID == "" && ep.ID != "" {
			row.Ref.ID = ep.ID
		}
		row.Ref = p.normalizeRef(row.Ref, core.TypeEpisode)
		out[i] = row
	}
	return out, nil
}

func (p *pluginMetadataSource) EpisodeOrders(ctx context.Context, ref core.ProviderRef) ([]core.MetadataEpisodeOrder, error) {
	snap := p.snapshot()
	if !snap.caps.Shows || !slices.Contains(snap.caps.EpisodeOrders, "group:*") {
		return nil, nil
	}
	const path = "/ether/metadata/episode-orders"
	req := struct {
		Ref core.ProviderRef `json:"ref"`
	}{
		Ref: p.normalizeRef(ref, core.TypeShow),
	}
	resp, err := p.call(ctx, path, req)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrUnsupported) {
			return nil, nil
		}
		return nil, err
	}
	var result struct {
		Orders []core.MetadataEpisodeOrder `json:"orders"`
	}
	if err := p.decode(ctx, path, resp, &result); err != nil {
		return nil, err
	}
	out := make([]core.MetadataEpisodeOrder, 0, len(result.Orders))
	for _, o := range result.Orders {
		kind := strings.TrimSpace(o.Kind)
		if kind == "" {
			continue
		}
		if !strings.HasPrefix(kind, "group:") && !slices.Contains(snap.caps.EpisodeOrders, kind) {
			kind = "group:" + kind
		}
		if p.supportsEpisodeOrder(kind) {
			out = append(out, core.MetadataEpisodeOrder{Kind: kind, Label: strings.TrimSpace(o.Label)})
		}
	}
	return out, nil
}

func (p *pluginMetadataSource) FindByExternal(ctx context.Context, ids core.IDs, typ core.MediaType) ([]core.ProviderRef, error) {
	if !p.supportsType(typ) {
		return nil, core.ErrUnsupported
	}
	if ids == (core.IDs{}) {
		return nil, nil
	}
	const path = "/ether/metadata/find"
	req := struct {
		IDs  core.IDs       `json:"ids"`
		Type core.MediaType `json:"type"`
	}{
		IDs:  ids,
		Type: typ,
	}
	resp, err := p.call(ctx, path, req)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var result struct {
		Refs []core.ProviderRef `json:"refs"`
	}
	if err := p.decode(ctx, path, resp, &result); err != nil {
		return nil, err
	}
	out := make([]core.ProviderRef, 0, len(result.Refs))
	for _, ref := range result.Refs {
		if strings.TrimSpace(ref.ID) == "" {
			continue
		}
		out = append(out, p.normalizeRef(ref, typ))
	}
	return out, nil
}

func (p *pluginMetadataSource) Images(ctx context.Context, ref core.ProviderRef) (core.Artwork, error) {
	if !p.snapshot().caps.Images || (ref.Type != "" && !p.supportsType(ref.Type)) {
		return core.Artwork{}, core.ErrUnsupported
	}
	const path = "/ether/metadata/images"
	req := struct {
		ID     string                `json:"id"`
		Type   core.MediaType        `json:"type,omitempty"`
		Source core.MetadataSourceID `json:"source"`
	}{
		ID:     ref.ID,
		Type:   ref.Type,
		Source: p.sourceID,
	}
	resp, err := p.call(ctx, path, req)
	if err != nil {
		return core.Artwork{}, err
	}
	var envelope struct {
		Artwork *wireArtwork `json:"artwork"`
		wireArtwork
	}
	if err := p.decode(ctx, path, resp, &envelope); err != nil {
		return core.Artwork{}, err
	}
	if envelope.Artwork != nil {
		return envelope.Artwork.toArtwork(), nil
	}
	return envelope.wireArtwork.toArtwork(), nil
}

func (p *pluginMetadataSource) Person(ctx context.Context, ref core.ProviderRef) (*core.Person, error) {
	if !p.snapshot().caps.People {
		return nil, core.ErrUnsupported
	}
	if strings.TrimSpace(ref.ID) == "" {
		return nil, core.ErrNotFound
	}
	const path = "/ether/metadata/person"
	req := struct {
		ID     string                `json:"id"`
		Type   core.MediaType        `json:"type,omitempty"`
		Source core.MetadataSourceID `json:"source"`
	}{
		ID:     ref.ID,
		Type:   ref.Type,
		Source: p.sourceID,
	}
	resp, err := p.call(ctx, path, req)
	if err != nil {
		return nil, err
	}
	var result struct {
		Person *core.Person `json:"person"`
	}
	if err := p.decode(ctx, path, resp, &result); err != nil {
		return nil, err
	}
	if result.Person == nil {
		return nil, core.ErrNotFound
	}
	return result.Person, nil
}

func (p *pluginMetadataSource) Lists(ctx context.Context, kind core.ListKind, typ core.MediaType, page int) ([]core.MetadataHit, error) {
	snap := p.snapshot()
	if !snap.caps.Lists || (typ != "" && !slices.Contains(snap.mediaTypes, typ)) {
		return nil, core.ErrUnsupported
	}
	if page <= 0 {
		page = 1
	}
	const path = "/ether/metadata/lists"
	req := struct {
		Kind core.ListKind  `json:"kind"`
		Type core.MediaType `json:"type"`
		Page int            `json:"page"`
	}{
		Kind: kind,
		Type: typ,
		Page: page,
	}
	resp, err := p.call(ctx, path, req)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var result struct {
		Hits []wireMetadataHit `json:"hits"`
	}
	if err := p.decode(ctx, path, resp, &result); err != nil {
		return nil, err
	}
	return p.decodeHits(result.Hits, typ), nil
}

func (p *pluginMetadataSource) decodeHits(raw []wireMetadataHit, defaultType core.MediaType) []core.MetadataHit {
	out := make([]core.MetadataHit, 0, len(raw))
	for _, item := range raw {
		ref := item.Ref
		if ref.ID == "" && item.ID != "" {
			ref.ID = item.ID
		}
		ref = p.normalizeRef(ref, defaultType)
		released := item.Released.Time
		year := item.Year
		if year == 0 && !released.IsZero() {
			year = released.Year()
		}
		out = append(out, core.MetadataHit{
			Ref:        ref,
			IDs:        item.IDs,
			Title:      item.Title,
			Year:       year,
			Summary:    item.Summary,
			PosterPath: item.PosterPath,
			Released:   released,
			Adult:      item.Adult,
		})
	}
	return out
}

type wireFlexTime struct {
	time.Time
}

func (t *wireFlexTime) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		t.Time = time.Time{}
		return nil
	}
	var raw string
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	if raw == "" {
		t.Time = time.Time{}
		return nil
	}
	parsed := parseStremioReleased(raw)
	if parsed.IsZero() {
		return fmt.Errorf("invalid date %q", raw)
	}
	t.Time = parsed
	return nil
}

type wireFlexDuration time.Duration

func (d *wireFlexDuration) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*d = 0
		return nil
	}
	if trimmed[0] == '"' {
		var raw string
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return err
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			*d = 0
			return nil
		}
		if parsed, err := time.ParseDuration(raw); err == nil {
			*d = wireFlexDuration(parsed)
			return nil
		}
		minutes := strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(raw, "min"), "m"))
		if n, err := parsePositiveMinutes(minutes); err == nil {
			*d = wireFlexDuration(time.Duration(n) * time.Minute)
			return nil
		}
		return fmt.Errorf("invalid duration %q", raw)
	}
	var ns int64
	if err := json.Unmarshal(trimmed, &ns); err != nil {
		return err
	}
	*d = wireFlexDuration(time.Duration(ns))
	return nil
}

func parsePositiveMinutes(s string) (int, error) {
	var n int
	if err := json.Unmarshal([]byte(s), &n); err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("negative minutes %d", n)
	}
	return n, nil
}

type wireMetadataTitle struct {
	Type                core.MediaType    `json:"type"`
	IDs                 core.IDs          `json:"ids"`
	Title               string            `json:"title"`
	OriginalTitle       string            `json:"originalTitle"`
	SortTitle           string            `json:"sortTitle"`
	Tagline             string            `json:"tagline"`
	Summary             string            `json:"summary"`
	Year                int               `json:"year"`
	Released            wireFlexTime      `json:"released"`
	LastAirDate         wireFlexTime      `json:"lastAirDate"`
	HomeReleased        wireFlexTime      `json:"homeReleased"`
	HomeReleaseChecked  bool              `json:"homeReleaseChecked"`
	Runtime             wireFlexDuration  `json:"runtime"`
	RuntimeMinutes      int               `json:"runtimeMinutes"`
	Status              string            `json:"status"`
	Genres              []string          `json:"genres"`
	Keywords            []string          `json:"keywords"`
	AlternativeTitles   []string          `json:"alternativeTitles"`
	RemoteTrailerName   string            `json:"remoteTrailerName"`
	RemoteTrailerURL    string            `json:"remoteTrailerURL"`
	Studios             []string          `json:"studios"`
	Countries           []string          `json:"countries"`
	Language            string            `json:"language"`
	ContentRating       string            `json:"contentRating"`
	ContentRatingSource string            `json:"contentRatingSource"`
	ContentRatings      map[string]string `json:"contentRatings"`
	Adult               bool              `json:"adult"`
	Rating              float64           `json:"rating"`
	VoteCount           int               `json:"voteCount"`
	Popularity          float64           `json:"popularity"`
	PosterPath          string            `json:"posterPath"`
	BackdropPath        string            `json:"backdropPath"`
	StillPath           string            `json:"stillPath"`
	LogoPath            string            `json:"logoPath"`
	Cast                []core.Person     `json:"cast"`
	Directors           []core.Person     `json:"directors"`
	Writers             []core.Person     `json:"writers"`
	Crew                []core.Person     `json:"crew"`
	CollectionID        int64             `json:"collectionId"`
	CollectionName      string            `json:"collectionName"`
	ChildCount          int               `json:"childCount"`
	LeafCount           int               `json:"leafCount"`
}

func (w *wireMetadataTitle) toTitle(defaultType core.MediaType) *core.Title {
	typ := w.Type
	if typ == "" {
		typ = defaultType
	}
	runtime := time.Duration(w.Runtime)
	if runtime == 0 && w.RuntimeMinutes > 0 {
		runtime = time.Duration(w.RuntimeMinutes) * time.Minute
	}
	year := w.Year
	if year == 0 && !w.Released.IsZero() {
		year = w.Released.Year()
	}
	return &core.Title{
		Type:                typ,
		IDs:                 w.IDs,
		Title:               w.Title,
		OriginalTitle:       w.OriginalTitle,
		SortTitle:           w.SortTitle,
		Tagline:             w.Tagline,
		Summary:             w.Summary,
		Year:                year,
		Released:            w.Released.Time,
		LastAirDate:         w.LastAirDate.Time,
		HomeReleased:        w.HomeReleased.Time,
		HomeReleaseChecked:  w.HomeReleaseChecked,
		Runtime:             runtime,
		Status:              w.Status,
		Genres:              w.Genres,
		Keywords:            w.Keywords,
		AlternativeTitles:   w.AlternativeTitles,
		RemoteTrailerName:   w.RemoteTrailerName,
		RemoteTrailerURL:    w.RemoteTrailerURL,
		Studios:             w.Studios,
		Countries:           w.Countries,
		Language:            w.Language,
		ContentRating:       w.ContentRating,
		ContentRatingSource: w.ContentRatingSource,
		ContentRatings:      w.ContentRatings,
		Adult:               w.Adult,
		Rating:              w.Rating,
		VoteCount:           w.VoteCount,
		Popularity:          w.Popularity,
		PosterPath:          w.PosterPath,
		BackdropPath:        w.BackdropPath,
		StillPath:           w.StillPath,
		LogoPath:            w.LogoPath,
		Cast:                w.Cast,
		Directors:           w.Directors,
		Writers:             w.Writers,
		Crew:                w.Crew,
		CollectionID:        w.CollectionID,
		CollectionName:      w.CollectionName,
		ChildCount:          w.ChildCount,
		LeafCount:           w.LeafCount,
	}
}

type wireMetadataHit struct {
	ID         string           `json:"id"`
	Ref        core.ProviderRef `json:"ref"`
	IDs        core.IDs         `json:"ids"`
	Title      string           `json:"title"`
	Year       int              `json:"year"`
	Summary    string           `json:"summary"`
	PosterPath string           `json:"posterPath"`
	Released   wireFlexTime     `json:"released"`
	Adult      bool             `json:"adult"`
}

type wireSeasonSummary struct {
	core.SeasonSummary
	ID string `json:"id"`
}

type wireEpisodeDetail struct {
	core.EpisodeDetail
	ID string `json:"id"`
}

type wireArtworkFile struct {
	FilePath    string  `json:"file_path"`
	FilePathAlt string  `json:"filePath"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	ISO639      string  `json:"iso_639_1"`
	Language    string  `json:"language"`
	VoteAvg     float64 `json:"vote_average"`
	VoteAvgAlt  float64 `json:"voteAverage"`
}

func (f wireArtworkFile) toCore() core.ArtworkImageFile {
	fp := f.FilePath
	if fp == "" {
		fp = f.FilePathAlt
	}
	lang := f.ISO639
	if lang == "" {
		lang = f.Language
	}
	vote := f.VoteAvg
	if vote == 0 && f.VoteAvgAlt != 0 {
		vote = f.VoteAvgAlt
	}
	return core.ArtworkImageFile{
		FilePath: fp,
		Width:    f.Width,
		Height:   f.Height,
		ISO639:   lang,
		VoteAvg:  vote,
	}
}

type wireArtwork struct {
	Backdrops []wireArtworkFile `json:"backdrops"`
	Posters   []wireArtworkFile `json:"posters"`
	Logos     []wireArtworkFile `json:"logos"`
	Stills    []wireArtworkFile `json:"stills"`
	Thumbs    []wireArtworkFile `json:"thumbs"`
}

func (w wireArtwork) toArtwork() core.Artwork {
	convert := func(in []wireArtworkFile) []core.ArtworkImageFile {
		if len(in) == 0 {
			return nil
		}
		out := make([]core.ArtworkImageFile, len(in))
		for i, item := range in {
			out[i] = item.toCore()
		}
		return out
	}
	return core.Artwork{
		Backdrops: convert(w.Backdrops),
		Posters:   convert(w.Posters),
		Logos:     convert(w.Logos),
		Still:     convert(w.Stills),
		Thumbs:    convert(w.Thumbs),
	}
}
