package libraries

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

var allowedSiloTypes = map[string]bool{
	"movies": true, "tvshows": true, "music": true, "audiobooks": true, "books": true, "photos": true, "homevideos": true, "mixed": true,
	"movie": true, "series": true, "show": true,
	"Movie": true, "Series": true, "Season": true, "Episode": true, "Video": true, "Folder": true, "MusicArtist": true, "MusicAlbum": true, "Audio": true, "AudioBook": true, "Book": true, "PhotoAlbum": true, "Photo": true,
}

// allowedMediaBrowserItemTypes is the closed set a presentation's per-level
// MediaBrowser itemTypes may store, including types inferred from a manifest.
var allowedMediaBrowserItemTypes = map[string]bool{
	"Movie": true, "Series": true, "Season": true, "Episode": true, "Video": true, "MusicVideo": true, "Folder": true,
	"MusicArtist": true, "MusicAlbum": true, "Audio": true, "AudioBook": true,
	"Book": true, "PhotoAlbum": true, "Photo": true,
}

// ValidatePresentations validates stored or API-supplied protocol presentations.
func ValidatePresentations(p core.Presentations) error { return validatePresentations(p) }

func validatePresentations(p core.Presentations) error {
	if p.Vela != nil {
		switch p.Vela.Type {
		case "movies", "shows", "mixed":
		default:
			return fmt.Errorf("%w: vela type must be movies, shows or mixed", ErrInvalid)
		}
	}
	if p.Plex != nil {
		switch p.Plex.Base {
		case "movie", "show", "artist", "photo":
		default:
			return fmt.Errorf("%w: plex base must be movie, show, artist or photo", ErrInvalid)
		}
	}
	if p.MediaBrowser != nil {
		switch p.MediaBrowser.CollectionType {
		case "movies", "tvshows", "music", "audiobooks", "books", "photos", "homevideos", "mixed":
		default:
			return fmt.Errorf("%w: mediaBrowser collectionType must be movies, tvshows, music, audiobooks, books, photos, homevideos or mixed", ErrInvalid)
		}
		for level, itemType := range p.MediaBrowser.ItemTypes {
			if !allowedMediaBrowserItemTypes[itemType] {
				return fmt.Errorf("%w: mediaBrowser itemTypes[%s] must be Movie, Series, Season, Episode, Video, MusicVideo, Folder, MusicArtist, MusicAlbum, Audio, AudioBook, Book, PhotoAlbum or Photo", ErrInvalid, level)
			}
		}
	}
	if p.Stremio != nil {
		switch p.Stremio.Type {
		case "movie", "series", "channel", "tv":
		default:
			return fmt.Errorf("%w: stremio type must be movie, series, channel or tv", ErrInvalid)
		}
	}
	if p.Xtream != nil {
		switch p.Xtream.Category {
		case "movie", "series", "live":
		default:
			return fmt.Errorf("%w: xtream category must be movie, series or live", ErrInvalid)
		}
	}
	if p.Silo != nil && !allowedSiloTypes[p.Silo.Type] {
		return fmt.Errorf("%w: invalid silo type", ErrInvalid)
	}
	return nil
}

func isEmptyPresentations(p core.Presentations) bool {
	return !p.AdapterOnly && p.Vela == nil && p.Plex == nil && p.MediaBrowser == nil &&
		p.Stremio == nil && p.Xtream == nil && p.Silo == nil
}

// List returns every library in owner order: sort, then id (§1.3).
func (s *Service) listDB(ctx context.Context) ([]core.Library, error) {
	rows, err := store.QueryRead(ctx, store.CatalogueReader(ctx, s.db), `SELECT `+libraryCols+` FROM libraries WHERE deleted=0 ORDER BY sort, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Library
	for rows.Next() {
		lib, err := s.scanLibrary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, lib)
	}
	return out, rows.Err()
}

// snapshotTTL bounds how long a rename on another cluster node can take to
// reach this node; local writes invalidate the snapshot at once.
const snapshotTTL = 30 * time.Second

type snapshot struct {
	gen        uint64
	at         time.Time
	libs       []core.Library
	tmdbMovies bool
	tmdbShows  bool
}

// List returns every library in display order. Clients list libraries on
// every section request, so reads come from an in-memory snapshot of the
// (one row per library) table, refreshed on local writes and every
// snapshotTTL.
func (s *Service) List(ctx context.Context) ([]core.Library, error) {
	libs, err := s.cached(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]core.Library, len(libs))
	for i, lib := range libs {
		out[i] = cloneLibrary(lib)
	}
	return out, nil
}

// Get returns one library by id, or core.ErrNotFound.
func (s *Service) Get(ctx context.Context, id core.LibraryID) (core.Library, error) {
	libs, err := s.cached(ctx)
	if err != nil {
		return core.Library{}, err
	}
	for _, lib := range libs {
		if lib.ID == id {
			return cloneLibrary(lib), nil
		}
	}
	return core.Library{}, core.ErrNotFound
}

func (s *Service) cached(ctx context.Context) ([]core.Library, error) {
	snap, err := s.loadSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return snap.libs, nil
}

func (s *Service) loadSnapshot(ctx context.Context) (*snapshot, error) {
	gen := s.gen.Load()
	if snap := s.snap.Load(); snap != nil && snap.gen == gen && s.now().Sub(snap.at) < snapshotTTL {
		return snap, nil
	}
	libs, err := s.listDB(ctx)
	if err != nil {
		return nil, err
	}
	snap := &snapshot{gen: gen, at: s.now(), libs: libs}
	for _, lib := range libs {
		movies, shows := drawsOnTMDB(lib)
		snap.tmdbMovies = snap.tmdbMovies || movies
		snap.tmdbShows = snap.tmdbShows || shows
		if snap.tmdbMovies && snap.tmdbShows {
			break
		}
	}
	s.snap.Store(snap)
	return snap, nil
}

func cloneRule(r core.LibraryExclusion) core.LibraryExclusion {
	if len(r.Rules) > 0 {
		conds := make([]core.CollectionRule, len(r.Rules))
		for i, c := range r.Rules {
			if len(c.Value) > 0 {
				v := make(json.RawMessage, len(c.Value))
				copy(v, c.Value)
				c.Value = v
			}
			if len(c.Labels) > 0 {
				c.Labels = append([]string(nil), c.Labels...)
			}
			conds[i] = c
		}
		r.Rules = conds
	}
	return r
}

func cloneLibrary(lib core.Library) core.Library {
	lib.PresentOverrides.Adapters = maps.Clone(lib.PresentOverrides.Adapters)
	lib.Sources = slices.Clone(lib.Sources)
	if len(lib.Rules) > 0 {
		rules := make([]core.LibraryExclusion, len(lib.Rules))
		for i, r := range lib.Rules {
			rules[i] = cloneRule(r)
		}
		lib.Rules = rules
	}
	if len(lib.Tabs) > 0 {
		tabs := make([]core.LibraryTab, len(lib.Tabs))
		for i, t := range lib.Tabs {
			tabs[i] = t.Clone()
		}
		lib.Tabs = tabs
	}
	return lib
}

// ByKey returns one library by its immutable slug, or core.ErrNotFound.
func (s *Service) ByKey(ctx context.Context, key string) (core.Library, error) {
	libs, err := s.cached(ctx)
	if err != nil {
		return core.Library{}, err
	}
	for _, lib := range libs {
		if lib.Key == key {
			return cloneLibrary(lib), nil
		}
	}
	return core.Library{}, core.ErrNotFound
}

// Create saves a library with sources and visible visibility rules.
func (s *Service) Create(ctx context.Context, name string, mediaType core.MediaType, rules []core.LibraryExclusion, fallback string, p core.Presentations, options ...CreateOption) (core.Library, error) {
	return s.CreateWithSources(ctx, name, mediaType, rules, fallback, p, nil, options...)
}

// CreateWithSources commits the library and its newly declared sources together.
func (s *Service) CreateWithSources(ctx context.Context, name string, mediaType core.MediaType, rules []core.LibraryExclusion, fallback string, p core.Presentations, attach func(*sql.Tx, core.Library) ([]string, error), options ...CreateOption) (core.Library, error) {
	if strings.EqualFold(strings.TrimSpace(string(mediaType)), "mixed") {
		mediaType = ""
	} else {
		mediaType = core.MediaType(core.NormalizeRuleMediaType(string(mediaType)))
	}
	rules = core.NormalizeLibraryRules(rules)
	name = strings.TrimSpace(name)
	slug := slugify(name)
	if name == "" || slug == "" {
		return core.Library{}, fmt.Errorf("%w: library needs a name with letters or digits", ErrInvalid)
	}
	if mediaType != "" && !SupportsCatalogueKind(mediaType) {
		return core.Library{}, fmt.Errorf("%w: library type must be movie, show, home-video, or empty for mixed", ErrInvalid)
	}
	if err := validatePresentations(p); err != nil {
		return core.Library{}, err
	}
	if _, err := s.compileCatalogueRules(ctx, rules, fallback); err != nil {
		return core.Library{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return core.Library{}, err
	}
	defer tx.Rollback()
	id, err := nextID(ctx, tx)
	if err != nil {
		return core.Library{}, err
	}
	if err := validateLibraryReferences(rules, id); err != nil {
		return core.Library{}, err
	}
	key, err := freeKey(ctx, tx, slug)
	if err != nil {
		return core.Library{}, err
	}
	lib := core.Library{
		ID: id, Key: key, Name: name, Source: core.LibraryCatalog,
		MediaType: mediaType, Rules: rules, VisibilityDefault: fallback, Present: p, Sort: int(id),
	}
	for _, option := range options {
		option(&lib)
	}
	lib, err = s.insert(ctx, tx, lib)
	if err != nil {
		return core.Library{}, err
	}
	if attach != nil {
		lib.Sources, err = attach(tx, lib)
		if err != nil {
			return core.Library{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return core.Library{}, err
	}
	s.changed()
	return lib, nil
}

// CreateCollection saves an owner collection-library (§1.5): a named
// library that shows exactly the titles of one owner collection (an
// MDBList list, a Trakt list, a smart rule, a hand-made list…). The
// collection id is stored as given; whether it still names a collection
// is checked when the library is browsed, so a deleted collection leaves
// the library empty rather than failing the read. mediaType pins
// movie|show like a filter library. The caller passes the zero
// Presentations for the console-only default (§15.3).
func (s *Service) CreateCollection(ctx context.Context, name string, collectionID int64, mediaType core.MediaType, p core.Presentations, options ...CreateOption) (core.Library, error) {
	name = strings.TrimSpace(name)
	slug := slugify(name)
	if name == "" || slug == "" {
		return core.Library{}, fmt.Errorf("%w: collection library needs a name with letters or digits", ErrInvalid)
	}
	if collectionID <= 0 {
		return core.Library{}, fmt.Errorf("%w: collection library needs a collection", ErrInvalid)
	}
	pluginID, kindKey, pluginKind := core.ParsePluginMediaType(string(mediaType))
	if !pluginKind && !SupportsCatalogueKind(mediaType) {
		return core.Library{}, fmt.Errorf("%w: unknown collection content kind", ErrInvalid)
	}
	if err := validatePresentations(p); err != nil {
		return core.Library{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return core.Library{}, err
	}
	defer tx.Rollback()
	id, err := nextID(ctx, tx)
	if err != nil {
		return core.Library{}, err
	}
	key, err := freeKey(ctx, tx, slug)
	if err != nil {
		return core.Library{}, err
	}
	lib := core.Library{
		ID: id, Key: key, Name: name, Source: core.LibraryCollection,
		MediaType: mediaType, PluginID: pluginID, KindKey: kindKey, CollectionID: collectionID, Present: p, Sort: int(id),
	}
	for _, option := range options {
		option(&lib)
	}
	lib, err = s.insert(ctx, tx, lib)
	if err != nil {
		return core.Library{}, err
	}
	if err := tx.Commit(); err != nil {
		return core.Library{}, err
	}
	s.changed()
	return lib, nil
}

// WithoutClientPresentations keeps a local folders library as a source for
// existing catalogue libraries until the owner chooses to publish it.
func WithoutClientPresentations() CreateOption {
	return func(lib *core.Library) { lib.Present = core.Presentations{} }
}

// CreateLocalFolders saves a native local-files library (0.4). It has no
// media type: movies, shows and personal video are worked out per file by
// internal/localmedia. Its catalogue membership source is "local:<id>",
// maintained by localmedia in libraries_catalogue_members. When p is zero,
// DefaultLocalFoldersPresentations publishes it to Vela, Plex and Jellyfin/Emby.
func (s *Service) CreateLocalFolders(ctx context.Context, name string, p core.Presentations, options ...CreateOption) (core.Library, error) {
	name = strings.TrimSpace(name)
	slug := slugify(name)
	if name == "" || slug == "" {
		return core.Library{}, fmt.Errorf("%w: local folders library needs a name with letters or digits", ErrInvalid)
	}
	if isEmptyPresentations(p) {
		p = DefaultLocalFoldersPresentations()
	}
	if err := validatePresentations(p); err != nil {
		return core.Library{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return core.Library{}, err
	}
	defer tx.Rollback()
	id, err := nextID(ctx, tx)
	if err != nil {
		return core.Library{}, err
	}
	key, err := freeKey(ctx, tx, slug)
	if err != nil {
		return core.Library{}, err
	}
	lib := core.Library{
		ID: id, Key: key, Name: name, Source: core.LibraryCatalog, Sources: []string{},
		Present: p, Sort: int(id),
	}
	for _, option := range options {
		option(&lib)
	}
	lib, err = s.insert(ctx, tx, lib)
	if err != nil {
		return core.Library{}, err
	}
	if err := tx.Commit(); err != nil {
		return core.Library{}, err
	}
	s.changed()
	return lib, nil
}

// CollectionMember reports whether key is a shared member of the owner
// collection collectionID: one indexed read of collections_members by
// (spec_id, key). A deleted collection has no members and reports false,
// never an error, so a collection library simply shows nothing.
func (s *Service) CollectionMember(ctx context.Context, collectionID int64, key core.RatingKey) (bool, error) {
	if collectionID <= 0 || key == 0 {
		return false, nil
	}
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM collections_members WHERE spec_id=? AND key=? AND shared=1 LIMIT 1`,
		collectionID, int64(key)).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// UpsertPluginLibrary returns the library for one plugin media kind,
// creating it on first install (§2.5). An existing library is
// returned untouched: the stored name and presentation are
// owner-owned after install and a later manifest never overwrites
// them.
func (s *Service) UpsertPluginLibrary(ctx context.Context, pluginID, kindKey string, decl PluginLibraryDecl) (core.Library, error) {
	pluginID, kindKey = strings.TrimSpace(pluginID), strings.TrimSpace(kindKey)
	name := strings.TrimSpace(decl.Name)
	if pluginID == "" || kindKey == "" || name == "" || slugify(pluginID) == "" || slugify(kindKey) == "" {
		return core.Library{}, fmt.Errorf("%w: plugin library needs plugin, kind and name", ErrInvalid)
	}
	if err := validatePresentations(decl.Present); err != nil {
		return core.Library{}, err
	}
	// A plugin library that declares video for the other apps also shows in
	// Vela unless the plugin says otherwise, set once when the library is
	// created; the owner can switch it off in Show in apps.
	if t := inferVelaType(decl.Present); t != "" {
		decl.Present.Vela = &core.VelaPresentation{Type: t}
	}
	existing, err := s.libraryForPluginKind(ctx, pluginID, kindKey)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, core.ErrNotFound) {
		return core.Library{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return core.Library{}, err
	}
	defer tx.Rollback()
	id, err := nextID(ctx, tx)
	if err != nil {
		return core.Library{}, err
	}
	key, err := freeKey(ctx, tx, "pk-"+slugify(pluginID)+"-"+slugify(kindKey))
	if err != nil {
		return core.Library{}, err
	}
	lib, err := s.insert(ctx, tx, core.Library{
		ID: id, Key: key, Name: name, Source: core.LibraryPlugin,
		PluginID: pluginID, KindKey: kindKey, Present: decl.Present, Sort: int(id),
	})
	if err != nil {
		// A concurrent install won the (plugin, kind) unique index:
		// return its row rather than failing the install.
		if again, gerr := s.libraryForPluginKind(ctx, pluginID, kindKey); gerr == nil {
			return again, nil
		}
		return core.Library{}, err
	}
	if err := tx.Commit(); err != nil {
		if again, gerr := s.libraryForPluginKind(ctx, pluginID, kindKey); gerr == nil {
			return again, nil
		}
		return core.Library{}, err
	}
	s.changed()
	return lib, nil
}

// ByPluginKind looks up a plugin-owned library by its exact (plugin_id, kind_key)
// identity rather than its slugified key.
func (s *Service) ByPluginKind(ctx context.Context, pluginID, kindKey string) (core.Library, error) {
	return s.libraryForPluginKind(ctx, pluginID, kindKey)
}

func (s *Service) libraryForPluginKind(ctx context.Context, pluginID, kindKey string) (core.Library, error) {
	var deleted int
	if err := s.db.QueryRowContext(ctx, "SELECT deleted FROM libraries WHERE source='plugin' AND plugin_id=? AND kind_key=?", pluginID, kindKey).Scan(&deleted); err == nil && deleted != 0 {
		return core.Library{}, ErrDeleted
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return core.Library{}, err
	}
	lib, err := s.scanLibrary(s.db.QueryRowContext(ctx,
		`SELECT `+libraryCols+` FROM libraries WHERE source = 'plugin' AND plugin_id = ? AND kind_key = ? AND deleted=0`, pluginID, kindKey))
	if errors.Is(err, sql.ErrNoRows) {
		return core.Library{}, core.ErrNotFound
	}
	return lib, err
}

// Rename changes a library's display name. The key never changes.
func (s *Service) Rename(ctx context.Context, id core.LibraryID, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("%w: library name must not be empty", ErrInvalid)
	}
	return s.setColumn(ctx, id, "name", name)
}

// SetSort sets a library's owner order in every client.
func (s *Service) SetSort(ctx context.Context, id core.LibraryID, sort int) error {
	return s.setColumn(ctx, id, "sort", sort)
}

// SetHidden hides or shows a library in all clients; it stays in the
// console either way.
func (s *Service) SetHidden(ctx context.Context, id core.LibraryID, hidden bool) error {
	v := 0
	if hidden {
		v = 1
	}
	return s.setColumn(ctx, id, "hidden", v)
}

// SetPresent sets how protocols expose a library (§6.2).
func (s *Service) SetPresent(ctx context.Context, id core.LibraryID, p core.Presentations) error {
	if err := validatePresentations(p); err != nil {
		return err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.setColumn(ctx, id, "present", string(b))
}

// SetPresentAndOverrides atomically saves the effective Presentations and
// sticky per-app owner overrides for library id.
func (s *Service) SetPresentAndOverrides(ctx context.Context, id core.LibraryID, p core.Presentations, overrides core.PresentationOverrides) error {
	if err := validatePresentations(p); err != nil {
		return err
	}
	pb, err := json.Marshal(p)
	if err != nil {
		return err
	}
	ob := []byte("{}")
	if !overrides.IsEmpty() {
		ob, err = json.Marshal(overrides)
		if err != nil {
			return err
		}
	}
	res, err := s.db.ExecContext(ctx, `UPDATE libraries SET present=?, present_overrides=?, updated_at=? WHERE id=?`,
		string(pb), string(ob), s.now().Unix(), int64(id))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return core.ErrNotFound
	}
	s.changed()
	if debuggate.Enabled(ctx, s.log) {
		s.log.DebugContext(ctx, "libraries: updated presentation", "library_id", id)
	}
	return nil
}

// SetCardShape sets the owner-chosen card shape ("", "poster", "landscape", or
// "square") on library id.
func (s *Service) SetCardShape(ctx context.Context, id core.LibraryID, shape string) error {
	shape = strings.ToLower(strings.TrimSpace(shape))
	if !core.ValidCardShape(shape) {
		return fmt.Errorf("%w: card shape must be poster, landscape or square", ErrInvalid)
	}
	return s.setColumn(ctx, id, "card_shape", shape)
}

// SetQualityProfile sets the quality profile name titles in this library
// rank with. An empty name means "Default" (today's Movies/Shows
// home/away defaults). The name is stored verbatim; whether it names a
// configured profile is checked at resolution time, so a profile rename
// or a guide sync never leaves a library pointing at a missing profile.
func (s *Service) SetQualityProfile(ctx context.Context, id core.LibraryID, name string) error {
	return s.setColumn(ctx, id, "quality_profile", strings.TrimSpace(name))
}

// validateLibraryReferences checks the saved rule, including conditions in groups.
func validateLibraryReferences(rules []core.LibraryExclusion, id core.LibraryID) error {
	var check func([]core.CollectionRule) error
	check = func(conditions []core.CollectionRule) error {
		for _, condition := range conditions {
			switch condition.Field {
			case core.RuleFieldLibrary:
				var target core.LibraryID
				if json.Unmarshal(condition.Value, &target) == nil && target == id {
					return fmt.Errorf("%w: %w", ErrInvalid, ErrSelfLibraryRule)
				}
			case "group":
				var children []core.CollectionRule
				if json.Unmarshal(condition.Value, &children) == nil {
					if err := check(children); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	for _, rule := range rules {
		if err := check(rule.Rules); err != nil {
			return err
		}
	}
	return nil
}

// SetRules validates and stores TMDB visibility rules and default visibility
// on a built-in or filter library. Rules on a single-type library are pinned
// to that library's media type.
func (s *Service) SetRules(ctx context.Context, id core.LibraryID, rules []core.LibraryExclusion, visibilityDefault string) error {
	return s.SetRuleSettings(ctx, id, rules, visibilityDefault, nil)
}

// SetRuleSettings saves rules and the optional specials switch together.
func (s *Service) SetRuleSettings(ctx context.Context, id core.LibraryID, rules []core.LibraryExclusion, visibilityDefault string, specials *bool) error {
	lib, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	var showSpecials *int
	if specials != nil {
		if !lib.SupportsSeasonRules() {
			return ErrInvalid
		}
		value := 0
		if *specials {
			value = 1
		}
		showSpecials = &value
	}
	pinnedType := ""
	if lib.IsPluginBacked() || lib.HasFolderSources() || lib.FolderOnly() || lib.MediaType == "" {
		pinnedType = "mixed"
	}
	switch {
	case lib.MediaType == core.TypeMovie:
		pinnedType = string(core.TypeMovie)
	case lib.MediaType == core.TypeShow:
		pinnedType = string(core.TypeShow)
	}
	normalized := make([]core.LibraryExclusion, len(rules))
	for i, r := range core.NormalizeLibraryRules(rules) {
		cp := cloneRule(r)
		if core.IsSeasonRule(cp) {
			// Season rules judge a show's seasons, so a library that can hold
			// shows may carry them; they keep their own media type.
			if !lib.SupportsSeasonRules() {
				return fmt.Errorf("%w: season rules apply to libraries with TV shows only", ErrInvalid)
			}
			cp.MediaType = core.RuleMediaSeason
			normalized[i] = cp
			continue
		}
		if pinnedType != "" {
			cp.MediaType = pinnedType
		} else if cp.MediaType == "" {
			cp.MediaType = "mixed"
		}
		normalized[i] = cp
	}
	compile := s.compileCatalogueRules
	if lib.IsPluginBacked() {
		compile = func(ctx context.Context, specs []core.LibraryExclusion, fallback string) (*libraryfilter.Filter, error) {
			if s.compilePluginPolicy != nil {
				return s.compilePluginPolicy(ctx, lib.ID, specs, fallback)
			}
			return libraryfilter.CompilePluginPolicy(specs, fallback, nil)
		}
	}
	if _, err := compile(ctx, normalized, visibilityDefault); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	if err := validateLibraryReferences(normalized, id); err != nil {
		return err
	}
	vis := ""
	if visibilityDefault == "hide" {
		vis = "hide"
	}
	rulesJSON := "[]"
	if len(normalized) > 0 {
		b, err := json.Marshal(normalized)
		if err != nil {
			return err
		}
		rulesJSON = string(b)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE libraries SET rules = ?, visibility_default = ?, show_specials = COALESCE(?, show_specials), updated_at = ? WHERE id = ? AND deleted=0`,
		rulesJSON, vis, showSpecials, s.now().Unix(), int64(id))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return core.ErrNotFound
	}
	s.changed()
	if debuggate.Enabled(ctx, s.log) {
		s.log.DebugContext(ctx, "libraries: updated rules", "library_id", id, "rules", len(normalized), "visibility_default", vis)
	}
	return nil
}

// Delete withdraws publication and retains the declaration as a tombstone.
// Media, source membership and watch history survive removal. Retained rules
// are available only to already admitted playback and explicit restoration.
func (s *Service) Delete(ctx context.Context, id core.LibraryID) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "UPDATE libraries SET deleted=1 WHERE id=? AND deleted=0", int64(id))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return core.ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.changed()
	if debuggate.Enabled(ctx, s.log) {
		s.log.DebugContext(ctx, "libraries: deleted library", "library_id", id)
	}
	return nil
}

// ListCurrent bypasses the presentation cache for admission decisions.
func (s *Service) ListCurrent(ctx context.Context) ([]core.Library, error) {
	if !reqmemo.PageSnapshot(ctx) {
		return s.listDB(ctx)
	}
	libs, err := reqmemo.Snapshot(ctx, fmt.Sprintf("libraries:current:%p", s), func() ([]core.Library, error) {
		return s.listDB(ctx)
	})
	if err != nil {
		return nil, err
	}
	out := make([]core.Library, len(libs))
	for i, lib := range libs {
		out[i] = cloneLibrary(lib)
	}
	return out, nil
}

// RestorePluginLibrary is an explicit owner action. Keeping the original row
// preserves item references, owner settings and the exact plugin/kind identity.
func (s *Service) RestorePluginLibrary(ctx context.Context, plugin, kind string, decl PluginLibraryDecl) (core.Library, error) {
	plugin, kind = strings.TrimSpace(plugin), strings.TrimSpace(kind)
	if plugin == "" || kind == "" || strings.TrimSpace(decl.Name) == "" || slugify(plugin) == "" || slugify(kind) == "" {
		return core.Library{}, ErrInvalid
	}
	_, err := s.db.ExecContext(ctx, "UPDATE libraries SET deleted=0 WHERE source='plugin' AND plugin_id=? AND kind_key=?", strings.TrimSpace(plugin), strings.TrimSpace(kind))
	if err != nil {
		return core.Library{}, err
	}
	s.changed()
	return s.UpsertPluginLibrary(ctx, plugin, kind, decl)
}

// Purge removes an automatically withdrawn declaration, but retains owner
// tombstones even across uninstall/reinstall of the same plugin identity.
func (s *Service) Purge(ctx context.Context, id core.LibraryID) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO libraries_retired_identities(id,plugin_id,kind_key)
		SELECT id,plugin_id,kind_key FROM libraries WHERE id=? AND deleted=0
		ON CONFLICT(id) DO NOTHING`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM libraries WHERE id=? AND deleted=0`, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.changed()
	return nil
}

// LegacyPluginSections includes retired kind identities so removing the
// former owner of a hash slot cannot transfer that slot to another kind.
func (s *Service) LegacyPluginSections(ctx context.Context) (map[int]core.MediaType, error) {
	// A pre-upgrade hard deletion leaves a gap in the never-reused ID
	// sequence. Its old kind is unknowable, so there is no safe replay.
	var complete bool
	if err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM (
		SELECT id FROM libraries UNION SELECT id FROM libraries_retired_identities
	) identities)=(SELECT next-1 FROM libraries_seq WHERE id=1)`).Scan(&complete); err != nil {
		return nil, err
	}
	if !complete {
		return map[int]core.MediaType{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,plugin_id,kind_key FROM libraries WHERE source='plugin'
		UNION ALL SELECT id,plugin_id,kind_key FROM libraries_retired_identities WHERE plugin_id<>'' AND kind_key<>''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[int]core.MediaType)
	for rows.Next() {
		var id int
		var plugin, kind string
		if err := rows.Scan(&id, &plugin, &kind); err != nil {
			return nil, err
		}
		result[id] = core.PluginMediaType(plugin, kind)
	}
	return result, rows.Err()
}

// Retained returns declaration identity for plugin cleanup, including tombstones.
func (s *Service) Retained(ctx context.Context, id core.LibraryID) (core.Library, error) {
	return s.scanLibrary(s.db.QueryRowContext(ctx, "SELECT "+libraryCols+" FROM libraries WHERE id=?", int64(id)))
}

// ListRetained includes deleted declarations solely for already admitted media.
// Their original membership lets current viewer restrictions keep applying.
func (s *Service) ListRetained(ctx context.Context) ([]core.Library, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+libraryCols+" FROM libraries ORDER BY sort,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Library
	for rows.Next() {
		lib, err := s.scanLibrary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, lib)
	}
	return out, rows.Err()
}
