package subtitles

// Cache-only sidecar listing and viewer-driven subtitle search ("on-demand"
// subtitles in Plex's terms).
//
// Sidecars reach Plex clients as external Stream elements on the title's
// Part. Before a play session exists the Plex front end only has an
// estimated MediaInfo, so it lists the sidecars already on disk for the
// title (CachedSidecars). A file is downloaded only when the viewer picks
// a search result (DownloadOnDemand). Detail pages, playback warm-up and
// preference changes do not download.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// manualSig is the index-file signature of a viewer-picked track. Release
// signatures are hex or "any", so it cannot collide with one.
const (
	manualSig = "manual"
	uploadSig = "upload"
)

const (
	offerTTL  = time.Hour
	maxOffers = 4096
)

type offerKey struct {
	key    core.RatingKey
	fileID int64
}

// offer is a search result shown to a viewer, kept so a later pick can
// only download a file that search actually returned for that title.
type offer struct {
	cand Candidate
	lang string
	at   time.Time
}

func sidecarStream(index int, lang string, sel selection) core.StreamInfo {
	title := sidecarTitle(lang, sel.Release, sel.ProviderTitle)
	var hearingImpaired *bool
	if sel.SDH {
		hearingImpaired = &sel.SDH
		if !tokens(title)["sdh"] {
			title += " (SDH)"
		}
	}
	return core.StreamInfo{
		Index: index, Type: "subtitle", Codec: "srt", Language: lang, Forced: sel.Forced,
		Title: title, External: true, ExternalURL: URLPrefix + sel.ID, ProviderTitle: sel.ProviderTitle,
		HearingImpaired: hearingImpaired,
	}
}

func sortedLanguages(m map[string]selection) []string {
	out := make([]string, 0, len(m))
	for l := range m {
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

type indexedSelection struct {
	lang, sig string
	sel       selection
}

// parseIndexFileKey parses a filename in <dir>/index of the form
// "<ratingKey>.<lang>.<sig>.json".
func parseIndexFileKey(name string) (core.RatingKey, bool) {
	if !strings.HasSuffix(name, ".json") {
		return 0, false
	}
	dot := strings.IndexByte(name, '.')
	if dot <= 0 {
		return 0, false
	}
	rawKey, err := strconv.ParseInt(name[:dot], 10, 64)
	if err != nil || rawKey <= 0 {
		return 0, false
	}
	parts := strings.Split(name[dot+1:], ".")
	if len(parts) != 3 || parts[2] != "json" || parts[0] == "" {
		return 0, false
	}
	return core.RatingKey(rawKey), true
}

func (s *Service) indexNamesFor(key core.RatingKey) []string {
	if s == nil || s.dir == "" || key == 0 {
		return nil
	}
	dir := filepath.Join(s.dir, "index")
	fi, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			s.indexMu.RLock()
			loaded := s.indexLoaded
			s.indexMu.RUnlock()
			if loaded {
				s.indexMu.Lock()
				s.indexLoaded = false
				s.indexByKey = nil
				s.indexMu.Unlock()
			}
		}
		return nil
	}
	mod, size := fi.ModTime(), fi.Size()
	s.indexMu.RLock()
	if s.indexLoaded && mod.Equal(s.indexDirMod) && size == s.indexDirSize {
		names := s.indexByKey[key]
		if len(names) == 0 {
			s.indexMu.RUnlock()
			return nil
		}
		out := append([]string(nil), names...)
		s.indexMu.RUnlock()
		return out
	}
	s.indexMu.RUnlock()

	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if s.indexLoaded && mod.Equal(s.indexDirMod) && size == s.indexDirSize {
		if names := s.indexByKey[key]; len(names) > 0 {
			return append([]string(nil), names...)
		}
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	byKey := make(map[core.RatingKey][]string)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if k, ok := parseIndexFileKey(e.Name()); ok {
			byKey[k] = append(byKey[k], e.Name())
		}
	}
	s.indexByKey = byKey
	s.indexDirMod = mod
	s.indexDirSize = size
	s.indexLoaded = true
	if names := s.indexByKey[key]; len(names) > 0 {
		return append([]string(nil), names...)
	}
	return nil
}

// HasTitleSelections reports whether any subtitle index entry exists on disk
// for key, in O(1) without scanning the index directory.
func (s *Service) HasTitleSelections(key core.RatingKey) bool {
	return len(s.indexNamesFor(key)) > 0
}

func (s *Service) writeIndexFile(path string, data []byte) error {
	if err := writeFileAtomic(path, data); err != nil {
		return err
	}
	s.noteIndexAdd(filepath.Base(path))
	return nil
}

func (s *Service) removeIndexFile(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	s.noteIndexRemove(filepath.Base(path))
	return nil
}

func (s *Service) noteIndexAdd(name string) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if !s.indexLoaded {
		return
	}
	if k, ok := parseIndexFileKey(name); ok {
		cur := s.indexByKey[k]
		found := false
		for _, existing := range cur {
			if existing == name {
				found = true
				break
			}
		}
		if !found {
			cur = append(cur, name)
			sort.Strings(cur)
			s.indexByKey[k] = cur
		}
	}
	if fi, err := os.Stat(filepath.Join(s.dir, "index")); err == nil {
		s.indexDirMod = fi.ModTime()
		s.indexDirSize = fi.Size()
	}
}

func (s *Service) noteIndexRemove(name string) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if !s.indexLoaded {
		return
	}
	if k, ok := parseIndexFileKey(name); ok {
		cur := s.indexByKey[k]
		for i, existing := range cur {
			if existing == name {
				cur = append(cur[:i], cur[i+1:]...)
				if len(cur) == 0 {
					delete(s.indexByKey, k)
				} else {
					s.indexByKey[k] = cur
				}
				break
			}
		}
	}
	if fi, err := os.Stat(filepath.Join(s.dir, "index")); err == nil {
		s.indexDirMod = fi.ModTime()
		s.indexDirSize = fi.Size()
	}
}

// titleSelections reads every remembered selection of a title whose files
// are still cached: one per language and release signature, plus viewer
// picks (sig manualSig).
func (s *Service) titleSelections(key core.RatingKey) []indexedSelection {
	return s.readTitleSelections(key, false)
}

func (s *Service) readTitleSelections(key core.RatingKey, explicitOnly bool) []indexedSelection {
	if s.dir == "" {
		return nil
	}
	names := s.indexNamesFor(key)
	if len(names) == 0 {
		return nil
	}
	dir := filepath.Join(s.dir, "index")
	prefix := strconv.FormatInt(int64(key), 10) + "."
	var out []indexedSelection
	for _, name := range names {
		parts := strings.Split(strings.TrimPrefix(name, prefix), ".")
		if len(parts) != 3 || parts[2] != "json" || parts[0] == "" {
			continue
		}
		if explicitOnly && parts[1] != manualSig && parts[1] != uploadSig {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || len(b) > 64<<10 {
			continue
		}
		var sel selection
		if json.Unmarshal(b, &sel) != nil || sel.ID == "" || !s.cached(sel.ID, "srt") || !s.cached(sel.ID, "vtt") {
			continue
		}
		if sel.Release == TranslatedSubtitleLabel && !s.generatedSourceCurrent(sel.ID) {
			continue
		}
		if parts[1] != manualSig && parts[1] != uploadSig {
			sel = s.restoreProviderLanguage(sel, parts[0])
		}
		out = append(out, indexedSelection{lang: parts[0], sig: parts[1], sel: sel})
	}
	return out
}

// manualSelections returns a title's viewer-picked tracks by language.
func (s *Service) manualSelections(key core.RatingKey) map[string]selection {
	manual, _ := explicitSelections(s.readTitleSelections(key, true))
	return manual
}

func (s *Service) manualPath(key core.RatingKey, lang string) string {
	return filepath.Join(s.dir, "index", fmt.Sprintf("%d.%s.%s.json", int64(key), lang, manualSig))
}

func (s *Service) uploadPath(key core.RatingKey, lang string) string {
	return filepath.Join(s.dir, "index", fmt.Sprintf("%d.%s.%s.json", int64(key), lang, uploadSig))
}

// CachedSidecars lists, without any network call, the sidecars already on
// disk for a title: viewer-picked tracks, then for each of the viewer's
// preferred languages missing from embedded the most recently fetched
// track (whichever release it was matched to). Streams whose ExternalURL
// is already in embedded are skipped, so it can top up a session's
// enriched MediaInfo too. Nil when the service is disabled.
func (s *Service) CachedSidecars(title *core.Title, user *core.User, embedded []core.StreamInfo, prefs ...Preferences) []core.StreamInfo {
	if s == nil || title == nil || !s.Enabled() {
		return nil
	}
	return s.MergeCachedSidecars(context.Background(), title, user, embedded, nil, firstPrefs(prefs))
}

// SearchOnDemand is the viewer-driven search behind Plex's subtitle
// "Search": ranked candidates from configured providers for one language
// (releaseName, when a session knows it, improves the ranking). Results
// are remembered for an hour so DownloadOnDemand only fetches files
// offered for the title.
func (s *Service) SearchOnDemand(ctx context.Context, title *core.Title, lang, releaseName string) ([]Candidate, error) {
	movieHash, videoSize := s.lookupVideoHash(title, releaseName)
	return s.SearchOnDemandWithHash(ctx, title, lang, releaseName, movieHash, videoSize)
}

// SearchOnDemandLanguages searches the effective language set in one request per
// built-in provider. No preferences means no unfiltered provider request.
func (s *Service) SearchOnDemandLanguages(ctx context.Context, title *core.Title, languages []string, release string) ([]Candidate, error) {
	if len(searchLanguages(strings.Join(languages, ","))) == 0 {
		return nil, nil
	}
	return s.SearchOnDemand(ctx, title, strings.Join(languages, ","), release)
}

// SearchOnDemandLanguagesWithHash accepts facts from an already-open playing
// source; it never opens media or computes a hash itself.
func (s *Service) SearchOnDemandLanguagesWithHash(ctx context.Context, title *core.Title, languages []string, release, hash string, size int64) ([]Candidate, error) {
	langs := strings.Join(searchLanguages(strings.Join(languages, ",")), ",")
	if langs == "" {
		return nil, nil
	}
	return s.SearchOnDemandWithHash(ctx, title, langs, release, hash, size)
}

// SearchOnDemandWithHash is SearchOnDemand when the caller already has a
// movieHash and videoSize from cached ranges.
func (s *Service) SearchOnDemandWithHash(ctx context.Context, title *core.Title, lang, releaseName, movieHash string, videoSize int64) ([]Candidate, error) {
	if title == nil || !s.Enabled() {
		return nil, nil
	}
	lang = strings.Join(searchLanguages(lang), ",")
	if lang == "" {
		return nil, fmt.Errorf("subtitle search needs a language")
	}
	cands, err := s.searchProviders(ctx, title, lang, releaseName, movieHash, videoSize)
	if err != nil {
		return nil, err
	}
	now := s.now()
	s.offersMu.Lock()
	if s.offers == nil || len(s.offers)+len(cands) > maxOffers {
		kept := map[offerKey]offer{}
		for k, o := range s.offers {
			if now.Sub(o.at) < offerTTL && len(kept) < maxOffers/2 {
				kept[k] = o
			}
		}
		s.offers = kept
	}
	for _, c := range cands {
		s.offers[offerKey{title.Key, c.FileID}] = offer{cand: c, lang: c.languageMatch.actual, at: now}
	}
	s.offersMu.Unlock()
	return cands, nil
}

// DownloadOnDemand fetches a file a recent SearchOnDemand offered for the
// title, remembers it as the title's pick for its language (replacing any
// earlier pick) and returns its sidecar stream. core.ErrNotFound means the
// file was not offered for this title (or the offer expired).
func (s *Service) DownloadOnDemand(ctx context.Context, title *core.Title, fileID int64) (core.StreamInfo, error) {
	if title == nil || !s.Enabled() || s.dir == "" {
		return core.StreamInfo{}, core.ErrNotFound
	}
	s.offersMu.Lock()
	o, ok := s.offers[offerKey{title.Key, fileID}]
	s.offersMu.Unlock()
	if !ok || s.now().Sub(o.at) >= offerTTL {
		return core.StreamInfo{}, core.ErrNotFound
	}
	id := cacheID(title, o.lang, fileID)
	ctx, err := s.pickPluginSubtitle(ctx, title, o.cand)
	if err != nil {
		return core.StreamInfo{}, err
	}
	if _, err := s.fetchAndCache(ctx, id, o.cand, title.Key); err != nil {
		return core.StreamInfo{}, err
	}
	release := o.cand.Release
	if release == "" {
		release = o.cand.FileName
	}
	sel := selection{ProviderTitle: o.cand.Provider, ID: id, FileID: fileID, Language: o.lang, Release: release, At: s.now().UTC(), Forced: o.cand.Forced, SDH: o.cand.HearingImp}
	p := s.manualPath(title.Key, o.lang)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return core.StreamInfo{}, err
	}
	b, _ := json.Marshal(sel)
	s.pickMu.Lock()
	err = s.writeIndexFile(p, b)
	s.pickMu.Unlock()
	if err != nil {
		return core.StreamInfo{}, err
	}
	return sidecarStream(0, o.lang, sel), nil
}
