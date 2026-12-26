package plex

import (
	"context"
	"net/url"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// homeLayoutFacts is the renderer's layout report: identity, title, type,
// context and the painted item count. Metadata, keys and programme sidecars
// stay on the wire row. Callers record the report when they paint the row.
func homeLayoutFacts(row model.Hub) (frontend.Hub, frontend.NeutralHomeRow) {
	count := max(row.Size, len(row.Metadata)+len(row.Directory))
	hub := frontend.Hub{ID: row.HubIdentifier, Title: row.Title, Type: frontend.MediaType(row.Type), Context: row.Context, ItemCount: count, PreviewOnFocus: row.PreviewOnFocus, RankedTop10: row.RankedTop10}
	neutral := frontend.NeutralHomeRow{ID: row.HubIdentifier, Title: row.Title, Type: frontend.MediaType(row.Type), Purpose: frontend.HomePurpose(frontend.Hub{ID: row.HubIdentifier, Type: frontend.MediaType(row.Type)}), ItemCount: count, PreviewOnFocus: row.PreviewOnFocus, RankedTop10: row.RankedTop10}
	if len(row.Metadata) > 0 {
		unwatched := len(row.Directory)
		for _, item := range row.Metadata {
			if !plexWatched(item) {
				unwatched++
			}
		}
		neutral.UnwatchedItemCount = &unwatched
	}
	return hub, neutral
}

// paintedLayoutFacts includes playable titles for the Designer’s overlap and
// utility-row rules.
func paintedLayoutFacts(row model.Hub, titles []frontend.Title) (frontend.Hub, frontend.NeutralHomeRow) {
	hub, neutral := homeLayoutFacts(row)
	if len(row.Metadata) == 0 || len(titles) == 0 {
		return hub, neutral
	}
	byKey := make(map[string]frontend.Title, len(titles))
	for _, title := range titles {
		byKey[title.Key.String()] = title
	}
	for _, item := range row.Metadata {
		if title, ok := byKey[item.RatingKey]; ok {
			neutral.Items = append(neutral.Items, title)
		}
	}
	hub.Items = neutral.Items
	return hub, neutral
}

func (s *Server) designerPageActive() bool {
	layout, ok := s.recommender().(frontend.HomeLayoutStampSource)
	return ok && layout.ViewerHomeLayoutStamp() != ""
}

func (s *Server) pageUsesSuggestionSlots(ctx context.Context, pr *Request, section string) bool {
	designer, ok := s.recommender().(frontend.SuggestionSlotPageSource)
	return ok && designer.PageUsesSuggestionSlots(ctx, pr.User, section)
}

// recentlyAddedHomeSkip is what a library page's Recently Added leaves out
// because the viewer's Home already shows it. The page layout applies the
// same rule; removing them first lets the shelf show the next additions.
func (s *Server) recentlyAddedHomeSkip(ctx context.Context, pr *Request, hc frontend.HubContext, section string) map[frontend.RatingKey]bool {
	source, ok := s.recommender().(frontend.RecentlyAddedHomeSkipSource)
	if !ok {
		return nil
	}
	return source.RecentlyAddedHomeSkip(ctx, pr.User, hc, section)
}

func capHubCards(row model.Hub, count int) model.Hub {
	total := len(row.Metadata) + len(row.Directory)
	if total <= count {
		return row
	}
	if row.TotalSize == nil {
		row.TotalSize = row.MembershipSize
	}
	row.Key = shelfURL(row.Key, row.ShelfGeneration)
	if len(row.Metadata) > count {
		detailKey := row.HubKey
		last := 0
		row, _ = keepHubMetadata(row, func(model.Metadata) bool {
			last++
			return last <= count
		})
		if !strings.HasPrefix(detailKey, "/library/metadata/") {
			row.HubKey = detailKey
		} else {
			row.HubKey = pageableHubKey(shelfURL(row.HubKey, row.ShelfGeneration), row.Key)
		}
	}
	directories := count - len(row.Metadata)
	if len(row.Directory) > directories && row.Type == "collection" && row.Key == "" {
		row.Key = collectionCardPageKey(rowHubID(row.HubIdentifier))
		row.HubKey = row.Key
	}
	row.Directory = row.Directory[:directories]
	row.Size = count
	row.More = true
	return row
}

type homeHubSelection struct {
	identifiers   map[string]bool
	onlyTransient bool
}

func selectHomeHubs(q url.Values) homeHubSelection {
	selection := homeHubSelection{onlyTransient: q.Get("onlyTransient") == "1"}
	if ids := q["identifier"]; len(ids) > 0 {
		selection.identifiers = make(map[string]bool)
		for _, value := range ids {
			for _, id := range strings.Split(value, ",") {
				selection.identifiers[id] = true
			}
		}
	}
	return selection
}

func (s homeHubSelection) keep(id string, aliases ...string) bool {
	if s.onlyTransient && !transientHomeHub(id) && !slices.ContainsFunc(aliases, transientHomeHub) {
		return false
	}
	if s.identifiers == nil || homeHubSelected(s.identifiers, id) {
		return true
	}
	return slices.ContainsFunc(aliases, func(alias string) bool {
		return alias != "" && s.identifiers[alias]
	})
}

// Transient Plex rows track additions to the library or playback state.
// Match producer identities so scoped and client-specific projections agree.
func transientHomeHub(id string) bool {
	id = rowHubID(id)
	switch id {
	case "home.continue", "home.ondeck", movedContinueHubID, "continueWatching", "tv.upnext", "catchup.recentlyaired":
		return true
	}
	kind, _, _ := strings.Cut(producerStem(id), ".")
	return kind == "recentlyadded" || kind == "inprogress" || kind == "recentlyviewed"
}

func finalizeHomeHubs(pr *Request, mc *model.MediaContainer, count int, keep func(model.Hub) bool) {
	if keep != nil {
		mc.Hub = slices.DeleteFunc(mc.Hub, func(row model.Hub) bool { return !keep(row) })
	}
	for i, row := range mc.Hub {
		mc.Hub[i] = capHubCards(row, count)
	}
	if pr.HasPage {
		total := len(mc.Hub)
		lo, hi := pr.window(total)
		mc.TotalSize = model.Ptr(total)
		mc.Offset = model.Ptr(lo)
		mc.Hub = mc.Hub[lo:hi]
	}
	mc.Size = len(mc.Hub)
}

// plexSplitContinueTV identifies the official TV apps observed assembling
// Home from the dedicated Continue Watching deck and the promoted directories.
func plexSplitContinueTV(pr *Request) bool {
	if plexAndroidTVProduct(pr.Product) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(pr.Product)) {
	case "plex for amazon firetv", "plex for fire tv":
		return true
	default:
		return false
	}
}

// Android TV and Fire TV use the dedicated deck for Home Continue Watching.
// Filter after layout so the Designer still assigns the other rows normally.
func removePromotedHomeContinue(rows []model.Hub, served map[string]frontend.Hub) []model.Hub {
	delete(served, "home.continue")
	return slices.DeleteFunc(rows, func(row model.Hub) bool {
		return row.HubIdentifier == "home.continue"
	})
}

// splitContinueHomeScope recognizes a TV Home directory request. Library
// requests can name a directory too, but omit the Home projection and pins.
func splitContinueHomeScope(pr *Request, q url.Values) bool {
	if !plexSplitContinueTV(pr) {
		return false
	}
	if q.Has("pinnedContentDirectoryID") {
		return true
	}
	if !q.Has("contentDirectoryID") {
		return false
	}
	fields := strings.Split(q.Get("excludeFields"), ",")
	return metadataOptionOn(q.Get("excludeContinueWatching")) ||
		q.Get("excludeElements") != "" && slices.Contains(fields, "file") && slices.Contains(fields, "tagline")
}

// homeContinueRequest reports whether a Continue Watching request is for Home
// rather than for one library's own page. It is the one rule for what the row
// covers and for leaving it out when Home shows it further down. A pin list
// identifies Home even when the request names a single library, and so does a
// list of directories, which no library page sends. Plex Web calls the route
// only for Home, with its only pin as a single directory.
func homeContinueRequest(pr *Request, q url.Values) bool {
	directory := strings.TrimSpace(q.Get("contentDirectoryID"))
	return directory == "" || q.Has("pinnedContentDirectoryID") || strings.Contains(directory, ",") || singlePinHomeClient(pr)
}

func (s *Server) movedHomeContinue(ctx context.Context, pr *Request) bool {
	if plexSplitContinueTV(pr) || !designerHomeClient(pr) {
		return false
	}
	layout, ok := s.recommender().(frontend.HomeRowPositionReader)
	return ok && layout.HomeRowPinnedPosition(ctx, pr.User, s.hubContext(pr, 0), "home.continue") > 1
}

const (
	movedContinueHubID   = "home.ether.started"
	movedContinueItemURL = "/hubs/items/" + movedContinueHubID
)

// Project the reordered row as an ordinary shelf so the TV app can use
// its position in the Home response. Keep the painted items and watch state.
func projectMovedContinue(row model.Hub) model.Hub {
	row.HubIdentifier = movedContinueHubID
	row.Context = "hub." + movedContinueHubID
	row.Key = movedContinueItemURL
	row.Type = "mixed"
	row.Style = "shelf"
	return row
}

// projectMovedHomeRows changes the wire identity after the Designer has
// placed the original row and before identifier filters run.
func projectMovedHomeRows(rows []model.Hub, served map[string]frontend.Hub) {
	for i, row := range rows {
		if row.HubIdentifier == "home.continue" {
			rows[i] = projectMovedContinue(row)
			if hub, ok := served[row.HubIdentifier]; ok {
				delete(served, row.HubIdentifier)
				served[movedContinueHubID] = hub
			}
			return
		}
	}
}

// A TV can refresh by the previous identifier after the owner moves the row.
func homeHubSelected(selected map[string]bool, id string) bool {
	return selected[id] || id == movedContinueHubID && selected["home.continue"]
}

// homeProgressSpecs selects the two progress rows before the screen batches
// its metadata reads. The rendered identities decide if On Deck is redundant.
func (s *Server) homeProgressSpecs(ctx context.Context, pr *Request, selected map[string]bool, includeContinue bool, count int) []hubSpec {
	if !includeContinue {
		return nil
	}
	cw := s.continueHub(ctx, pr, cwHome, Section{}, count)
	if selected != nil && !selected["home.ondeck"] {
		return []hubSpec{cw}
	}
	spec := cw
	episodes := make([]frontend.Title, 0, len(spec.Items))
	for _, item := range spec.Items {
		if item.Type == frontend.TypeEpisode {
			episodes = append(episodes, item)
		}
	}
	spec.Items = episodes
	spec.TitleMessage = rowtext.Label("On Deck")
	spec.ID, spec.Context, spec.Title, spec.Style, spec.key = "home.ondeck", "hub.home.ondeck", "On Deck", "shelf", "/hubs/home/onDeck"
	spec.included, spec.noPromoted, spec.plain = false, false, false
	return []hubSpec{cw, spec}
}

// placeHomeOnDeck replaces the producer's On Deck with the rendered progress
// row at the same position, unless Continue Watching already shows all its
// items, also among others such as a half watched film.
func (s *Server) placeHomeOnDeck(ctx context.Context, pr *Request, hc frontend.HubContext, hubs []frontend.Hub, selected map[string]bool, specs []hubSpec, painted []model.Hub) ([]frontend.Hub, *model.Hub) {
	stripOnDeck := func() []frontend.Hub {
		out := make([]frontend.Hub, 0, len(hubs))
		for _, h := range hubs {
			if h.ID != "home.ondeck" {
				out = append(out, h)
			}
		}
		return out
	}
	if len(painted) < 2 {
		return stripOnDeck(), nil
	}
	cwRendered, ondeck := painted[0], painted[1]

	keys := make(map[string]bool, len(cwRendered.Metadata))
	for _, item := range cwRendered.Metadata {
		keys[item.RatingKey] = true
	}
	repeated := !slices.ContainsFunc(ondeck.Metadata, func(item model.Metadata) bool { return !keys[item.RatingKey] })
	cwShown := selected == nil || selected["home.continue"]
	if cwShown {
		if layout, ok := s.recommender().(frontend.HomeRowLayoutGate); ok && !layout.HomeRowEnabled(ctx, pr.User, hc, "home.continue") {
			cwShown = false
		}
	}
	if len(ondeck.Metadata) == 0 || (repeated && cwShown) {
		return stripOnDeck(), nil
	}
	out := make([]frontend.Hub, 0, len(hubs)+1)
	replaced := false
	for _, h := range hubs {
		if h.ID == "home.ondeck" {
			if !replaced {
				out = append(out, specs[1].Hub)
				replaced = true
			}
			continue
		}
		out = append(out, h)
	}
	if !replaced {
		out = append(out, specs[1].Hub)
	}
	return out, &ondeck
}

// arrangeHomeRows reorders painted rows from facts captured at paint time.
// A missing provider or a layout error leaves the original rows in place.
// Empty and duplicate rows are dropped by the hubs handlers after this returns.
func (s *Server) arrangeHomeRows(ctx context.Context, pr *Request, hc frontend.HubContext, section string, rows []model.Hub, hubs []frontend.Hub, neutral []frontend.NeutralHomeRow) []model.Hub {
	if len(rows) != len(hubs) || len(rows) != len(neutral) {
		if s.log != nil {
			s.log.Warn("Home layout unavailable", "error", "paint facts diverged")
		}
		return rows
	}
	if _, ok := s.recommender().(frontend.NeutralHomeLayoutSource); !ok {
		if _, layout := s.recommender().(frontend.HomeLayoutSource); !layout {
			return rows
		}
	}
	if source, ok := s.recommender().(frontend.NeutralHomeLayoutSource); ok {
		sit := frontend.HomeSituation{Device: hc.Device, Daypart: hc.Daypart, Weekend: hc.Weekend, Now: hc.Now, LibraryID: hc.SectionID, Product: hc.Product, Platform: hc.Platform, SessionID: hc.SessionID, ClientID: hc.ClientID}
		ordered, err := source.FinalizeNeutralHome(ctx, pr.User, sit, section, neutral)
		if err != nil {
			return rows
		}
		byID := make(map[string]int, len(neutral))
		for i, row := range neutral {
			byID[row.ID] = i
		}
		out := make([]model.Hub, 0, len(ordered))
		for _, row := range ordered {
			if row.Present.Surface != nil {
				// A plugin surface row is drawn from the plugin's document;
				// Plex has no renderer for it.
				continue
			}
			if index, ok := byID[row.ID]; ok {
				painted := rows[index]
				if len(hubs[index].Items) > 0 && len(hubs[index].Items) != len(row.Items) {
					keys := make(map[string]bool, len(row.Items))
					for _, title := range row.Items {
						keys[title.Key.String()] = true
					}
					kept, ok := keepHubMetadata(painted, func(item model.Metadata) bool { return keys[item.RatingKey] })
					if !ok {
						continue
					}
					if painted.TotalSize != nil {
						kept.TotalSize = model.Ptr(max(kept.Size, *painted.TotalSize-len(painted.Metadata)+kept.Size))
					}
					painted = kept
				}
				presented := presentHub(painted, row)
				s.recordPresentedHub(ctx, pr, hc.SectionID, presented)
				out = append(out, presented)
			}
		}
		return out
	}
	indices, err := s.exp().ArrangeHome(ctx, s.recommender(), pr.User, hc, section, hubs, neutral)
	if err != nil {
		if s.log != nil {
			s.log.Warn("Home layout unavailable", "error", err)
		}
		return rows
	}
	out := make([]model.Hub, 0, len(indices))
	for _, i := range indices {
		if i < 0 || i >= len(rows) {
			if s.log != nil {
				s.log.Warn("Home layout unavailable", "error", "index out of range")
			}
			return rows
		}
		out = append(out, rows[i])
	}
	return out
}

// presentHub draws a painted hub the way its page row asks (Present).
// Plex draws Hero as a hero hub, Wide as a shelf with a landscape image
// hint, and Standard, Tiles and Track list as shelves. Numbered paints
// Top 10 rank art and Trailer on focus landscape art. The card follows the
// library. Plex rebuilds items itself, so it applies Hide watched from the
// viewer's state already painted on each item: no lookup.
func presentHub(h model.Hub, row frontend.NeutralHomeRow) model.Hub {
	p := row.Present
	if row.Title != "" {
		h.Title = row.Title
	}
	if p.HideWatched {
		h = hideWatched(h)
	}
	if p.HideEpisodeCount {
		h.HideEpisodeCount = true
		h.Metadata = withoutRowEpisodeCounts(h.Metadata)
		listing := h.Key
		h.Key = shelfPresentationURL(h.Key, episodeCountShelfParam)
		detail, err := url.Parse(h.HubKey)
		if h.HubKey == listing || (err == nil && detail.Query().Has("etherHub")) {
			h.HubKey = shelfPresentationURL(h.HubKey, episodeCountShelfParam)
		}
	}
	h.PreviewOnFocus = p.Trailer
	if h.RankedTop10 && !p.Numbered {
		h.Key = shelfPresentationValue(h.Key, rankedShelfParam, "0")
		h.HubKey = shelfPresentationValue(h.HubKey, rankedShelfParam, "0")
	}
	h.RankedTop10 = p.Numbered
	h.CleanBackdrop = p.CleanBackdrop
	h.Library = int64(p.Library)
	h.ExplicitLibrary = p.ExplicitLibrary
	h.Layout = p.Layout
	// An inherited landscape card can also appear on a native hero row.
	// Keep the hero when the owner hasn't picked a different row layout.
	if p.Card == "landscape" && (h.Layout == frontend.RowStyleStandard || h.Layout == "" && h.Style != "hero") {
		h.Layout = frontend.RowStyleWide
	}
	switch h.Layout {
	case "":
	case frontend.RowStyleHero:
		h.Style = "hero"
	default:
		h.Style = "shelf"
	}
	return h
}

// hideWatched drops the viewer's watched titles. A row with every title
// watched comes back empty, and the Home passes drop it.
func hideWatched(h model.Hub) model.Hub {
	if len(h.Metadata) == 0 {
		return h
	}
	kept, ok := keepHubMetadata(h, func(m model.Metadata) bool { return !plexWatched(m) })
	if !ok {
		kept.Metadata, kept.Size = nil, 0
	}
	return kept
}

// plexWatched reports a painted title the viewer has fully watched: a movie
// or episode with a view, a show or season with every episode viewed.
func plexWatched(m model.Metadata) bool {
	switch m.Type {
	case "show", "season":
		return m.LeafCount != nil && *m.LeafCount > 0 && m.ViewedLeafCount != nil && *m.ViewedLeafCount >= *m.LeafCount
	}
	return m.ViewCount > 0
}

// stableHomeHubs drops rows a client would draw empty, and keeps the first
// copy when the same hub was produced twice (promoted and section builders,
// or a recommender repeating a row the front end already built).
func stableHomeHubs(pr *Request, rows []model.Hub) []model.Hub {
	seen := map[string]bool{}
	out := make([]model.Hub, 0, len(rows))
	for _, h := range rows {
		if len(h.Metadata) == 0 && len(h.Directory) == 0 {
			continue
		}
		if h.HubIdentifier != "" {
			if seen[h.HubIdentifier] {
				continue
			}
			seen[h.HubIdentifier] = true
		}
		if h.Layout == frontend.RowStyleHero && !h.RankedTop10 {
			if painted, ok := paintHeroItems(h); ok {
				h = painted
				if !h.CleanBackdrop && pr != nil && pr.wideCardOverlays {
					h.Metadata = append([]model.Metadata(nil), h.Metadata...)
					heroCardMetadata(h.Metadata)
				}
			} else if len(h.Directory) == 0 || slices.ContainsFunc(h.Directory, func(card model.Directory) bool {
				return card.Art == "" || card.Thumb == ""
			}) {
				h.Style = "shelf"
			}
		}
		wideOK := rankedCoverArt(pr)
		applyWideCollectionArt(pr, &h)
		if !h.RankedTop10 && wideOK && (h.PreviewOnFocus || h.Layout == frontend.RowStyleWide) {
			h.Metadata = append([]model.Metadata(nil), h.Metadata...)
			landscapeMetadata(h.Metadata, h.Layout == frontend.RowStyleWide)
			if h.Layout == frontend.RowStyleWide && !h.CleanBackdrop && pr != nil && pr.wideCardOverlays {
				wideCardMetadata(h.Metadata)
			}
		}
		if h.RankedTop10 {
			h = capHubCards(h, frontend.RankedRowSize)
			h.Metadata = slices.Clone(h.Metadata)
			wide := h.Layout == frontend.RowStyleHero && strings.EqualFold(h.Style, "hero") && rankedHeroArt(pr) ||
				h.Layout == frontend.RowStyleWide && rankedCoverArt(pr)
			if plainRankedArtwork(pr) {
				h.Style = "shelf"
			} else if rankedMetadataOffset(pr, h.Metadata, 0, wide) {
				h.Meta = rankedDisplayImageMeta(pr, h.Metadata, wide)
				markRankedShelf(&h, wide)
			}
			h.Size = len(h.Metadata)
			if !h.More {
				h.TotalSize = model.Ptr(h.Size)
			}
		} else if h.Layout == frontend.RowStyleWide && wideOK {
			h.Meta = wideDisplayImageMeta(pr, h)
			if len(h.Metadata) > 0 {
				markWideShelf(&h)
			}
		}
		out = append(out, h)
	}
	return out
}

// imageURL selects a usable URL of the requested Plex image type.
func imageURL(m model.Metadata, kind string) string {
	for _, img := range m.Image {
		if img.Type == kind && strings.TrimSpace(img.URL) != "" {
			return strings.TrimSpace(img.URL)
		}
	}
	return ""
}

func backdropURL(m model.Metadata) string {
	return firstImageURL(m.Art, imageURL(m, "background"), imageURL(m, "coverArt"), m.GrandparentArt)
}

func heroPosterURL(m model.Metadata) string {
	if m.Type == "episode" {
		// An episode thumb is a still. Plex supplies the show's poster separately.
		return firstImageURL(imageURL(m, "coverPoster"), m.GrandparentThumb, m.ParentThumb)
	}
	return firstImageURL(m.Thumb, imageURL(m, "coverPoster"), m.GrandparentThumb, m.ParentThumb)
}

func firstImageURL(urls ...string) string {
	for _, url := range urls {
		if url = strings.TrimSpace(url); url != "" {
			return url
		}
	}
	return ""
}

func heroReadyItem(m model.Metadata) bool {
	return backdropURL(m) != "" && heroPosterURL(m) != ""
}

// paintHeroItems retains the titles that have a backdrop and a poster and
// fills legacy art fields when artwork is available only through Image.
func paintHeroItems(h model.Hub) (model.Hub, bool) {
	painted, ok := keepHubMetadata(h, heroReadyItem)
	if ok {
		for i := range painted.Metadata {
			m := &painted.Metadata[i]
			poster := heroPosterURL(*m)
			m.Art = backdropURL(*m)
			m.Thumb = firstImageURL(m.Thumb, poster)
			if imageURL(*m, "background") == "" {
				m.Image = setCardImage(m.Image, model.Image{Type: "background", URL: m.Art, Alt: m.Title})
			}
			if imageURL(*m, "coverPoster") == "" {
				m.Image = setCardImage(m.Image, model.Image{Type: "coverPoster", URL: poster, Alt: m.Title})
			}
		}
	}
	return painted, ok
}

// keepHubMetadata keeps the titles keep accepts and rewrites Size and HubKey
// to match. ok is false when nothing was kept; the hub is then unchanged.
func keepHubMetadata(h model.Hub, keep func(model.Metadata) bool) (model.Hub, bool) {
	kept := make([]model.Metadata, 0, len(h.Metadata))
	keys := make([]string, 0, len(h.Metadata))
	for _, m := range h.Metadata {
		if !keep(m) {
			continue
		}
		kept = append(kept, m)
		if m.RatingKey != "" {
			keys = append(keys, m.RatingKey)
		}
	}
	if len(kept) == 0 {
		return h, false
	}
	if len(kept) != len(h.Metadata) {
		if len(keys) > 0 {
			h.HubKey = composeHubKey(h.HubKey, "/library/metadata/"+strings.Join(keys, ","), nil)
		} else {
			h.HubKey = ""
		}
	}
	h.Metadata = kept
	h.Size = len(kept)
	return h, true
}

// scopedHomeStyle keeps the page's explicit look and the native resume row.
func scopedHomeStyle(row model.Hub) model.Hub {
	if row.Layout != "" || !strings.EqualFold(row.Style, "hero") {
		return row
	}
	if row.HubIdentifier != "home.continue" || len(row.Metadata) == 0 || slices.ContainsFunc(row.Metadata, func(item model.Metadata) bool {
		return !heroReadyItem(item)
	}) {
		row.Style = "shelf"
	}
	return row
}

// heroReadyHomeHubs applies Home's default spotlight to rows without an
// owner-selected layout. Explicit looks have already been painted.
func heroReadyHomeHubs(rows []model.Hub) []model.Hub {
	out := make([]model.Hub, 0, len(rows))
	lead := true
	for _, h := range rows {
		if h.Type == "collection" && len(h.Directory) > 0 && h.Layout != frontend.RowStyleHero {
			h.Style = "shelf"
		} else if h.Layout != "" || h.RankedTop10 {
			lead = false
		} else if lead || strings.EqualFold(h.Style, "hero") {
			lead = false
			ready := len(h.Metadata) > 0
			for _, item := range h.Metadata {
				ready = ready && heroReadyItem(item)
			}
			if !ready {
				h.Style = "shelf"
			} else {
				h.Style = "hero"
			}
		}
		out = append(out, h)
	}
	return out
}

// landscapeMetadata paints response copies, retaining native item identities.
func landscapeMetadata(items []model.Metadata, wide bool) {
	for i := range items {
		m := &items[i]
		art := backdropURL(*m)
		if wide && art == "" {
			art = imageURL(*m, "snapshot")
		}
		if art != "" {
			m.Thumb = art
			if wide {
				m.Art = art
			}
			m.Image = setCardImage(m.Image, model.Image{Type: "coverPoster", URL: art, Alt: m.Title})
		}
		if wide && imageURL(*m, "coverArt") == "" {
			if url := firstImageURL(art, m.Thumb, imageURL(*m, "coverPoster")); url != "" {
				m.Image = setCardImage(m.Image, model.Image{Type: "coverArt", URL: url, Alt: m.Title})
			}
		}
	}
}

// setCardImage updates a row-local image without mutating shared artwork.
func setCardImage(images []model.Image, image model.Image) []model.Image {
	for i, current := range images {
		if current.Type == image.Type {
			out := slices.Clone(images)
			out[i] = image
			return out
		}
	}
	return append(slices.Clip(images), image)
}

// applyWideCollectionArt swaps collection card thumbs to landscape art only
// on Plex clients that render typed coverArt wide cards (Apple TV); other Plex
// apps keep the collection's portrait poster.
func applyWideCollectionArt(pr *Request, h *model.Hub) {
	if h.Type == "collection" && h.Layout == frontend.RowStyleWide && rankedCoverArt(pr) {
		h.Directory = slices.Clone(h.Directory)
		for n := range h.Directory {
			if h.Directory[n].Art != "" {
				h.Directory[n].Thumb = h.Directory[n].Art
			}
		}
	}
}

// wideDisplayImageMeta tells clients that render typed coverArt (Apple TV) to
// allocate a landscape card. Other Plex apps draw portrait cards from thumb, so
// Wide rows leave their artwork portrait.
func wideDisplayImageMeta(pr *Request, h model.Hub) *model.Meta {
	if len(h.Metadata) == 0 || !rankedCoverArt(pr) {
		return h.Meta
	}
	meta := model.Meta{}
	if h.Meta != nil {
		meta = *h.Meta
	}
	images := []model.DisplayImage{{Type: h.Type, ImageType: "coverArt"}}
	for _, item := range h.Metadata {
		image := model.DisplayImage{Type: item.Type, Subtype: item.Subtype, ImageType: "coverArt"}
		if item.Type != "" && !slices.Contains(images, image) {
			images = append(images, image)
		}
	}
	for _, image := range meta.DisplayImage {
		if !slices.ContainsFunc(images, func(wide model.DisplayImage) bool {
			return wide.Type == image.Type && wide.Subtype == image.Subtype
		}) {
			images = append(images, image)
		}
	}
	meta.DisplayImage = images
	return &meta
}

// wideShelfParam carries the row's presentation into requests for its
// items, whose metadata container has no Hub or Layout field.
const (
	wideShelfParam          = "etherWide"
	cleanBackdropShelfParam = "etherClean"
	wideCardImageParam      = "wideCard"
)

func (s *Server) wideCardOverlaysAvailable() bool {
	d := s.discovery()
	return d != nil && d.Overlays != nil
}

func appendWideCardParam(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/library/metadata/") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	if q.Has("ranked") || q.Has(wideCardImageParam) {
		return raw
	}
	q.Set(wideCardImageParam, "1")
	u.RawQuery = q.Encode()
	return u.String()
}

// heroCardMetadata appends wideCard=1 to movie and show hero backdrop URLs
// (Art and Image[type="background"]) while leaving portrait poster fields
// (Thumb and Image[type="coverPoster"]) intact.
func heroCardMetadata(items []model.Metadata) {
	for i := range items {
		m := &items[i]
		if m.Type != "movie" && m.Type != "show" {
			continue
		}
		m.Art = appendWideCardParam(m.Art)
		if len(m.Image) > 0 {
			images := slices.Clone(m.Image)
			for j := range images {
				if images[j].Type == "background" {
					images[j].URL = appendWideCardParam(images[j].URL)
				}
			}
			m.Image = images
		}
	}
}

// wideCardMetadata appends wideCard=1 to movie and show landscape artwork URLs
// so Wide cards serve titled landscape art or server-composited backdrop+logo artwork.
func wideCardMetadata(items []model.Metadata) {
	for i := range items {
		m := &items[i]
		if m.Type != "movie" && m.Type != "show" {
			continue
		}
		m.Thumb = appendWideCardParam(m.Thumb)
		m.Art = appendWideCardParam(m.Art)
		if len(m.Image) > 0 {
			images := slices.Clone(m.Image)
			for j := range images {
				switch images[j].Type {
				case "coverPoster", "background", "coverArt":
					images[j].URL = appendWideCardParam(images[j].URL)
				}
			}
			m.Image = images
		}
	}
}

func markWideShelf(h *model.Hub) {
	h.Key = wideShelfURL(h.Key)
	h.HubKey = wideShelfURL(h.HubKey)
	if h.CleanBackdrop && !h.RankedTop10 {
		h.Key = shelfPresentationURL(h.Key, cleanBackdropShelfParam)
		h.HubKey = shelfPresentationURL(h.HubKey, cleanBackdropShelfParam)
	}
}

func wideShelfURL(raw string) string {
	return shelfPresentationURL(raw, wideShelfParam)
}

func shelfPresentationURL(raw, param string) string {
	return shelfPresentationValue(raw, param, "1")
}

func shelfPresentationValue(raw, param, value string) string {
	return composeHubKey(raw, "", url.Values{param: {value}}, param)
}
