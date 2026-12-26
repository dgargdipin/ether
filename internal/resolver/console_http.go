package resolver

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"github.com/braedonsaunders/ether/internal/frontend/kit/paging"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// ConsoleCatalog is the catalogue surface the release console needs
// (satisfied by core.Catalog).
type ConsoleCatalog interface {
	Get(ctx context.Context, key core.RatingKey) (*core.Title, error)
	Children(ctx context.Context, key core.RatingKey) ([]core.Title, error)
}

// ConsoleDeps wires the release console's owner API.
type ConsoleDeps struct {
	Catalog         ConsoleCatalog
	TorrentFiles    func(context.Context, core.Release) ([]core.ReleaseFile, error)
	BlockBadRelease func(context.Context, BlockRequest, string) (BlockEntry, error)
	// TitleBlockSwitchNodes lists the playback nodes to notify after a title block.
	TitleBlockSwitchNodes  func(context.Context) ([]string, error)
	WakeTitleBlockSwitches func()
	// Invalidate drops anything prepared for a title (playback's
	// pre-resolved warm entries) so the next play honours a change.
	Invalidate func(core.RatingKey)
	Logger     *slog.Logger
	// Guides reads TRaSH Guides for quality profile imports; nil uses
	// GitHub with default options.
	Guides *TrashGuides
	// Dictionarry reads Profilarr (Dictionarry) quality profiles for
	// imports; nil uses GitHub with default options.
	Dictionarry *Dictionarry
	// SaveConfig saves an import through the owner's validated config
	// path: it applies mutate to the current settings (again if they changed
	// meanwhile), validates and saves them. nil disables imports.
	SaveConfig func(mutate func(*config.Config) error) error
	// SyncQuality runs one imported-profile sync now, updating the saved
	// profiles and reporting what changed. nil disables the sync button.
	SyncQuality func(ctx context.Context) (QualitySyncReport, error)
}

// ConsoleHandler serves the release console under the owner API (mounted
// at /ether/api/releases behind owner authentication):
//
//	GET    /profiles                     profiles interactive search can rank with
//	POST   /search?key=&profile=&fresh=1
//	POST   /titles/{key}/children        seasons of a show, episodes of a season
//	POST   /health   {key, releaseId}
//	POST   /forget   {key}
//	GET    /pins
//	POST   /pins     {key, releaseId | infoHash, name?, note, fallback?}
//	POST   /pins/batch {pins: [{key, releaseId | infoHash, name?}], note, fallback?}
//	DELETE /pins/{key}
//	GET    /blocklist?key=&source=&q=&limit=&offset=
//	POST   /blocklist {releaseId, key, reason, name, indexer}
//	DELETE /blocklist/{releaseId}
//	GET    /history?key=&show=&background=1&limit=&offset=
//	GET    /history/{id}?candidates=all
//	GET    /trash/{app}/profiles         TRaSH Guides quality profiles (radarr, sonarr)
//	GET    /dictionarry/{app}/profiles   Profilarr (Dictionarry) quality profiles (radarr, sonarr)
//	POST   /quality-import/preview       {app, source, profile | json}
//	POST   /quality-import               {app, source, profile | json, name}
//	POST   /quality/sync                 sync imported profiles from their guides
func (s *Service) ConsoleHandler(deps ConsoleDeps) http.Handler {
	if deps.Logger == nil {
		deps.Logger = s.log
	}
	if deps.Guides == nil {
		deps.Guides = NewTrashGuides(TrashOptions{})
	}
	if deps.Dictionarry == nil {
		deps.Dictionarry = NewDictionarry(DictionarryOptions{})
	}
	h := &consoleAPI{s: s, deps: deps}
	mux := &route.Mux{}
	mux.HandleFunc("GET /profiles", h.profiles)
	mux.HandleFunc("GET /presets", h.presets)
	mux.HandleFunc("POST /rules/preview", h.previewRules)
	mux.HandleFunc("POST /search", h.search)
	mux.HandleFunc("POST /season", h.season)
	mux.HandleFunc("POST /titles/{key}/children", h.children)
	mux.HandleFunc("POST /health", h.health)
	mux.HandleFunc("POST /forget", h.forget)
	mux.HandleFunc("GET /source-overrides", h.listOverrides)
	mux.HandleFunc("POST /source-overrides/preview", h.previewOverride)
	mux.HandleFunc("POST /source-overrides", h.putOverride)
	mux.HandleFunc("DELETE /source-overrides/{key}", h.removeOverride)
	mux.HandleFunc("POST /nzb", h.addNZB)
	mux.HandleFunc("GET /pins", h.listPins)
	mux.HandleFunc("POST /pins", h.pin)
	mux.HandleFunc("POST /pins/batch", h.pinBatch)
	mux.HandleFunc("DELETE /pins/{key}", h.unpin)
	mux.HandleFunc("GET /blocklist", h.blocklist)
	mux.HandleFunc("POST /blocklist", func(w http.ResponseWriter, r *http.Request) { h.block(w, r, false) })
	if deps.BlockBadRelease != nil {
		mux.HandleFunc("POST /bad-release", func(w http.ResponseWriter, r *http.Request) { h.block(w, r, true) })
	}
	mux.HandleFunc("DELETE /blocklist/{id}", h.unblock)
	mux.HandleFunc("PUT /title-blocks/{key}", h.titleBlock)
	mux.HandleFunc("DELETE /runtime-rejections/{key}/{id}", h.allowRuntimeRelease)
	mux.HandleFunc("GET /history", h.history)
	mux.HandleFunc("GET /history/{id}", h.historyEntry)
	mux.HandleFunc("GET /trash/{app}/profiles", h.trashProfiles)
	mux.HandleFunc("GET /dictionarry/{app}/profiles", h.dictionarryProfiles)
	mux.HandleFunc("POST /quality-databases/check", h.checkQualityDatabase)
	mux.HandleFunc("POST /quality-import/preview", h.previewImport)
	mux.HandleFunc("POST /quality-import", h.applyImport)
	mux.HandleFunc("POST /quality/sync", h.syncQuality)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		consoleError(w, http.StatusNotFound, "not_found", "no such release console endpoint")
	})
	// Indexer requests the owner starts here are console searches.
	return route.Wrap(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(core.WithIndexerPurpose(r.Context(), core.IndexerPurposeConsole)))
		})
	})
}

type consoleAPI struct {
	s    *Service
	deps ConsoleDeps
}

func consoleJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":"encode_failed","message":"failed to encode response"}}` + "\n"))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(b)
	_, _ = w.Write([]byte("\n"))
}

// consoleError writes the owner API's uniform error shape.
func consoleError(w http.ResponseWriter, status int, code, msg string) {
	consoleJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}})
}

func (h *consoleAPI) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, core.ErrNotFound):
		consoleError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrUnknownRelease):
		consoleError(w, http.StatusNotFound, "unknown_release", err.Error())
	case errors.Is(err, ErrUnknownProfile), errors.Is(err, ErrNotPinnable):
		consoleError(w, http.StatusBadRequest, "invalid", err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		consoleError(w, http.StatusGatewayTimeout, "timeout", "the indexers or providers did not answer in time")
	default:
		h.deps.Logger.Warn("release console request failed", "err", err)
		consoleError(w, http.StatusBadGateway, "upstream", err.Error())
	}
}

func (h *consoleAPI) invalidate(key core.RatingKey) {
	if key != 0 && h.deps.Invalidate != nil {
		h.deps.Invalidate(key)
	}
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		consoleError(w, http.StatusBadRequest, "invalid", "invalid request body")
		return false
	}
	return true
}

// parseKey parses a rating key; when playable is set it must be a movie
// or an episode.
func parseKey(w http.ResponseWriter, raw string, playable bool) (core.RatingKey, bool) {
	k, err := core.ParseRatingKey(strings.TrimSpace(raw))
	if err != nil || (playable && !pinnableKey(k)) {
		consoleError(w, http.StatusBadRequest, "invalid", "key must be a movie or episode rating key")
		return 0, false
	}
	return k, true
}

// title loads a playable title from the catalogue.
func (h *consoleAPI) title(w http.ResponseWriter, ctx context.Context, key core.RatingKey) (*core.Title, bool) {
	if h.deps.Catalog == nil {
		consoleError(w, http.StatusNotImplemented, "not_implemented", "the catalogue is not available")
		return nil, false
	}
	t, err := h.deps.Catalog.Get(ctx, key)
	if err != nil || t == nil {
		if err == nil || errors.Is(err, core.ErrNotFound) {
			consoleError(w, http.StatusNotFound, "not_found", "no such title")
		} else {
			h.fail(w, err)
		}
		return nil, false
	}
	return t, true
}

func pageParams(r *http.Request) (limit, offset int) {
	q := r.URL.Query()
	limit, _ = strconv.Atoi(q.Get("limit"))
	offset, _ = paging.ParseOffset(q.Get("offset"), max(0, limit))
	return limit, offset
}

func (h *consoleAPI) profiles(w http.ResponseWriter, r *http.Request) {
	def, names := h.s.ConsoleProfiles()
	if names == nil {
		names = []string{}
	}
	consoleJSON(w, http.StatusOK, map[string]any{"default": def, "profiles": names,
		"special": []string{ProfileNone, ProfileDownload}})
}

// browserRelease is rel as the owner's browser may see it. NZB links carry
// the indexer's API key, magnet links can carry tracker passkeys, and an
// addon's stream URL and headers can carry the addon's (or its debrid
// account's) credentials; the console never needs any of them (pins and
// health checks look releases up by ID in the server's own results), so
// all are dropped. GUIDs (and the guid attribute) may themselves be download
// links.
func browserRelease(rel core.Release) core.Release {
	rel.NZBURL, rel.MagnetURL, rel.GUID, rel.GUIDAttr = "", "", "", ""
	rel.StreamURL, rel.StreamHeaders = "", nil
	if origin, err := url.Parse(rel.StreamOrigin); err == nil && origin.Host != "" {
		rel.StreamOrigin = (&url.URL{Scheme: origin.Scheme, Host: origin.Host}).String()
	} else {
		rel.StreamOrigin = ""
	}
	rel.AddonSubtitles = nil
	if rel.Protocol == core.ProtocolUnstated {
		rel.Protocol = ""
	}
	return rel
}

// browserPin is p with its release made safe for the browser.
func browserPin(p Pin) Pin {
	p.Origin = p.Release.Origin
	p.Release = browserRelease(p.Release)
	return p
}

// redactSearchResults sanitizes the response rows owned by the handler.
func redactSearchResults(releases []ConsoleRelease, pin *Pin) {
	for i := range releases {
		releases[i].Origin = releases[i].Release.Origin
		releases[i].Release = browserRelease(releases[i].Release)
	}
	if pin != nil {
		*pin = browserPin(*pin)
	}
}

func (h *consoleAPI) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	key, ok := parseKey(w, q.Get("key"), true)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	t, ok := h.title(w, ctx, key)
	if !ok {
		return
	}
	fresh := q.Get("fresh") == "1" || q.Get("fresh") == "true"
	res, err := h.s.SearchReleases(ctx, t, SearchOptions{Profile: q.Get("profile"), Fresh: fresh})
	if err != nil {
		h.fail(w, err)
		return
	}
	if catalog, ok := h.deps.Catalog.(interface {
		ReleaseConsensusRuntime(context.Context, core.RatingKey) (time.Duration, time.Duration, error)
	}); ok {
		effective, original, err := catalog.ReleaseConsensusRuntime(ctx, t.Key)
		actualMin, originalMin := int(effective.Round(time.Minute)/time.Minute), int(original.Round(time.Minute)/time.Minute)
		if err == nil && actualMin > 0 && originalMin > 0 && actualMin != originalMin {
			res.RuntimeConsensus = &ConsoleRuntimeConsensus{ReleaseMinutes: actualMin, CatalogueMinutes: originalMin}
		}
	}
	redactSearchResults(res.Releases, res.Pin)
	consoleJSON(w, http.StatusOK, res)
}

func (h *consoleAPI) season(w http.ResponseWriter, r *http.Request) {
	if h.deps.Catalog == nil {
		consoleError(w, http.StatusNotImplemented, "not_implemented", "the catalogue is not available")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	q := r.URL.Query()
	var seasonKey core.RatingKey
	if raw := strings.TrimSpace(q.Get("key")); raw != "" {
		k, ok := parseKey(w, raw, false)
		if !ok {
			return
		}
		if k.Kind() != core.KindSeason {
			consoleError(w, http.StatusBadRequest, "invalid", "key must be a season rating key")
			return
		}
		seasonKey = k
	} else if showRaw := strings.TrimSpace(q.Get("show")); showRaw != "" {
		showKey, ok := parseKey(w, showRaw, false)
		if !ok {
			return
		}
		if showKey.Kind() != core.KindShow {
			consoleError(w, http.StatusBadRequest, "invalid", "show must be a show rating key")
			return
		}
		n, err := strconv.Atoi(strings.TrimSpace(q.Get("season")))
		if err != nil || n < 0 || n >= 10_000 {
			consoleError(w, http.StatusBadRequest, "invalid", "season must be a valid season number")
			return
		}
		seasons, err := h.deps.Catalog.Children(ctx, showKey)
		if err != nil {
			h.fail(w, err)
			return
		}
		for _, season := range seasons {
			if season.Type == core.TypeSeason && season.Season == n {
				seasonKey = season.Key
				break
			}
		}
		if seasonKey == 0 {
			h.fail(w, core.ErrNotFound)
			return
		}
	} else {
		consoleError(w, http.StatusBadRequest, "invalid", "season key or show and season are required")
		return
	}
	episodes, err := h.deps.Catalog.Children(ctx, seasonKey)
	if err != nil {
		h.fail(w, err)
		return
	}
	seasonTitle, err := h.deps.Catalog.Get(ctx, seasonKey)
	if err != nil || seasonTitle == nil {
		if err == nil {
			err = core.ErrNotFound
		}
		h.fail(w, err)
		return
	}
	header := *seasonTitle
	showTitle, _ := h.deps.Catalog.Get(ctx, header.ShowKey)
	if showTitle != nil {
		if header.ShowTitle == "" {
			header.ShowTitle = showTitle.Title
		}
		for i := range episodes {
			ep := &episodes[i]
			if ep.Type == "" {
				ep.Type = core.TypeEpisode
			}
			if ep.ShowKey == 0 {
				ep.ShowKey = showTitle.Key
			}
			if ep.ShowTitle == "" {
				ep.ShowTitle = showTitle.Title
			}
			if ep.ShowOriginalTitle == "" {
				ep.ShowOriginalTitle = showTitle.OriginalTitle
			}
			if ep.ShowEnglishTitle == "" {
				ep.ShowEnglishTitle = showTitle.EnglishTitle
			}
			if len(ep.ShowAlternativeTitles) == 0 && len(showTitle.AlternativeTitles) > 0 {
				ep.ShowAlternativeTitles = showTitle.AlternativeTitles
			}
			if ep.ShowYear == 0 {
				ep.ShowYear = showTitle.Year
			}
			if ep.ShowEpisodeCount == 0 && showTitle.LeafCount > 0 {
				ep.ShowEpisodeCount = showTitle.LeafCount
			}
			if ep.ShowIDs == (core.IDs{}) {
				ep.ShowIDs = showTitle.IDs
			}
			if len(ep.Countries) == 0 && len(showTitle.Countries) > 0 {
				ep.Countries = showTitle.Countries
			}
			if ep.Language == "" {
				ep.Language = showTitle.Language
			}
		}
	}
	fresh := q.Get("fresh") == "1" || q.Get("fresh") == "true"
	res, err := h.s.SeasonReleases(ctx, &header, episodes, SearchOptions{Profile: q.Get("profile"), Fresh: fresh})
	if err != nil {
		h.fail(w, err)
		return
	}
	// Keep exactly the releases shown to the owner, with their original
	// episode and server-only file selectors. The shared recent cache can
	// evict earlier episodes before a large season search even finishes.
	choices := make(map[seasonPinChoice]core.Release)
	for i := range res.Episodes {
		ep := &res.Episodes[i]
		for _, result := range ep.Releases {
			choice := seasonPinChoice{key: ep.Key, id: result.Release.ID}
			if _, exists := choices[choice]; !exists {
				choices[choice] = result.Release
			}
		}
		redactSearchResults(ep.Releases, ep.Pin)
	}
	if len(choices) > 0 {
		id := rand.Text()
		h.s.con.mu.Lock()
		if h.s.con.seasonPins.Add(id, choices) {
			res.PinSearch = id
		}
		h.s.con.mu.Unlock()
	}
	consoleJSON(w, http.StatusOK, res)
}

// childTitle is a season or episode for the title picker.
type childTitle struct {
	Key     string `json:"key"`
	Type    string `json:"type"`
	Title   string `json:"title"`
	Season  int    `json:"season,omitempty"`
	Episode int    `json:"episode,omitempty"`
	Aired   string `json:"aired,omitempty"`
	Pinned  bool   `json:"pinned,omitempty"`
	// Fallback is set when the pin is a preference that normal ranking
	// replaces when it cannot be used.
	Fallback bool `json:"fallback,omitempty"`
}

func (h *consoleAPI) children(w http.ResponseWriter, r *http.Request) {
	key, ok := parseKey(w, r.PathValue("key"), false)
	if !ok {
		return
	}
	if key.Kind() != core.KindShow && key.Kind() != core.KindSeason {
		consoleError(w, http.StatusBadRequest, "invalid", "key must be a show or season rating key")
		return
	}
	if h.deps.Catalog == nil {
		consoleError(w, http.StatusNotImplemented, "not_implemented", "the catalogue is not available")
		return
	}
	kids, err := h.deps.Catalog.Children(r.Context(), key)
	if err != nil {
		h.fail(w, err)
		return
	}
	out := make([]childTitle, 0, len(kids))
	for _, t := range kids {
		c := childTitle{Key: t.Key.String(), Type: string(t.Type), Title: t.Title, Season: t.Season, Episode: t.Episode}
		if date := cmp.Or(t.EpisodeAirDate, t.Released); !date.IsZero() {
			c.Aired = date.Format("2006-01-02")
		}
		var p Pin
		p, c.Pinned = h.s.PinFor(t.Key)
		c.Fallback = c.Pinned && p.Fallback
		out = append(out, c)
	}
	consoleJSON(w, http.StatusOK, map[string]any{"items": out})
}

func (h *consoleAPI) health(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Key       string `json:"key"`
		ReleaseID string `json:"releaseId"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if in.ReleaseID == "" {
		consoleError(w, http.StatusBadRequest, "invalid", "releaseId is required")
		return
	}
	var key core.RatingKey
	if in.Key != "" {
		var ok bool
		if key, ok = parseKey(w, in.Key, true); !ok {
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	res, err := h.s.CheckRelease(ctx, in.ReleaseID, key)
	if err != nil {
		h.fail(w, err)
		return
	}
	if res.Blocked {
		h.invalidate(key)
	}
	consoleJSON(w, http.StatusOK, res)
}

func (h *consoleAPI) forget(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Key string `json:"key"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	key, ok := parseKey(w, in.Key, true)
	if !ok {
		return
	}
	t, ok := h.title(w, r.Context(), key)
	if !ok {
		return
	}
	if err := h.s.ForgetPlayback(r.Context(), t); err != nil {
		h.fail(w, err)
		return
	}
	h.invalidate(key)
	consoleJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *consoleAPI) listPins(w http.ResponseWriter, r *http.Request) {
	pins, _ := h.s.pinViews(r.Context())
	for i := range pins {
		pins[i].Pin = browserPin(pins[i].Pin)
	}
	consoleJSON(w, http.StatusOK, map[string]any{"pins": pins})
}

func (h *consoleAPI) pin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Key       string `json:"key"`
		ReleaseID string `json:"releaseId"`
		InfoHash  string `json:"infoHash"`
		Name      string `json:"name"`
		Note      string `json:"note"`
		// Fallback is optional: omitted or false keeps today's strict pin.
		Fallback bool `json:"fallback"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	key, ok := parseKey(w, in.Key, true)
	if !ok {
		return
	}
	hasID := strings.TrimSpace(in.ReleaseID) != ""
	hasHash := strings.TrimSpace(in.InfoHash) != ""
	if hasID == hasHash {
		consoleError(w, http.StatusBadRequest, "invalid", "provide releaseId or infoHash")
		return
	}
	if len(in.Name) > 500 {
		consoleError(w, http.StatusBadRequest, "invalid", "name is too long")
		return
	}
	if len(in.Note) > 500 {
		consoleError(w, http.StatusBadRequest, "invalid", "note is too long")
		return
	}
	var t *core.Title
	name := ""
	if h.deps.Catalog != nil {
		if got, err := h.deps.Catalog.Get(r.Context(), key); err == nil && got != nil {
			t = got
			name = consoleTitleName(got)
		}
	}
	// A pin never reads a URL, magnet or tracker from the request: either the
	// release comes from the server's own search results, or Ether builds a
	// trackerless magnet itself from a validated BitTorrent info hash.
	var rel core.Release
	if hasID {
		var found bool
		rel, found = h.s.LookupRelease(in.ReleaseID)
		if !found {
			h.fail(w, ErrUnknownRelease)
			return
		}
	} else {
		var valid bool
		rel, valid = h.s.infoHashRelease(r.Context(), key, t, in.InfoHash, in.Name)
		if !valid {
			consoleError(w, http.StatusBadRequest, "invalid", "infoHash must be a 40-character hex or 32-character base32 info hash")
			return
		}
	}
	p, err := h.s.PinWithFallback(r.Context(), key, name, rel, in.Note, in.Fallback)
	if err != nil {
		h.fail(w, err)
		return
	}
	h.invalidate(key)
	consoleJSON(w, http.StatusOK, browserPin(p))
}

func (h *consoleAPI) pinBatch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Pins []struct {
			Key       string `json:"key"`
			ReleaseID string `json:"releaseId"`
			InfoHash  string `json:"infoHash"`
			Name      string `json:"name"`
		} `json:"pins"`
		Note      string `json:"note"`
		PinSearch string `json:"pinSearch"`
		// Fallback applies to every pin in the batch; omitted means strict.
		Fallback bool `json:"fallback"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if len(in.Pins) == 0 {
		consoleError(w, http.StatusBadRequest, "invalid", "at least one pin is required")
		return
	}
	if len(in.Pins) > 500 {
		consoleError(w, http.StatusBadRequest, "too_many_pins", "too many pins in one request")
		return
	}
	if len(in.Note) > 500 {
		consoleError(w, http.StatusBadRequest, "note_too_long", "note is too long")
		return
	}
	type failure struct {
		Key    string `json:"key"`
		Reason string `json:"reason"`
	}
	var failures []failure
	status := http.StatusNotFound
	type prepared struct {
		key  core.RatingKey
		name string
		rel  core.Release
	}
	var choices map[seasonPinChoice]core.Release
	if in.PinSearch != "" {
		h.s.con.mu.Lock()
		choices, _ = h.s.con.seasonPins.Get(in.PinSearch)
		h.s.con.mu.Unlock()
	}
	ready := make([]prepared, 0, len(in.Pins))
	for _, item := range in.Pins {
		key, err := core.ParseRatingKey(strings.TrimSpace(item.Key))
		if err != nil || !pinnableKey(key) {
			failures = append(failures, failure{item.Key, "invalid_episode"})
			status = http.StatusBadRequest
			continue
		}
		hasID := strings.TrimSpace(item.ReleaseID) != ""
		hasHash := strings.TrimSpace(item.InfoHash) != ""
		if hasID == hasHash {
			failures = append(failures, failure{item.Key, "invalid_choice"})
			status = http.StatusBadRequest
			continue
		}
		if len(item.Name) > 500 {
			failures = append(failures, failure{item.Key, "name_too_long"})
			status = http.StatusBadRequest
			continue
		}
		var t *core.Title
		name := ""
		if h.deps.Catalog != nil {
			if got, err := h.deps.Catalog.Get(r.Context(), key); err == nil && got != nil {
				t = got
				name = consoleTitleName(got)
			}
		}
		var rel core.Release
		if hasID {
			var found bool
			if in.PinSearch != "" {
				rel, found = choices[seasonPinChoice{key: key, id: item.ReleaseID}]
			} else {
				rel, found = h.s.LookupRelease(item.ReleaseID)
			}
			if !found {
				failures = append(failures, failure{item.Key, "unknown_release"})
				continue
			}
		} else {
			var valid bool
			rel, valid = h.s.infoHashRelease(r.Context(), key, t, item.InfoHash, item.Name)
			if !valid {
				failures = append(failures, failure{item.Key, "invalid_hash"})
				status = http.StatusBadRequest
				continue
			}
		}
		ready = append(ready, prepared{key: key, name: name, rel: rel})
	}
	if len(failures) > 0 {
		consoleJSON(w, status, map[string]any{
			"error":    map[string]string{"code": "invalid_pins", "message": "Some releases could not be pinned."},
			"failures": failures,
		})
		return
	}
	out := make([]Pin, 0, len(ready))
	for _, item := range ready {
		p, err := h.s.PinWithFallback(r.Context(), item.key, item.name, item.rel, in.Note, in.Fallback)
		if err != nil {
			reason := "save_failed"
			if errors.Is(err, core.ErrNotMediaFile) {
				reason = "not_media"
			}
			h.deps.Logger.Warn("episode pin failed", "key", item.key, "err", err)
			consoleJSON(w, http.StatusBadGateway, map[string]any{
				"error":    map[string]string{"code": "pin_write_failed", "message": "Some releases could not be pinned."},
				"pins":     out,
				"failures": []failure{{item.key.String(), reason}},
			})
			return
		}
		h.invalidate(item.key)
		out = append(out, browserPin(p))
	}
	consoleJSON(w, http.StatusOK, map[string]any{"pins": out})
}

func (h *consoleAPI) unpin(w http.ResponseWriter, r *http.Request) {
	key, ok := parseKey(w, r.PathValue("key"), true)
	if !ok {
		return
	}
	had, err := h.s.Unpin(r.Context(), key)
	if err != nil {
		h.fail(w, err)
		return
	}
	if !had {
		consoleError(w, http.StatusNotFound, "not_found", "the title has no pin")
		return
	}
	h.invalidate(key)
	w.WriteHeader(http.StatusNoContent)
}

func (h *consoleAPI) blocklist(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := BlockFilter{Query: q.Get("q"), Source: q.Get("source")}
	if f.Source != "" && f.Source != BlockAuto && f.Source != BlockOwner {
		consoleError(w, http.StatusBadRequest, "invalid", "source must be auto or owner")
		return
	}
	if raw := q.Get("key"); raw != "" {
		k, ok := parseKey(w, raw, true)
		if !ok {
			return
		}
		f.TitleKey = k
	}
	f.Limit, f.Offset = pageParams(r)
	items, total, err := h.s.Blocklist(r.Context(), f)
	if err != nil {
		h.fail(w, err)
		return
	}
	consoleJSON(w, http.StatusOK, map[string]any{"items": items, "total": total})
}

func (h *consoleAPI) block(w http.ResponseWriter, r *http.Request, live bool) {
	var in struct {
		ReleaseID string `json:"releaseId"`
		Key       string `json:"key"`
		Reason    string `json:"reason"`
		Name      string `json:"name"`
		Indexer   string `json:"indexer"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if in.ReleaseID == "" || len(in.ReleaseID) > 200 {
		consoleError(w, http.StatusBadRequest, "invalid", "releaseId is required")
		return
	}
	if len(in.Reason) > 500 || len(in.Name) > 500 || len(in.Indexer) > 200 {
		consoleError(w, http.StatusBadRequest, "invalid", "reason, name or indexer is too long")
		return
	}
	req := BlockRequest{ReleaseID: in.ReleaseID, Name: in.Name, Indexer: in.Indexer}
	if in.Key != "" {
		k, ok := parseKey(w, in.Key, true)
		if !ok {
			return
		}
		req.TitleKey = k
		if h.deps.Catalog != nil {
			if t, err := h.deps.Catalog.Get(r.Context(), k); err == nil && t != nil {
				req.TitleName = consoleTitleName(t)
			}
		}
	}
	block := h.s.Block
	if live {
		block = h.deps.BlockBadRelease
	}
	e, err := block(r.Context(), req, in.Reason)
	if err != nil {
		h.fail(w, err)
		return
	}
	if !live {
		h.invalidate(e.TitleKey)
	}
	consoleJSON(w, http.StatusOK, e)
}

func (h *consoleAPI) unblock(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		consoleError(w, http.StatusBadRequest, "invalid", "release id is required")
		return
	}
	e, err := h.s.Unblock(r.Context(), id)
	if err != nil {
		h.fail(w, err)
		return
	}
	h.invalidate(e.TitleKey)
	w.WriteHeader(http.StatusNoContent)
}

type consoleHistoryRecord struct {
	HistoryRecord
	Origin *core.ReleaseOrigin         `json:"origin,omitempty"`
	Trace  *traceWithOrigins           `json:"trace,omitempty"`
	Search []searchCandidateWithOrigin `json:"search,omitempty"`
}

func browserHistory(h HistoryRecord) consoleHistoryRecord {
	out := consoleHistoryRecord{HistoryRecord: h, Origin: h.origin, Search: searchWithOrigins(h.Search)}
	if h.Trace != nil {
		trace := projectTraceOrigins(h.Trace)
		out.Trace = &trace
	}
	return out
}

func (h *consoleAPI) history(w http.ResponseWriter, r *http.Request) {
	var f HistoryFilter
	if raw := r.URL.Query().Get("key"); raw != "" {
		k, ok := parseKey(w, raw, false)
		if !ok {
			return
		}
		f.TitleKey = k
	}
	if raw := r.URL.Query().Get("show"); raw != "" {
		k, ok := parseKey(w, raw, false)
		if !ok {
			return
		}
		f.ShowKey = k
	}
	f.Background = r.URL.Query().Get("background") == "1"
	f.Limit, f.Offset = pageParams(r)
	items, total, err := h.s.History(r.Context(), f)
	if err != nil {
		h.fail(w, err)
		return
	}
	out := make([]consoleHistoryRecord, len(items))
	for i, item := range items {
		out[i] = browserHistory(item)
	}
	consoleJSON(w, http.StatusOK, map[string]any{"items": out, "total": total})
}

func (h *consoleAPI) historyEntry(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		consoleError(w, http.StatusBadRequest, "invalid", "invalid history id")
		return
	}
	e, err := h.s.HistoryEntry(r.Context(), id)
	if err == nil && r.URL.Query().Get("candidates") == "all" {
		e.Search, err = h.s.HistorySearch(r.Context(), id)
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	consoleJSON(w, http.StatusOK, browserHistory(e))
}
