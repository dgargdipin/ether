package vela

import (
	"maps"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type heroBackdropsKey struct{}

// heroSource is an internal sidecar, never a client-supplied or wire row name.
type heroSource struct {
	kind   string
	pinned bool
	// hero is the owner's Hero row style: the row's titles lead the band.
	hero           bool
	previewDefault bool
	previewPolicy  *bool
	backdrops      map[string]object
}

type heroCandidate struct {
	hero                                  object
	personal, pinned, playable, ownerHero bool
}

func heroesFromRows(rows []object, provenance ...map[string]heroSource) []object {
	candidates := []heroCandidate{}
	for _, row := range rows {
		id, _ := row["id"].(string)
		source := heroSource{}
		if len(provenance) > 0 {
			source = provenance[0][id]
		}
		entries, _ := row["items"].([]object)
		for _, entry := range entries {
			candidate, ok := heroFromEntry(row, entry, source)
			if ok {
				candidates = append(candidates, candidate)
			}
		}
	}
	return pickHeroes(candidates)
}

func pickHeroes(candidates []heroCandidate) []object {
	heroes := []object{}
	chosen := map[string]bool{}
	// Series cards and their episodes share one slot in the hero carousel.
	families := map[string]bool{}
	add := func(c heroCandidate) bool {
		title := c.hero["title"].(object)
		id, _ := title["id"].(string)
		family := heroFamily(title)
		if chosen[id] || families[family] {
			return false
		}
		heroes = append(heroes, c.hero)
		chosen[id], families[family] = true, true
		return true
	}
	pick := func(match func(heroCandidate) bool) bool {
		if len(heroes) >= 6 {
			return false
		}
		for _, c := range candidates {
			if match(c) && add(c) {
				return true
			}
		}
		return false
	}
	// Owner Hero rows fill the band first, in the row's own order.
	for more := true; more; {
		more = pick(func(c heroCandidate) bool { return c.ownerHero })
	}
	// Owner placements take precedence, with the candidate's honest reason.
	pick(func(c heroCandidate) bool { return c.pinned })
	if len(heroes) == 0 {
		pick(func(c heroCandidate) bool { return c.personal && c.playable })
	}
	if len(heroes) == 0 {
		pick(func(heroCandidate) bool { return true })
	}
	for _, wanted := range []string{"personal", "trending", "personal", "newRelease", "trending"} {
		if !pick(func(c heroCandidate) bool {
			if wanted == "personal" {
				return c.personal
			}
			return c.hero["reason"] == wanted
		}) {
			pick(func(heroCandidate) bool { return true })
		}
	}
	return heroes
}

func heroBackdropImage(image frontend.Image) bool {
	return image.Kind == frontend.ImageBackdrop && image.Path != "" &&
		(image.Width <= 0 || image.Height <= 0 || image.Width > image.Height)
}

// The backdrop kind is a host assertion about real source art, independent of
// lazy pixel metadata. Reject a known non-landscape image; unknown dimensions
// stay unknown and never trigger an image download on bootstrap.
func heroBackdrop(title object) bool {
	images, _ := title["artwork"].([]object)
	for _, img := range images {
		if img["kind"] != "backdrop" {
			continue
		}
		sizes, _ := img["sizes"].([]object)
		for _, size := range sizes {
			url, _ := size["url"].(string)
			w, h := heroNumber(size["width"]), heroNumber(size["height"])
			if url != "" && (w <= 0 || h <= 0 || w > h) {
				return true
			}
		}
	}
	return false
}

func heroNumber(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	}
	return 0
}

func heroFamily(title object) string {
	if show, _ := title["showId"].(string); show != "" {
		return show
	}
	id, _ := title["id"].(string)
	return id
}

func heroFromEntry(row, entry object, source heroSource) (heroCandidate, bool) {
	title, ok := entry["title"].(object)
	receipt, _ := entry["receiptToken"].(string)
	if !ok || entry["kind"] != "title" || receipt == "" {
		return heroCandidate{}, false
	}
	id, _ := title["id"].(string)
	if backdrop := source.backdrops[id]; backdrop != nil {
		// The carousel gets the selected backdrop without changing shelf art.
		images, _ := title["artwork"].([]object)
		heroImages := make([]object, 0, len(images)+1)
		heroImages = append(heroImages, backdrop)
		for _, image := range images {
			if image["kind"] != backdrop["kind"] || image["id"] != backdrop["id"] {
				heroImages = append(heroImages, image)
			}
		}
		title = maps.Clone(title)
		title["artwork"] = heroImages
	}
	return heroFromTitle(row, title, receipt, source)
}

func heroFromTitle(row, title object, receipt string, source heroSource) (heroCandidate, bool) {
	id, _ := title["id"].(string)
	if id == "" || !heroBackdrop(title) {
		return heroCandidate{}, false
	}
	playable := title["kind"] == "movie" || title["kind"] == "episode"
	reason := ""
	personal := false
	purpose := frontend.RowPurpose("")
	switch p := row["purpose"].(type) {
	case frontend.RowPurpose:
		purpose = p
	case string:
		purpose = frontend.RowPurpose(p)
	}
	watch, _ := title["watch"].(object)
	position := heroNumber(watch["positionSeconds"])
	action := object{"kind": "details", "titleId": id}
	if playable {
		action["kind"] = "play"
	}
	switch {
	case (purpose == frontend.RowContinue || source.kind == "continue-watching") && playable && position > 0:
		reason, personal = "resume", true
		// Home snapshots can outlive watch progress. Let Play resolve the
		// current server position instead of replaying this snapshot's offset.
		action["kind"] = "resume"
	case (purpose == frontend.RowNextUp || source.kind == "up-next") && title["kind"] == "episode":
		reason, personal = "nextEpisode", true
	case purpose == frontend.RowRecentlyAdded || purpose == frontend.RowRecentlyReleased:
		reason = "newRelease"
	default:
		switch source.kind {
		case "trending", "popular", "popular-on-server", "top-10-today", "trending-in-your-taste", "trending-with-fans":
			reason = "trending"
		case "new-this-week":
			reason, personal = "newRelease", true
		case "new-releases", "recently-added", "recentlyAdded":
			reason = "newRelease"
		case "top-10", "because-you-watched", "more-from-person", "hidden-gems", "comfort-rewatches", "something-different", "short-on-time", "finish-the-franchise", "llm", "fans-also-loved", "trakt-recommendations", "taste-cluster", "era-favourites", "world-cinema", "occasion", "acclaimed-unseen", "top-rated-in-genre", "taste-bridge", "more-from-studio", "start-something-new", "airing-for-you", "more-from-network":
			reason, personal = "forYou", true
		}
	}
	label := ""
	if reason == "" && source.hero {
		// The owner chose this row as a hero: it is a featured pick, labelled
		// with the row's own name.
		reason = "featured"
		label, _ = row["name"].(string)
	}
	if reason == "" {
		return heroCandidate{}, false
	}
	hero := object{"title": title, "receiptToken": receipt, "reason": reason, "action": action}
	if label != "" {
		hero["label"] = label
	}
	enabled, _ := row["previewOnFocus"].(bool)
	if source.previewDefault {
		enabled = true
	}
	if source.previewPolicy != nil {
		enabled = source.previewDefault && *source.previewPolicy
	}
	if enabled {
		hero["previewOnFocus"] = true
	}
	return heroCandidate{hero: hero, personal: personal, pinned: source.pinned, playable: playable, ownerHero: source.hero}, true
}

// PreviewHero carries the title and the row that supplied it for the console.
type PreviewHero struct {
	Title    frontend.Title
	RowTitle string
}

// PreviewHeroTitles applies Vela's hero picker to an authorized row snapshot.
// The owner preview needs display titles and source artwork, without receipts.
func PreviewHeroTitles(rows []frontend.Row, states map[frontend.RatingKey]frontend.WatchStatus, images map[frontend.RatingKey][]frontend.Image, filter func([]frontend.RatingKey) []frontend.RatingKey) []PreviewHero {
	var allowed map[frontend.RatingKey]bool
	if filter != nil {
		var keys []frontend.RatingKey
		for key := range images {
			keys = append(keys, key)
		}
		allowed = make(map[frontend.RatingKey]bool)
		for _, key := range filter(keys) {
			allowed[key] = true
		}
	}
	byID := make(map[string]frontend.Title)
	var candidates []heroCandidate
	for _, row := range rows {
		source := heroSource{kind: row.Kind, pinned: row.Layout.Always, hero: row.Layout.Present.Layout == "hero"}
		head := object{"name": row.Title, "purpose": row.Purpose}
		for _, entry := range row.Entries[:min(len(row.Entries), DefaultRowItemLimit)] {
			if entry.Kind != frontend.RowEntryTitle || entry.Title == nil {
				continue
			}
			t := *entry.Title
			if states[t.Key].IsNotInterested || allowed != nil && !allowed[t.Key] {
				continue
			}
			for _, art := range images[t.Key] {
				if !heroBackdropImage(art) {
					continue
				}
				wire := titleWire(t)
				wire["watch"] = watchWire(states[t.Key])
				wire["artwork"] = []object{{"kind": "backdrop", "sizes": []object{{"url": art.Path}}}}
				if candidate, ok := heroFromTitle(head, wire, "", source); ok {
					t.BackdropPath = art.Path
					byID[wire["id"].(string)] = t
					candidate.hero["previewRowTitle"] = row.Title
					candidates = append(candidates, candidate)
				}
				break
			}
		}
	}
	var out []PreviewHero
	for _, hero := range pickHeroes(candidates) {
		out = append(out, PreviewHero{
			Title:    byID[hero["title"].(object)["id"].(string)],
			RowTitle: hero["previewRowTitle"].(string),
		})
	}
	return out
}
