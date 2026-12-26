package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/stremio"
)

// Category searches on source plugins (#792). A stream_source plugin that
// declares ether.contributes.source.search answers GET /ether/search with
// free text, the requested categories it declared and, optionally, a typed
// lookup it declared. Its answer has the stream route's shape: lazy
// releases come back as plugin releases (the plugin lists their files on
// /ether/files/{id} and opens them on /ether/open/{id}), torrents and NZBs
// as ordinary releases. Every other add-on keeps refusing category
// searches.

const sourceSearchRoute = "/ether/search"

// Bound conversion work separately from the number of releases returned.
const maxCategoryStreams = 1000

var _ newznab.CategoryBackend = (*addonBackend)(nil)
var _ newznab.BackgroundCategoryBackend = (*addonBackend)(nil)

// AnswersCategories implements newznab.CategoryBackend.
func (b *addonBackend) AnswersCategories(ctx context.Context, cats []int) (bool, error) {
	_, rec, err := b.record(ctx)
	if err != nil {
		return false, err
	}
	return rec.Enabled && rec.Manifest.SourceSearch().AnswersCategories(cats), nil
}

func (b *addonBackend) AllowsBackgroundCategorySearch(ctx context.Context) bool {
	_, rec, err := b.record(ctx)
	if err != nil || !rec.Enabled {
		return false
	}
	decl := rec.Manifest.SourceSearch()
	return decl != nil && decl.Background
}

// categorySearch asks the plugin's search route once.
func (b *addonBackend) categorySearch(ctx context.Context, mgr *plugins.Manager, rec plugins.Record, req core.SearchRequest, reserve func(context.Context, string) error) ([]core.Release, error) {
	decl := rec.Manifest.SourceSearch()
	requested, err := core.SearchCategories(req.Category)
	if err != nil {
		return nil, err
	}
	cats := decl.MatchCategories(requested)
	if len(cats) == 0 {
		return nil, fmt.Errorf("indexer %q: %w", rec.Name, newznab.ErrCategoryUnsupported)
	}
	if core.UnattendedIndexerSearch(ctx) {
		if !decl.Background {
			return nil, newznab.ErrBackgroundSourcePluginSearch
		}
		if core.IndexerPurpose(ctx) == core.IndexerPurposeOther {
			ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup)
		}
	}
	if err := b.s.spendSearch(ctx, rec, reserve); err != nil {
		return nil, err
	}
	resp, err := mgr.Call(ctx, rec.ID, plugins.Request{Method: http.MethodGet, Path: sourceSearchRoute, Query: sourceSearchQuery(ctx, req, cats, decl), SearchPurpose: hostedSearchPurpose(ctx, rec)})
	if err != nil {
		b.s.noteFailure(rec.ID)
		return nil, err
	}
	if resp.Status < 200 || resp.Status > 299 {
		he := &stremio.HTTPError{Status: resp.Status, RetryAfter: header(resp.Headers, "Retry-After")}
		b.s.noteFailure(rec.ID)
		if he.RateLimited() {
			return nil, &newznab.RateLimitError{RetryAfter: he.RetryAfter, Err: he}
		}
		return nil, he
	}
	var answer stremio.StreamAnswer
	if err := json.Unmarshal(resp.Body, &answer); err != nil {
		b.s.noteFailure(rec.ID)
		return nil, errors.New("the source plugin answered its search with invalid JSON")
	}
	answer.NotePartial(ctx)
	return b.convertCategory(ctx, rec, req, cats[0], answer.Streams), nil
}

// sourceSearchQuery is the search route's query string: query, category
// (the declared ones requested, comma separated), purpose, and the typed
// lookup only when the plugin declared its type.
func sourceSearchQuery(ctx context.Context, req core.SearchRequest, cats []int, decl *plugins.SourceSearchMeta) map[string]string {
	ids := make([]string, len(cats))
	for i, c := range cats {
		ids[i] = strconv.Itoa(c)
	}
	q := map[string]string{"query": strings.TrimSpace(req.Title), "category": strings.Join(ids, ",")}
	if p := core.IndexerPurpose(ctx); p != "" && p != core.IndexerPurposeOther {
		q["purpose"] = p
	}
	if l := req.Lookup; l != nil && decl.AnswersLookup(l.Type) {
		q["lookup"] = l.Type
		for k, v := range l.Fields {
			if v = strings.TrimSpace(v); v != "" {
				q["lookup."+k] = v
			}
		}
	}
	return q
}

// convertCategory turns a search answer into releases in the plugin's
// order: lazy entries and owner-folder file entries become plugin
// releases, torrents and NZBs ordinary ones. Plain HTTP links have no
// release identity a caller could hand back, so they are skipped.
func (b *addonBackend) convertCategory(ctx context.Context, rec plugins.Record, req core.SearchRequest, cat int, streams []stremio.Stream) []core.Release {
	if len(streams) > maxCategoryStreams {
		core.NoteSearchIncomplete(ctx)
		streams = streams[:maxCategoryStreams]
	}
	origin := ""
	if u, err := stremio.NormalizeURL(rec.SourceURL); err == nil {
		origin = stremio.Origin(u)
	}
	out := make(map[int]core.Release, len(streams))
	var ordinary []stremio.Stream
	var ordinaryAt []int
	skipped := 0
	for i := range streams {
		st := streams[i]
		eb := st.PluginMetadata()
		if eb.Lazy {
			id := strings.TrimSpace(eb.ID)
			eb.File = "" // The category route gives lazy entries priority.
			name := directStreamName(st, eb)
			if id != "" && name != "" && len(id) <= maxPluginReleaseIDBytes {
				guid := fmt.Sprintf("plugin:%s:lazy:%s", rec.ID, id)
				out[i] = directAddonRelease(name, max(eb.Size, 0), cat, guid, eb.Languages)
			} else {
				skipped++
			}
			continue
		}
		if strings.TrimSpace(eb.File) != "" {
			if rel, ok := b.pluginCategoryFileRelease(ctx, rec, st, eb, cat); ok {
				out[i] = rel
			} else {
				skipped++
			}
			continue
		}
		if eb.NZB != "" || eb.NZBXML != "" || eb.NZBRef != "" {
			if rel, ok := b.pluginCategoryNZB(ctx, rec.ID, st, eb, cat); ok {
				out[i] = rel
			} else {
				skipped++
			}
			continue
		}
		ordinary = append(ordinary, st)
		ordinaryAt = append(ordinaryAt, i)
	}
	if len(ordinary) > 0 {
		// A free-text query carries no episode identity. Use the movie type
		// for film categories so torrent and NZB keys match title searches.
		query := core.SearchRequest{Title: req.Title, Category: req.Category}
		if req.Type == core.TypeMovie || cat/1000 == 2 {
			query.Type = core.TypeMovie
		}
		conv := stremio.Convert(ordinary, query, stremio.Lookup{}, stremio.ConvertOptions{Origin: origin, Instance: b.instance, DownloadsOnly: true, PluginMetadata: true})
		skipped += conv.SkippedNoHash + conv.SkippedAmbiguous
		for j, rel := range conv.Releases {
			src := conv.Source[j]
			rel.Category = cat
			rel.StreamURL, rel.StreamHeaders, rel.StreamOrigin = "", nil, ""
			out[ordinaryAt[src]] = rel
		}
	}
	if skipped > 0 {
		slog.Default().Debug("source plugin search answers skipped without a usable release", "plugin", rec.ID, "skipped", skipped)
	}
	seen := make(map[string]bool, min(len(out), maxAddonResults))
	rels := make([]core.Release, 0, min(len(out), maxAddonResults))
	for i := range streams {
		rel, ok := out[i]
		if !ok || seen[rel.GUID] {
			continue
		}
		seen[rel.GUID] = true
		rels = append(rels, rel)
		if len(rels) == maxAddonResults {
			break
		}
	}
	return rels
}

// Plugin NZB IDs name one path segment on both hosted and remote runtimes.
var searchNZBID = regexp.MustCompile(`^[A-Za-z0-9_.~-]{1,512}$`)

func (b *addonBackend) pluginCategoryNZB(ctx context.Context, plugin string, st stremio.Stream, eb etherStream, cat int) (core.Release, bool) {
	indexers, ok := b.s.inner.(*newznab.Manager)
	if !ok || len(eb.Password) > newznab.MaxPluginSearchNZBPasswordBytes {
		return core.Release{}, false
	}
	rel := directAddonRelease(directStreamName(st, eb), max(eb.Size, 0), cat, "", eb.Languages)
	if rel.Name == "" {
		return core.Release{}, false
	}
	rel.Protocol = core.ProtocolUsenet
	rel.Password = strings.TrimSpace(eb.Password) != ""
	var err error
	switch {
	case eb.NZB != "" && eb.NZBXML == "" && eb.NZBRef == "":
		if !searchNZBID.MatchString(eb.NZB) || eb.NZB == "." || eb.NZB == ".." {
			return core.Release{}, false
		}
		rel.GUID, err = indexers.RegisterPluginSearchNZB(ctx, plugin, eb.NZB, eb.Password)
	case eb.NZB == "" && (eb.NZBXML == "" || eb.NZBRef == ""):
		rel, err = indexers.StorePluginSearchNZB(ctx, b.instance, rel, eb.NZBXML, eb.NZBRef, eb.Password)
	default:
		return core.Release{}, false
	}
	return rel, err == nil
}

func (b *addonBackend) fetchSearchNZB(ctx context.Context, mgr *plugins.Manager, rec plugins.Record, r core.Release, reserve func(context.Context, string) error) ([]byte, error) {
	indexers, ok := b.s.inner.(*newznab.Manager)
	if !ok || !rec.Enabled || rec.Shadow || rec.Manifest.SourceSearch() == nil {
		return nil, core.ErrSourceUnavailable
	}
	id, password, err := indexers.PluginSearchNZBRoute(ctx, rec.ID, r.GUID)
	if err != nil {
		return nil, err
	}
	if err := reserve(ctx, "grab"); err != nil {
		return nil, err
	}
	if err := b.s.spendGrab(ctx, rec.ID); err != nil {
		return nil, err
	}
	resp, err := mgr.Call(ctx, rec.ID, plugins.Request{Method: http.MethodGet, Path: "/ether/nzb/" + id})
	if err != nil {
		return nil, err
	}
	if resp.Status != http.StatusOK {
		he := &stremio.HTTPError{Status: resp.Status, RetryAfter: header(resp.Headers, "Retry-After")}
		if he.RateLimited() {
			return nil, &newznab.RateLimitError{RetryAfter: he.RetryAfter, Err: he}
		}
		return nil, core.ErrSourceUnavailable
	}
	body := []byte(resp.Body)
	if bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) {
		var download struct {
			URL      string `json:"url"`
			Password string `json:"password"`
		}
		if err := json.Unmarshal(body, &download); err != nil || download.URL == "" ||
			len(download.Password) > newznab.MaxPluginSearchNZBPasswordBytes {
			return nil, core.ErrSourceUnavailable
		}
		if strings.TrimSpace(download.Password) != "" {
			password = download.Password
		}
		return mgr.DownloadSourceNZB(ctx, rec.ID, download.URL, newznab.MaxPluginSearchNZBDownloadBytes, func(body []byte) ([]byte, error) {
			return newznab.PreparePluginSearchNZBDownload(body, password)
		})
	}
	if rec.Manifest.RuntimeKind() == "hosted" {
		// The hosted ABI wraps XML text in a JSON response envelope.
		var xml string
		if err := json.Unmarshal(body, &xml); err != nil {
			return nil, core.ErrSourceUnavailable
		}
		body = []byte(xml)
	}
	return newznab.PreparePluginSearchNZB(body, password)
}

// maxPluginReleaseFileBytes bounds an owner-folder file path a caller can
// hand back, as a manually attached file source is bounded.
const maxPluginReleaseFileBytes = 4096

// pluginCategoryFileRelease is the release of one owner-folder file search
// answer (#1131). The file must pass the same grant and containment checks
// a title lookup's file stream passes, at search time and again when it is
// opened (prepareLocalFile); an ungranted, missing or escaping file is
// skipped, never an error, so ordinary sources stay as the fallback. Its
// GUID matches a title file stream's, so film and episode playback opens
// it through the local-file payload like a Radarr/Sonarr real file, and a
// kind candidate handed back carries an opaque Ether reference to it
// (core.PluginFileRefPrefix), never the path itself.
func (b *addonBackend) pluginCategoryFileRelease(ctx context.Context, rec plugins.Record, st stremio.Stream, eb etherStream, cat int) (core.Release, bool) {
	file := strings.TrimSpace(eb.File)
	if file == "" || len(file) > maxPluginReleaseFileBytes {
		return core.Release{}, false
	}
	resolved, fileSize, err := b.s.addonFileIdentity(ctx, rec, file)
	if err != nil {
		return core.Release{}, false
	}
	size := max(eb.Size, 0)
	if size == 0 {
		size = fileSize
	}
	eb.File = resolved
	name := directStreamName(st, eb)
	if name == "" {
		return core.Release{}, false
	}
	guid := fmt.Sprintf("plugin:%s:file:%s", rec.ID, resolved)
	return directAddonRelease(name, size, cat, guid, eb.Languages), true
}

// maxPluginReleaseIDBytes bounds a lazy id a caller can hand back.
const maxPluginReleaseIDBytes = 512
