package plex

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// pmsExcludableElements are the child elements a PMS leaves out on
// excludeElements=. Every other name (Image, UltraBlurColors, Collection,
// Label, Extras, Related, Field, Chapter…) is ignored, as an unknown name is.
// Part takes its Streams with it and leaves Media@partCount; Media leaves
// mediaCount.
var pmsExcludableElements = map[string]bool{
	"Media": true, "Part": true, "Genre": true, "Country": true, "Guid": true,
	"Rating": true, "Director": true, "Writer": true, "Role": true, "Producer": true,
}

// queryNames is the union of a comma-separated query option's values.
func queryNames(q url.Values, key string) map[string]bool {
	var out map[string]bool
	for _, raw := range q[key] {
		for _, name := range strings.Split(raw, ",") {
			if name = strings.TrimSpace(name); name != "" {
				if out == nil {
					out = map[string]bool{}
				}
				out[name] = true
			}
		}
	}
	return out
}

// responseExclusions are the excludeFields= and (PMS's allow-listed)
// excludeElements= names a library response honours. A PMS applies both to
// every container that carries rows, its own attributes included, except a
// transcode decision. Live TV providers and the playlist and play-queue
// family (encoded with their own long-standing rule) are left alone.
func responseExclusions(r *http.Request, q url.Values, requestedElements map[string]bool) (fields, elements map[string]bool) {
	p := r.URL.Path
	if strings.HasSuffix(p, "/decision") || strings.HasPrefix(p, "/playlists") || strings.HasPrefix(p, "/playQueues") ||
		strings.HasPrefix(p, "/livetv") || strings.HasPrefix(p, "/tv.plex.providers") {
		return nil, nil
	}
	fields = queryNames(q, "excludeFields")
	for name := range requestedElements {
		if pmsExcludableElements[name] {
			if elements == nil {
				elements = map[string]bool{}
			}
			elements[name] = true
		}
	}
	return fields, elements
}

// listMediaSkip lets renderTitles skip building Media a response excludes.
// Tests turn it off to prove the skip answers the same bytes.
var listMediaSkip = true

// excludesListMedia reports a request whose rows will be answered without
// Media, so listing rows need not build it (renderTitles).
func excludesListMedia(r *http.Request) bool {
	q := r.URL.Query()
	_, elements := responseExclusions(r, q, excludedElements(q))
	return elements["Media"]
}

// projectResponseRows applies row-level options before the serializer filters
// fields and elements. Inline OnDeck has its own set of supported exclusions.
func projectResponseRows(mc *model.MediaContainer, omitChapters, excludeMedia, excludePart bool, inlineExclusions map[string]bool) {
	if !omitChapters && !excludeMedia && !excludePart && len(inlineExclusions) == 0 {
		return
	}
	walkResponseRows(mc, func(row *model.Metadata, inline bool) {
		if omitChapters {
			row.Chapter = nil
		}
		inline = inline && len(inlineExclusions) != 0
		fillExcludedCounts(row, excludeMedia || inline && inlineExclusions["Media"], excludePart)
		if inline {
			applyRowExcludedElements(row, inlineExclusions)
			if inlineExclusions["Guid"] {
				row.GuidLead = nil
			}
		}
	})
}

// fillExcludedCounts keeps totals supplied by a compact or expanded row.
func fillExcludedCounts(m *model.Metadata, media, part bool) {
	switch {
	case media:
		if m.MediaCount == nil {
			count := len(m.Media)
			if count == 0 && isPlayable(frontend.MediaType(m.Type)) {
				count = 1 // A playable row whose Media was not built.
			}
			if count > 0 {
				m.MediaCount = model.Ptr(count)
				if m.MediaCountOptimized == nil {
					m.MediaCountOptimized = model.Ptr(0)
				}
			}
		}
	case part:
		for i := range m.Media {
			if m.Media[i].PartCount == nil {
				m.Media[i].PartCount = model.Ptr(len(m.Media[i].Part))
			}
		}
	}
}

func walkResponseRows(mc *model.MediaContainer, visit func(*model.Metadata, bool)) {
	var row func(*model.Metadata, bool)
	rows := func(items []model.Metadata) {
		for i := range items {
			row(&items[i], false)
		}
	}
	hubs := func(items []model.Hub) {
		for i := range items {
			rows(items[i].Metadata)
		}
	}
	row = func(m *model.Metadata, inline bool) {
		visit(m, inline)
		if m.OnDeck != nil {
			row(&m.OnDeck.Metadata, true)
		}
		if m.Children != nil {
			rows(m.Children.Metadata)
		}
		if m.Extras != nil {
			rows(m.Extras.Metadata)
		}
		if m.Related != nil {
			hubs(m.Related.Hub)
		}
	}
	rows(mc.Metadata)
	hubs(mc.Hub)
	for i := range mc.SearchResult {
		if m := mc.SearchResult[i].Metadata; m != nil {
			row(m, false)
		}
	}
}
