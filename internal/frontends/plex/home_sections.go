package plex

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/homefilter"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

func isVideoSection(sec Section) bool {
	return sec.PluginID == "" && (sec.Type == frontend.TypeMovie || sec.Type == frontend.TypeShow)
}

func isPluginKindSection(sec Section) bool {
	return sec.PluginID != ""
}

func isCustomTVSection(sec Section) bool {
	return sec.Type == frontend.TypeShow && isKindSection(sec) && !isPluginKindSection(sec)
}

func parseContentDirectories(raw string) ([]int, bool) {
	var ids []int
	playlists := false
	for _, token := range strings.Split(raw, ",") {
		token = strings.TrimSpace(token)
		if token == "playlists" {
			playlists = true
			continue
		}
		if n, err := strconv.Atoi(token); err == nil && n > 0 {
			ids = append(ids, n)
		}
	}
	return ids, playlists
}

func (s *Server) allowedContentSections(u *frontend.User, ids []int) []Section {
	var out []Section
	seen := map[int]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		if sec, ok := s.sectionByID(id); ok && (isVideoSection(sec) || isKindSection(sec)) && s.canSeeSection(u, id) {
			seen[id] = true
			out = append(out, sec)
		}
	}
	return out
}

func (s *Server) allowedSectionIDs(u *frontend.User, ids []int) []int {
	secs := s.allowedContentSections(u, ids)
	out := make([]int, len(secs))
	for i, sec := range secs {
		out[i] = sec.ID
	}
	return out
}

// firstPinnedSectionID resolves the single library section on Home that owns
// cross-library Continue Watching / On Deck when excludeContinueWatching is
// not set. Unknown, non-video, or unauthorized directory tokens are skipped;
// when pinned names none, the viewer's first accessible video section wins.
func (s *Server) firstPinnedSectionID(u *frontend.User, pinned string) int {
	for _, token := range strings.Split(pinned, ",") {
		id, err := strconv.Atoi(strings.TrimSpace(token))
		if err != nil || id <= 0 {
			continue
		}
		if sec, ok := s.sectionByID(id); ok && isVideoSection(sec) && s.canSeeSection(u, id) {
			return sec.ID
		}
	}
	sections := s.userSections(u)
	for _, sec := range sections {
		if isVideoSection(sec) {
			return sec.ID
		}
	}
	// A viewer with only plugin libraries still needs a Home anchor.
	for _, id := range parseSectionList(pinned) {
		if _, ok := s.sectionByID(id); ok && s.canSeeSection(u, id) {
			return id
		}
	}
	if len(sections) > 0 {
		return sections[0].ID
	}
	return 0
}

// libraryHubID is a row's hub id inside one library's block, <rowID>@<lib>,
// so the blocks of two pinned libraries (and their promoted library pages)
// never emit the same hubIdentifier. Cross-library rows keep their id, PMS's
// own section rows (movie.recentlyadded.<section>, …) keep the identity
// clients know them by, and a page row the engine built for one library
// already carries its @lib.
func libraryHubID(id string, sec Section) string {
	if id == "" || isCrossLibraryHub(id) || pmsBuiltInHub(id) {
		return id
	}
	if strings.Contains(id, "@") {
		return id
	}
	return id + "@" + strconv.FormatInt(int64(sectionLibraryID(sec)), 10)
}

// rowHubID is the producer's row id behind a library block's hub id.
func rowHubID(id string) string {
	base, _, _ := strings.Cut(id, "@")
	return base
}

// candidateHubIDs returns id followed by its producer row id, so
// /hubs/items continuations still resolve after emittedHubs expires or the
// server restarts.
func candidateHubIDs(id string) []string {
	if base := rowHubID(id); base != id {
		return []string{id, base}
	}
	return []string{id}
}

func matchHubID(hID string, candidates []string) bool {
	for _, c := range candidates {
		if hID == c {
			return true
		}
	}
	return false
}

func (s *Server) handleSectionHubs(w http.ResponseWriter, r *http.Request) {
	s.sectionHubs(w, r, false)
}

func (s *Server) handlePromotedSectionHubs(w http.ResponseWriter, r *http.Request) {
	s.sectionHubs(w, r, true)
}

func (s *Server) sectionHubs(w http.ResponseWriter, r *http.Request, promotedOnly bool) {
	sec, ok := s.sectionParam(w, r)
	if !ok {
		return
	}
	perftrace.CataloguePhase(r.Context(), "section_hubs")
	selection := homeHubSelection{onlyTransient: r.URL.Query().Get("onlyTransient") == "1"}
	finalize := func(r *http.Request, mc *model.MediaContainer) {
		finalizeHomeHubs(FromContext(r.Context()), mc, countParam(r, 12), func(row model.Hub) bool {
			return selection.keep(row.HubIdentifier)
		})
	}
	if sec.ID == catchUpSectionID {
		mc := s.catchUpSectionHubs(r, sec, promotedOnly)
		finalize(r, mc)
		s.write(w, r, mc)
		return
	}
	r = r.WithContext(s.exp().NoProviderWait(r.Context()))
	route := "hubs/sections/" + strconv.Itoa(sec.ID)
	if promotedOnly {
		route += "/promoted"
	}
	s.serveHome(w, r, route, func(_ context.Context, r *http.Request) homeBuild {
		b := s.buildSectionHubs(r, sec, promotedOnly)
		finalize(r, b.mc)
		return b
	})
}

type pluginSectionPaint struct {
	scanTruncated bool
	err           error
	pages         []hubRender
	layout        []frontend.NeutralHomeRow
	served        map[string]frontend.Hub
}

func (p pluginSectionPaint) rows(painted []model.Hub) []model.Hub {
	var out []model.Hub
	for i, row := range painted {
		if row.Size > 0 {
			out = append(out, presentHub(row, p.layout[i]))
		}
	}
	return out
}

// preparePluginSectionHubs prepares a plugin library's first rows tab,
// already arranged by that page (order, length, Look), with their own row
// ids, drawn the way each row's Present asks.
func (s *Server) preparePluginSectionHubs(ctx context.Context, pr *Request, sec Section, visibleCount int) pluginSectionPaint {
	markHomePluginRead(ctx)
	exp := s.exp()
	reader, ok := exp.(frontend.PluginLibraryRowsReader)
	if !ok || visibleCount <= 0 {
		return pluginSectionPaint{}
	}
	result, _, err := s.readPluginShelfRows(ctx, pr, sec, reader, nil)
	if err != nil {
		s.log.Warn("plugin section rows", "section", sec.ID, "err", err)
		return pluginSectionPaint{err: err}
	}
	secCopy := sec
	vis := s.sectionVisibility(ctx, sec)
	plan := pluginSectionPaint{scanTruncated: result.ScanTruncated, served: map[string]frontend.Hub{}}
	for _, row := range result.Rows {
		rawItems := pluginShelfTitles(row)
		if len(rawItems) == 0 {
			continue
		}
		items := rawItems
		hasExtra := len(items) > visibleCount
		if hasExtra {
			items = items[:visibleCount]
		}
		plan.layout = append(plan.layout, frontend.NeutralHomeRow{Present: row.Layout.Present})
		plan.pages = append(plan.pages, hubRender{titles: items, paint: func(ctx context.Context) model.Hub {
			byKey := make(map[string]*frontend.Title, len(items))
			for i := range items {
				byKey[items[i].Key.String()] = &items[i]
			}
			md := s.renderTitles(ctx, pr, items, renderOpts{media: true, storedOnly: true, vis: &vis, section: &secCopy})
			if len(md) == 0 {
				return model.Hub{}
			}
			keys := make([]string, 0, len(md))
			for i := range md {
				md[i].Type = kindTypeForBase(string(sec.Type), md[i].Type, byKey[md[i].RatingKey])
				keys = append(keys, md[i].RatingKey)
			}
			hubType := sec.Type
			if hubType == plexBaseArtist && !slices.ContainsFunc(rawItems, func(title frontend.Title) bool {
				return kindTypeForBase(plexBaseArtist, string(title.Type), &title) != plexTypeClip
			}) {
				hubType = plexTypeClip
			}
			fh := frontend.Hub{ID: row.ID, Title: row.Title, TitleMessage: row.TitleMessage, Type: hubType, Items: rawItems, Promoted: true}
			if !row.ScanTruncated {
				s.rememberHub(ctx, pr, hubSpec{Hub: fh}, hubCtx{section: sec.ID})
			}
			total := len(rawItems)
			if hasExtra && total <= len(md) {
				total = len(md) + 1
			}
			mh := model.Hub{
				HubKey:        "/library/metadata/" + strings.Join(keys, ","),
				Key:           hubItemsKey(fh, hubCtx{section: sec.ID}),
				Title:         row.TitleMessage.Render(pr.RowLocale, row.Title),
				Type:          string(hubType),
				HubIdentifier: row.ID,
				Context:       "hub." + string(sec.Type) + "." + pluginRowContext(row.ID),
				Size:          len(md),
				TotalSize:     model.Ptr(total),
				More:          row.ScanTruncated || hasExtra || total > len(md),
				Style:         "shelf",
				Promoted:      model.Ptr(true),
				Metadata:      md,
			}
			if row.ScanTruncated {
				mh.TotalSize = nil
			}
			if mh.More {
				mh.HubKey = pageableHubKey(mh.HubKey, mh.Key)
			}
			plan.served[row.ID] = fh
			return mh
		}})
	}
	return plan
}

// pluginRowContext is the Plex context suffix of a plugin library row
// ("plugin:<view>:shelf:<key>" → "shelf"); the prefix is the library's Plex
// base type, which Plex clients read.
func pluginRowContext(id string) string {
	parts := strings.Split(id, ":")
	if len(parts) < 3 || parts[2] == "" {
		return "recentlyadded"
	}
	return strings.ToLower(parts[2])
}

func (s *Server) buildSectionHubs(r *http.Request, sec Section, promotedOnly bool) homeBuild {
	batch := &shelfBatch{}
	ctx := withStoredPolicy(context.WithValue(r.Context(), shelfBatchKey{}, batch))
	defer func() {
		if ctx.Err() == nil {
			s.enqueueShelves(batch.records)
		}
	}()
	pr := FromContext(ctx)
	visibleCount := countParam(r, 12)
	mc := hubContainer()
	mc.LibrarySectionID = model.Ptr(sec.ID)
	mc.LibrarySectionTitle = sec.Title
	mc.LibrarySectionUUID = sec.UUID
	if isPluginKindSection(sec) {
		plan := s.preparePluginSectionHubs(ctx, pr, sec, visibleCount)
		hubs := plan.rows(s.paintHubPages(ctx, pr, plan.pages))
		if hub := s.sectionMusicVideoHub(ctx, pr, sec, visibleCount); hub.Size > 0 {
			hubs = append(hubs, hub)
		}
		err := plan.err
		if err == nil {
			err = ctx.Err()
		}
		mc.Hub = stableHomeHubs(pr, hubs)
		return homeBuild{mc: mc, served: plan.served, section: sec.ID, err: err, skipCache: plan.scanTruncated}
	}
	if !isVideoSection(sec) {
		return homeBuild{mc: mc, section: sec.ID}
	}
	if scope, ok := s.sectionBrowseScope(ctx, sec, pr.User, frontend.Filter{Type: sec.Type}); ok {
		ctx = frontend.WithLibraryVisibilityScope(ctx, scope)
	}
	secCopy := sec
	hc := hubCtx{section: sec.ID, visible: visibleCount, renderSec: &secCopy}
	pc := s.hubContext(pr, sec.ID)
	sectionName := "library:" + strconv.Itoa(sec.ID)
	suggestionSlots := s.pageUsesSuggestionSlots(ctx, pr, sectionName)
	candidateCount := visibleCount
	if suggestionSlots {
		candidateCount = max(visibleCount, frontend.MaxPageRows)
		hc.visible = candidateCount
	}
	vis := s.sectionVisibility(ctx, sec)
	served := map[string]frontend.Hub{}
	var layoutHubs []frontend.Hub
	var layoutNeutral []frontend.NeutralHomeRow
	var specs []hubSpec

	if !promotedOnly && !metadataOptionOn(r.URL.Query().Get("excludeContinueWatching")) {
		cw := s.continueHub(ctx, pr, cwSection, sec, visibleCount)
		if !isKindSection(sec) {
			// Built-in Movies/TV keep their hide rules (#719); custom video
			// libraries are scoped inside continueHub.
			cw.Hub.Items = s.filterSectionMembers(ctx, sec, cw.Hub.Items)
		}
		specs = append(specs, cw)
	}
	if ra, err := s.recentlyAddedHub(ctx, pr, sec, visibleCount); err == nil {
		specs = append(specs, ra)
	} else {
		s.log.Warn("recently added hub", "section", sec.ID, "err", err)
	}
	var sectionPlaylist *model.Hub
	if !promotedOnly && r.URL.Query().Get("includeLibraryPlaylists") == "1" {
		if h, ok := s.sectionPlaylistsHub(ctx, pr, sec.ID, visibleCount); ok {
			sectionPlaylist = &h
		}
	}
	perftrace.CataloguePhase(ctx, "section_recommendations")
	outcome := homeComplete
	if s.recommender() != nil {
		hubs, err := s.recommendSectionFor(ctx, pr, sec, pc, s.saferFetchCount(pr.User, candidateCount))
		if err != nil {
			s.log.Warn("section hubs", "section", sec.ID, "err", err)
		}
		outcome = homeRecommendationOutcome(hubs, err)
		for _, h := range hubs {
			if view, ok := frontend.SectionView(h, sec.Type); ok {
				if promotedOnly {
					view.Promoted = true
				}
				specs = append(specs, hubSpec{Hub: view})
			}
		}
	}
	// Mixed discovery rows (watchlist, Rediscover) keep only this section's titles.
	for _, hs := range s.discoveryHubsFor(ctx, pr, visibleCount, true, vis) {
		if h, ok := frontend.SectionView(hs.Hub, sec.Type); ok {
			h.Items = s.filterSectionMembers(ctx, sec, h.Items)
			if len(h.Items) == 0 {
				continue
			}
			if promotedOnly {
				h.Promoted = true
			}
			hs.Hub = h
			specs = append(specs, hs)
		}
	}
	perftrace.CataloguePhase(ctx, "render")
	pages := make([]hubRender, 0, len(specs))
	for _, spec := range specs {
		pages = append(pages, s.prepareHub(ctx, pr, spec, hc, vis))
	}
	painted := s.paintHubPages(ctx, pr, pages)
	rows := painted[:0]
	for i, row := range painted {
		// Only rows with cards or directories can claim a library layout slot.
		// Keep the first eligible projection for each hub identifier.
		if len(row.Metadata) == 0 && len(row.Directory) == 0 {
			continue
		}
		if _, duplicate := served[row.HubIdentifier]; duplicate {
			continue
		}
		hub, neutral := homeLayoutFacts(row)
		if suggestionSlots || strings.Contains(row.HubIdentifier, ".inprogress.") || strings.Contains(row.HubIdentifier, ".recentlyadded.") {
			hub, neutral = paintedLayoutFacts(row, pages[i].titles)
		}
		rows = append(rows, row)
		layoutHubs = append(layoutHubs, hub)
		layoutNeutral = append(layoutNeutral, neutral)
		served[row.HubIdentifier] = specs[i].Hub
	}
	if sectionPlaylist != nil {
		at := 0
		for i, h := range rows {
			if strings.Contains(h.HubIdentifier, ".recentlyadded.") {
				at = i + 1
				break
			}
			if isCustomTVSection(sec) && h.HubIdentifier == "tv.inprogress."+sec.IDString() {
				at = i + 1
			}
		}
		hub, neutral := homeLayoutFacts(*sectionPlaylist)
		rows = slices.Insert(rows, at, *sectionPlaylist)
		layoutHubs = slices.Insert(layoutHubs, at, hub)
		layoutNeutral = slices.Insert(layoutNeutral, at, neutral)
	}
	mc.Hub = stableHomeHubs(pr, s.arrangeHomeRows(ctx, pr, pc, sectionName, rows, layoutHubs, layoutNeutral))
	if promotedOnly {
		for i := range mc.Hub {
			oldID := mc.Hub[i].HubIdentifier
			newID := libraryHubID(oldID, sec)
			if newID == oldID {
				continue
			}
			mc.Hub[i].HubIdentifier = newID
			if h, ok := served[oldID]; ok {
				served[newID] = h
				rem := h
				rem.ID = newID
				s.rememberHub(ctx, pr, hubSpec{Hub: rem}, hc)
				s.recordPresentedHub(ctx, pr, sec.ID, mc.Hub[i])
				if strings.HasPrefix(mc.Hub[i].Key, "/hubs/items/") {
					_, query, _ := strings.Cut(mc.Hub[i].Key, "?")
					if shelfToken(query) == "" {
						mc.Hub[i].Key = hubItemsKey(rem, hubCtx{section: sec.ID})
					}
					values, _ := url.ParseQuery(query)
					for _, param := range []string{rankedShelfParam, wideShelfParam, episodeCountShelfParam} {
						if value := values.Get(param); value != "" {
							mc.Hub[i].Key = shelfPresentationValue(mc.Hub[i].Key, param, value)
						}
					}
				}
			}
		}
	}

	s.log.Debug("section hubs rendered", "section", sec.ID, "user", pr.User.ID, "count", visibleCount,
		"candidateRows", len(specs), "eligibleRows", len(rows), "rows", len(mc.Hub))
	return homeBuild{mc: mc, served: served, section: sec.ID, outcome: outcome}
}

const defaultHomeRowBudget = 20

func isCrossLibraryHub(id string) bool {
	switch id {
	case "home.continue", "home.ondeck", "home.playlists", liveHomeHubID:
		return true
	default:
		return false
	}
}

func sectionSubsetParents(secs []Section) map[int]int {
	if len(secs) < 2 {
		return nil
	}
	views := make([]frontend.View, len(secs))
	for i, sec := range secs {
		views[i] = frontend.View{
			ID:        strconv.Itoa(sec.ID),
			LibraryID: sectionLibraryID(sec),
			Name:      sec.Title,
			Type:      sec.Type,
			PluginID:  sec.PluginID,
			KindKey:   sec.KindKey,
			Subset:    sec.Subset,
		}
	}
	raw := frontend.SubsetParents(views)
	if len(raw) == 0 {
		return nil
	}
	out := make(map[int]int, len(raw))
	for childStr, parentStr := range raw {
		c, err1 := strconv.Atoi(childStr)
		p, err2 := strconv.Atoi(parentStr)
		if err1 == nil && err2 == nil {
			out[c] = p
		}
	}
	return out
}

func hubItemKeys(h model.Hub) []string {
	if len(h.Metadata) > 0 {
		keys := make([]string, 0, len(h.Metadata))
		for _, m := range h.Metadata {
			k := m.RatingKey
			if m.GrandparentRatingKey != "" {
				k = m.GrandparentRatingKey
			} else if m.Type == "season" && m.ParentRatingKey != "" {
				k = m.ParentRatingKey
			}
			if k != "" {
				keys = append(keys, k)
			}
		}
		return keys
	}
	if len(h.Directory) > 0 {
		keys := make([]string, 0, len(h.Directory))
		for _, d := range h.Directory {
			k := d.Key
			if k == "" {
				k = d.ID
			}
			if k != "" {
				keys = append(keys, k)
			}
		}
		return keys
	}
	return nil
}

type parentHubIndex struct {
	all   map[string]bool
	byRow map[string]map[string]bool
}

func indexParentHubRows(rows []model.Hub, secID int, maxRows int) parentHubIndex {
	idx := parentHubIndex{
		all:   map[string]bool{},
		byRow: map[string]map[string]bool{},
	}
	counted := 0
	for _, mh := range rows {
		if isCrossLibraryHub(mh.HubIdentifier) {
			continue
		}
		if maxRows > 0 && counted >= maxRows {
			break
		}
		counted++
		stem := rowHubID(mh.HubIdentifier)
		rowSet := idx.byRow[stem]
		if rowSet == nil {
			rowSet = map[string]bool{}
			idx.byRow[stem] = rowSet
		}
		for _, k := range hubItemKeys(mh) {
			idx.all[k] = true
			rowSet[k] = true
		}
	}
	return idx
}

func nonEmptyUniqueHubs(rows []model.Hub) []model.Hub {
	seen := make(map[string]bool, len(rows))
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
		out = append(out, h)
	}
	return out
}

func trimSectionLibraryRows(rows []model.Hub, cap int) []model.Hub {
	out := make([]model.Hub, 0, len(rows))
	used := 0
	for _, mh := range rows {
		if isCrossLibraryHub(mh.HubIdentifier) {
			out = append(out, mh)
			continue
		}
		if used >= cap {
			continue
		}
		out = append(out, mh)
		used++
	}
	return out
}

// inLibraryBlock reports whether a row belongs in sec's block of a scoped
// Home: any combined row (already narrowed to sec's titles), or the row a
// one-row-per-library page row built for sec's library.
func inLibraryBlock(mh model.Hub, sec Section) bool {
	library := int64(sectionLibraryID(sec))
	if mh.Library != 0 {
		return mh.Library == library
	}
	// A generated per-library row already carries its design library before
	// the shared layout fills in the presentation fields.
	if stem, scope, ok := strings.Cut(mh.HubIdentifier, "@"); ok {
		_, id, _ := strings.Cut(stem, ".")
		if frontend.ValidRowID(id) {
			return scope == strconv.FormatInt(library, 10)
		}
	}
	return true
}

// plexWebClient reports Plex Web and the desktop wrappers built on the same
// web-client bundle (Plex for Windows, Mac, Linux, and Plex Desktop).
func plexWebClient(pr *Request) bool {
	if pr == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(pr.Product)) {
	case "plex web", "plex desktop", "plex for windows", "plex for mac", "plex for linux":
		return true
	}
	return false
}

// pinnedHomeClient reports the Plex clients that fetch the pinned Home
// directories one at a time. Other clients may use a single-directory
// promoted request to display that library's own rows.
func pinnedHomeClient(pr *Request) bool {
	if pr == nil {
		return false
	}
	if plexIOSClient(pr) || plexAndroidClient(pr) || plexSplitContinueTV(pr) {
		return true
	}
	product := strings.ToLower(strings.TrimSpace(pr.Product))
	platform := strings.ToLower(strings.TrimSpace(pr.Platform))
	switch product {
	case "plex for apple tv", "plex for fire tv":
		return true
	case "plex":
		return platform == "android" || platform == "tvos"
	}
	return false
}

func designerHomeClient(pr *Request) bool {
	return plexWebClient(pr) || pinnedHomeClient(pr)
}

// buildScopedHomeHubs projects Home rows into Plex's pinned directories.
// Plex Web also uses the unpinned single-library form of /hubs/promoted
// for the library's Recommended tab.
func (s *Server) buildScopedHomeHubs(r *http.Request, promotedOnly bool) homeBuild {
	ctx := withStoredPolicy(r.Context())
	pr := FromContext(ctx)
	q := r.URL.Query()
	count := countParam(r, 12)
	rawDir := strings.TrimSpace(q.Get("contentDirectoryID"))
	dirIDs, wantPlaylists := parseContentDirectories(rawDir)
	allowedSecs := s.allowedContentSections(pr.User, dirIDs)
	composed := s.designerPageActive()
	splitHome := splitContinueHomeScope(pr, q)
	pinIndependentHome := composed && designerHomeClient(pr) &&
		(splitHome || q.Has("pinnedContentDirectoryID") || rawDir == "" && q.Has("contentDirectoryID"))
	if len(allowedSecs) == 0 && !wantPlaylists && !(pinIndependentHome && rawDir == "") {
		mc := hubContainer()
		finalizeHomeHubs(pr, mc, count, nil)
		return homeBuild{mc: mc}
	}
	perDirectory := !strings.Contains(rawDir, ",")
	shelves := promotedOnly && perDirectory && len(allowedSecs) == 1 && isVideoSection(allowedSecs[0]) && !wantPlaylists && s.wantsCollectionShelves(pr)
	rawPinned := strings.TrimSpace(q.Get("pinnedContentDirectoryID"))
	pinned := rawPinned
	if splitHome && !q.Has("pinnedContentDirectoryID") {
		pinned = rawDir
	}
	if shelves && pinned == "" {
		pinned = s.defaultPinnedDirectories(pr.User)
	}
	pinnedIDs, _ := parseContentDirectories(pinned)
	explicitPinnedSecs := s.allowedContentSections(pr.User, pinnedIDs)
	selection := selectHomeHubs(q)
	selected := selection.identifiers
	if promotedOnly && perDirectory && len(allowedSecs) == 1 && !wantPlaylists &&
		!pinIndependentHome && rawPinned == "" && plexWebClient(pr) {
		b := s.buildSectionHubs(r, allowedSecs[0], false)
		finalizeHomeHubs(pr, b.mc, count, func(row model.Hub) bool {
			return selection.keep(row.HubIdentifier, libraryHubID(row.HubIdentifier, allowedSecs[0]))
		})
		return b
	}

	var pinnedLibraries map[int64]bool
	if pinIndependentHome && !shelves {
		// Clients that stack one response per pin receive Home in the first
		// visible pin's response. An empty directory request can carry Home
		// directly, including when the client has no pins.
		if rawDir != "" && !strings.Contains(rawDir, ",") && len(explicitPinnedSecs) > 0 &&
			(len(allowedSecs) == 0 || allowedSecs[0].ID != explicitPinnedSecs[0].ID) {
			mc := hubContainer()
			finalizeHomeHubs(pr, mc, count, nil)
			return homeBuild{mc: mc}
		}
		pinnedLibraries = make(map[int64]bool, len(explicitPinnedSecs))
		for _, sec := range explicitPinnedSecs {
			id := int64(sec.LibraryID)
			if id == 0 {
				id = int64(sec.ID)
			}
			pinnedLibraries[id] = true
		}
		allowedSecs = nil
		for _, sec := range s.userSectionsCtx(ctx, pr.User) {
			if isVideoSection(sec) || isKindSection(sec) {
				allowedSecs = append(allowedSecs, sec)
			}
		}
		dirs := make([]string, 0, len(allowedSecs))
		for _, sec := range allowedSecs {
			dirs = append(dirs, strconv.Itoa(sec.ID))
		}
		rawDir, pinned = strings.Join(dirs, ","), ""
		wantPlaylists = true
	}
	suggestionSlots := s.pageUsesSuggestionSlots(ctx, pr, "home")
	candidateCount := count
	if suggestionSlots {
		candidateCount = max(count, frontend.MaxPageRows)
	}
	var onlySection int
	if composed && perDirectory && pinnedLibraries == nil && len(allowedSecs) == 1 && !wantPlaylists {
		onlySection = allowedSecs[0].ID
		for _, sec := range explicitPinnedSecs {
			if sec.ID == onlySection {
				allowedSecs = explicitPinnedSecs
				break
			}
		}
	}
	firstSec := s.firstPinnedSectionID(pr.User, pinned)
	excludeContinue := metadataOptionOn(q.Get("excludeContinueWatching"))
	promoteContinue := splitHome && composed && !shelves && firstSec != 0 && s.movedHomeContinue(ctx, pr)
	includeContinue := false
	// A hidden progress row still claims its Designer slot, matching /hubs.
	if (!excludeContinue || composed) && firstSec != 0 {
		for _, sec := range allowedSecs {
			if sec.ID == firstSec {
				includeContinue = true
				break
			}
		}
	}
	includeContinue = includeContinue && s.homeContinueEnabled(ctx, pr)
	var parentPool []Section
	if !composed {
		if len(allowedSecs) > 1 {
			parentPool = allowedSecs
		} else if len(allowedSecs) == 1 && len(explicitPinnedSecs) > 1 {
			parentPool = explicitPinnedSecs
		}
	}
	parentOf := sectionSubsetParents(parentPool)

	needDiscovery := false
	for _, sec := range allowedSecs {
		if isVideoSection(sec) {
			needDiscovery = true
			break
		}
	}
	var sharedDisc []frontend.Hub
	if needDiscovery {
		disc, filter, err := s.sharedDiscovery(ctx, pr, s.hubContext(pr, 0), rawDir, pinned, count)
		if filter != nil {
			ctx = homefilter.With(ctx, filter)
		}
		if err != nil {
			s.log.Warn("home discovery hubs", "err", err)
		}
		sharedDisc = disc
	}

	candidateSelection := selected
	if composed {
		candidateSelection = nil
	}
	var live *model.Hub
	if !shelves && (candidateSelection == nil || candidateSelection[liveHomeHubID]) &&
		slices.ContainsFunc(allowedSecs, func(sec Section) bool { return sec.ID == firstSec }) {
		live, _ = s.liveTVHubProjection(r)
	}
	type finishSection func([]model.Hub) ([]model.Hub, map[string]frontend.Hub)
	var pages []hubRender
	outcome := homeComplete
	var pluginErr error
	var pluginScanTruncated bool
	// Layout rules bind to producer IDs. Plex continuations keep the scoped
	// wire IDs, which may add an @library suffix to those producer IDs.
	layoutIDs := map[string]string{}
	layoutTitles := map[string][]frontend.Title{}
	multiSection := len(allowedSecs) > 1 || wantPlaylists
	collectionCards := func(sec Section, pc frontend.HubContext) []frontend.Hub {
		if sec.ID == firstSec && !shelves {
			if source, ok := s.recommender().(collectionCardHubSource); ok {
				return source.CollectionCardHubs(ctx, pr.User, pc, count)
			}
		}
		return nil
	}
	prepareSection := func(sec Section, withContinue bool, sel map[string]bool) finishSection {
		secServed := map[string]frontend.Hub{}
		pc := s.hubContext(pr, sec.ID)
		pc.HomeScoped = true
		progress := s.homeProgressSpecs(ctx, pr, sel, withContinue && sec.ID == firstSec, count)
		if isPluginKindSection(sec) {
			progressStart := len(pages)
			for _, spec := range progress {
				pages = append(pages, s.prepareHub(ctx, pr, spec, hubCtx{}, s.visibilityCtx(ctx)))
			}
			plan := s.preparePluginSectionHubs(ctx, pr, sec, count)
			pluginScanTruncated = pluginScanTruncated || plan.scanTruncated
			if plan.err != nil {
				pluginErr = plan.err
			}
			if composed {
				pc := s.hubContext(pr, sec.ID)
				pc.HomeScoped = true
				recent, err := s.recommendSectionFor(ctx, pr, sec, pc, s.saferFetchCount(pr.User, count))
				if err != nil {
					s.log.Warn("plugin Home hubs", "section", sec.ID, "err", err)
					outcome = homeFailed
				}
				for _, hub := range recent {
					if !strings.HasSuffix(hub.Context, ".recentlyadded") {
						continue
					}
					secCopy := sec
					hub.Type = sec.Type
					if plan.served == nil {
						plan.served = map[string]frontend.Hub{}
					}
					plan.served[hub.ID] = hub
					plan.pages = append(plan.pages, s.prepareHub(ctx, pr, hubSpec{Hub: hub}, hubCtx{visible: count, section: sec.ID, renderSec: &secCopy}, s.sectionVisibility(ctx, sec)))
					plan.layout = append(plan.layout, frontend.NeutralHomeRow{})
				}
			}
			var musicVideos model.Hub
			if !multiSection {
				musicVideos = s.sectionMusicVideoHub(ctx, pr, sec, count)
			}
			start := len(pages)
			pages = append(pages, plan.pages...)
			return func(painted []model.Hub) ([]model.Hub, map[string]frontend.Hub) {
				kindHubs := plan.rows(painted[start : start+len(plan.pages)])
				if musicVideos.Size > 0 {
					kindHubs = append(kindHubs, musicVideos)
				}
				var homeRows []model.Hub
				if len(progress) > 0 {
					homeRows = append(homeRows, painted[progressStart])
					secServed["home.continue"] = progress[0].Hub
					_, ondeck := s.placeHomeOnDeck(ctx, pr, pc, nil, sel, progress, painted[progressStart:start])
					if ondeck != nil {
						homeRows = append(homeRows, *ondeck)
						secServed["home.ondeck"] = progress[1].Hub
					}
				}
				for _, h := range collectionCards(sec, pc) {
					homeRows = append(homeRows, s.renderCollectionCardHub(ctx, pr, h))
				}
				if sec.ID == firstSec && live != nil {
					homeRows = append(homeRows, *live)
				}
				if !composed && len(homeRows) > 0 {
					hubs := make([]frontend.Hub, len(homeRows))
					neutral := make([]frontend.NeutralHomeRow, len(homeRows))
					for i, row := range homeRows {
						hubs[i], neutral[i] = homeLayoutFacts(row)
					}
					homeRows = s.arrangeHomeRows(ctx, pr, pc, "home", homeRows, hubs, neutral)
					homeRows = slices.DeleteFunc(homeRows, func(row model.Hub) bool {
						return sel != nil && !sel[row.HubIdentifier]
					})
				}
				out := homeRows
				for _, mh := range kindHubs {
					if !inLibraryBlock(mh, sec) {
						continue
					}
					id := libraryHubID(mh.HubIdentifier, sec)
					if sel != nil && !sel[mh.HubIdentifier] && !sel[id] {
						continue
					}
					if src, ok := plan.served[mh.HubIdentifier]; ok {
						secServed[id] = src
					}
					layoutIDs[id] = mh.HubIdentifier
					mh.HubIdentifier = id
					if mh.Layout == "" && strings.EqualFold(mh.Style, "hero") {
						mh.Style = "shelf"
					}
					out = append(out, mh)
				}
				return nonEmptyUniqueHubs(out), secServed
			}
		}
		secCopy := sec
		secCtx := s.withSectionVisibilityScope(ctx, sec, pr.User)
		renderHC := hubCtx{visible: candidateCount, renderSec: &secCopy}
		vis := s.sectionVisibility(ctx, sec)
		var specs []hubSpec

		// Designer Home uses shared recommendation candidates. The library's
		// native Recently Added shelf belongs to its Recommended tab.
		if !composed && isVideoSection(sec) {
			if ra, err := s.recentlyAddedHub(secCtx, pr, sec, count); err == nil {
				specs = append(specs, ra)
			}
		}
		if s.recommender() != nil {
			sectionHubs, err := s.recommendSectionFor(secCtx, pr, sec, pc, s.saferFetchCount(pr.User, candidateCount))
			if err != nil {
				s.log.Warn("section home hubs", "section", sec.ID, "err", err)
			}
			outcome = max(outcome, homeRecommendationOutcome(sectionHubs, err))
			for _, h := range sectionHubs {
				view, ok := frontend.SectionView(h, sec.Type)
				if !ok {
					continue
				}
				if promotedOnly {
					view.Promoted = true
				}
				scopedID := libraryHubID(view.ID, sec)
				rem := view
				rem.ID = scopedID
				s.rememberHub(ctx, pr, hubSpec{Hub: rem}, hubCtx{section: sec.ID})
				specs = append(specs, hubSpec{Hub: view, key: hubItemsKey(rem, hubCtx{section: sec.ID})})
			}
		}
		if isVideoSection(sec) {
			for _, dh := range sharedDisc {
				view, ok := frontend.SectionView(dh, sec.Type)
				if !ok {
					continue
				}
				view.Items = s.filterSectionMembers(ctx, sec, view.Items)
				if len(view.Items) == 0 {
					continue
				}
				if promotedOnly {
					view.Promoted = true
				}
				scopedID := libraryHubID(view.ID, sec)
				rem := view
				rem.ID = scopedID
				s.rememberHub(ctx, pr, hubSpec{Hub: rem}, hubCtx{section: sec.ID})
				specs = append(specs, hubSpec{Hub: view, key: hubItemsKey(rem, hubCtx{section: sec.ID})})
			}
		}
		pageStart := len(pages)
		if loader, ok := s.catalog().(frontend.RowFactsLoader); ok {
			var candidates []frontend.Title
			for _, spec := range specs {
				candidates = append(candidates, spec.Items...)
			}
			// Subsequent shelf selection reuses these facts through the
			// request memo while retaining its own membership and ranking.
			loader.LoadRowFacts(ctx, candidates)
		}
		for _, spec := range progress {
			pages = append(pages, s.prepareHub(ctx, pr, spec, hubCtx{}, s.visibilityCtx(ctx)))
		}
		for _, spec := range specs {
			pages = append(pages, s.prepareHub(secCtx, pr, spec, renderHC, vis))
		}
		pageEnd := len(pages)
		return func(rows []model.Hub) ([]model.Hub, map[string]frontend.Hub) {
			var secRows []model.Hub
			var layoutHubs []frontend.Hub
			var layoutNeutral []frontend.NeutralHomeRow
			origByID := map[string]frontend.Hub{}
			appendRow := func(mh model.Hub, src frontend.Hub, record bool) {
				if shelves && !collectionShelfEligible(mh) {
					return
				}
				scoped := libraryHubID(mh.HubIdentifier, sec)
				if sel != nil && !sel[mh.HubIdentifier] && !sel[scoped] {
					return
				}
				secRows = append(secRows, mh)
				if !composed {
					hFact, nFact := homeLayoutFacts(mh)
					layoutHubs = append(layoutHubs, hFact)
					layoutNeutral = append(layoutNeutral, nFact)
				}
				if record {
					origByID[mh.HubIdentifier] = src
				}
			}
			painted := rows[pageStart:pageEnd]
			if len(progress) > 0 {
				appendRow(painted[0], progress[0].Hub, true)
				_, ondeckHub := s.placeHomeOnDeck(ctx, pr, pc, nil, sel, progress, painted[:len(progress)])
				if ondeckHub != nil {
					appendRow(*ondeckHub, frontend.Hub{ID: "home.ondeck", Title: ondeckHub.Title, Type: frontend.TypeEpisode, Promoted: true}, true)
				}
			}
			for i, row := range painted[len(progress):] {
				appendRow(row, specs[i].Hub, true)
				if suggestionSlots && row.HubIdentifier != "" {
					layoutTitles[libraryHubID(row.HubIdentifier, sec)] = pages[pageStart+len(progress)+i].titles
				}
			}
			for _, h := range collectionCards(sec, pc) {
				appendRow(s.renderCollectionCardHub(ctx, pr, h), h, false)
			}
			if sec.ID == firstSec && live != nil {
				appendRow(*live, frontend.Hub{}, false)
			}
			if !composed {
				secRows = s.arrangeHomeRows(ctx, pr, pc, "home", secRows, layoutHubs, layoutNeutral)
			}
			out := make([]model.Hub, 0, len(secRows))
			for _, mh := range secRows {
				if !inLibraryBlock(mh, sec) {
					continue
				}
				oldID := mh.HubIdentifier
				if mh.Type != "collection" || composed && len(mh.Directory) == 0 {
					mh.HubIdentifier = libraryHubID(oldID, sec)
				}
				if !composed {
					s.recordPresentedHub(ctx, pr, sec.ID, mh)
				}
				layoutIDs[mh.HubIdentifier] = oldID
				if mh.Layout == "" && mh.HubIdentifier != "home.continue" && strings.EqualFold(mh.Style, "hero") {
					mh.Style = "shelf"
				}
				if src, ok := origByID[oldID]; ok {
					secServed[mh.HubIdentifier] = src
				}
				out = append(out, mh)
			}
			return nonEmptyUniqueHubs(out), secServed
		}
	}

	homeBudget := defaultHomeRowBudget
	numParents := 0
	for _, sec := range parentPool {
		if parentOf[sec.ID] == 0 {
			numParents++
		}
	}
	parentRefCap := homeBudget
	if len(parentPool) > 1 && numParents > 0 {
		parentRefCap = max(homeBudget/numParents, 1)
	}

	neededParents := map[int]bool{}
	if selected == nil {
		for _, sec := range allowedSecs {
			if pID := parentOf[sec.ID]; pID != 0 {
				neededParents[pID] = true
			}
		}
	}

	// Select each library's pages before painting so pinned libraries share
	// the same metadata reads. Keep parent and subset layout in their usual order.
	finish := make(map[int]finishSection, len(allowedSecs))
	for _, sec := range allowedSecs {
		if selected != nil || parentOf[sec.ID] == 0 {
			finish[sec.ID] = prepareSection(sec, includeContinue, candidateSelection)
		}
	}
	parentFinish := map[int]finishSection{}
	for _, sec := range explicitPinnedSecs {
		if neededParents[sec.ID] && finish[sec.ID] == nil {
			parentFinish[sec.ID] = prepareSection(sec, false, nil)
		}
	}
	for _, sec := range allowedSecs {
		if selected == nil && parentOf[sec.ID] != 0 {
			finish[sec.ID] = prepareSection(sec, includeContinue, candidateSelection)
		}
	}
	painted := s.paintHubPages(ctx, pr, pages)

	served := map[string]frontend.Hub{}
	secBuilt := make(map[int][]model.Hub, len(allowedSecs))
	parentIdx := map[int]parentHubIndex{}

	// Build non-subset sections first so subset sections can compare against their
	// parent library's rows regardless of ordering in contentDirectoryID.
	for _, sec := range allowedSecs {
		if selected == nil && parentOf[sec.ID] != 0 {
			continue
		}
		rows, secServed := finish[sec.ID](painted)
		secBuilt[sec.ID] = rows
		for id, h := range secServed {
			served[id] = h
		}
		if neededParents[sec.ID] {
			parentIdx[sec.ID] = indexParentHubRows(rows, sec.ID, parentRefCap)
		}
	}

	// For per-directory requests naming a subset library whose parent is pinned,
	// build the parent's reference rows from the memoised recommender.
	if selected == nil {
		for pID := range neededParents {
			if _, ok := parentIdx[pID]; ok {
				continue
			}
			for _, pSec := range explicitPinnedSecs {
				if pSec.ID == pID {
					pRows, _ := parentFinish[pID](painted)
					parentIdx[pID] = indexParentHubRows(pRows, pID, parentRefCap)
					break
				}
			}
		}
	}

	// Build subset sections and suppress rows that do not differ meaningfully from
	// their parent library's Home rows.
	for _, sec := range allowedSecs {
		if selected != nil || parentOf[sec.ID] == 0 {
			continue
		}
		rows, secServed := finish[sec.ID](painted)
		if idx, ok := parentIdx[parentOf[sec.ID]]; ok {
			filtered := make([]model.Hub, 0, len(rows))
			for _, mh := range rows {
				if isCrossLibraryHub(mh.HubIdentifier) {
					filtered = append(filtered, mh)
					continue
				}
				stem := rowHubID(mh.HubIdentifier)
				if frontend.SubsetRowDistinct(hubItemKeys(mh), idx.byRow[stem], idx.all) {
					filtered = append(filtered, mh)
				}
			}
			rows = filtered
		}
		secBuilt[sec.ID] = rows
		for _, mh := range rows {
			if src, ok := secServed[mh.HubIdentifier]; ok {
				served[mh.HubIdentifier] = src
			}
		}
	}

	var playlistRows []model.Hub
	if wantPlaylists {
		if plHub, _, ok := s.playlistsHubProjection(ctx, pr, count); ok && (candidateSelection == nil || candidateSelection[plHub.HubIdentifier]) {
			arranged := []model.Hub{plHub}
			if !composed {
				hFact, nFact := homeLayoutFacts(plHub)
				arranged = s.arrangeHomeRows(ctx, pr, s.hubContext(pr, 0), "home", arranged, []frontend.Hub{hFact}, []frontend.NeutralHomeRow{nFact})
			}
			for _, mh := range arranged {
				if mh.Layout == "" && strings.EqualFold(mh.Style, "hero") {
					mh.Style = "shelf"
				}
				playlistRows = append(playlistRows, mh)
			}
			playlistRows = nonEmptyUniqueHubs(playlistRows)
		}
	}

	// Bound automatic shelves on older clients without a composed list
	// and allocate those shelves across their pinned libraries.
	if selected == nil && !composed {
		if len(allowedSecs) > 1 {
			crossCount := len(playlistRows)
			libLengths := make([]int, len(allowedSecs))
			for i, sec := range allowedSecs {
				for _, mh := range secBuilt[sec.ID] {
					if isCrossLibraryHub(mh.HubIdentifier) {
						crossCount++
					} else {
						libLengths[i]++
					}
				}
			}
			caps := frontend.AllocateRowBudget(libLengths, max(homeBudget-crossCount, 0))
			for i, sec := range allowedSecs {
				secBuilt[sec.ID] = trimSectionLibraryRows(secBuilt[sec.ID], caps[i])
			}
		} else if len(allowedSecs) == 1 && len(explicitPinnedSecs) > 1 {
			perDirCap := max(homeBudget/len(explicitPinnedSecs), 1)
			sec := allowedSecs[0]
			secBuilt[sec.ID] = trimSectionLibraryRows(secBuilt[sec.ID], perDirCap)
		}
	}

	var allRows []model.Hub
	rowSections := map[string]Section{}
	for i, sec := range allowedSecs {
		qualify := (len(allowedSecs) > 1 && i > 0) ||
			(len(allowedSecs) == 1 && len(explicitPinnedSecs) > 1 && sec.ID != explicitPinnedSecs[0].ID)
		for _, mh := range secBuilt[sec.ID] {
			if composed {
				rowSections[mh.HubIdentifier] = sec
			} else if qualify && !isCrossLibraryHub(mh.HubIdentifier) {
				mh.Title = frontend.QualifyLibraryRowTitle(mh.Title, sec.Title)
			}
			allRows = append(allRows, mh)
		}
	}
	allRows = append(allRows, playlistRows...)
	if composed {
		allRows = s.arrangeScopedHomeRows(ctx, pr, allRows, layoutIDs, layoutTitles, rowSections, onlySection, excludeContinue, promoteContinue)
		if pinnedLibraries != nil {
			allRows = slices.DeleteFunc(allRows, func(row model.Hub) bool {
				return row.Library != 0 && !pinnedLibraries[row.Library]
			})
		}
		if onlySection == 0 && !shelves {
			allRows = mergeLibraryPieces(allRows, layoutIDs)
		}
		if excludeContinue {
			if !promoteContinue {
				delete(served, "home.continue")
			}
			delete(served, "home.ondeck")
		}
	}

	mc := hubContainer()
	mc.Hub = stableHomeHubs(pr, allRows)
	var renamed map[string]shelfRef
	if shelves {
		secID := allowedSecs[0].ID
		if onlySection != 0 {
			secID = onlySection
		}
		mc.Hub, renamed = collectionShelves(mc.Hub, secID)
		s.rememberShelves(renamed)
		for id, ref := range renamed {
			if h, ok := served[ref.hub]; ok {
				served[id] = h
			}
		}
	}
	if promoteContinue {
		projectMovedHomeRows(mc.Hub, served)
	}
	finalizeHomeHubs(pr, mc, count, func(row model.Hub) bool {
		id := row.HubIdentifier
		producerID := id
		if ref, ok := renamed[id]; ok {
			producerID = ref.hub
		}
		return selection.keep(id, producerID, layoutIDs[producerID])
	})
	buildSec := onlySection
	if len(allowedSecs) == 1 && !wantPlaylists {
		buildSec = allowedSecs[0].ID
	}
	skipCache := pluginErr != nil || pluginScanTruncated
	if multiSection {
		// The plugin read already logged its failure. Serve the other libraries
		// and let the next request rebuild the missing rows.
		pluginErr = nil
	} else if pluginErr == nil && len(allowedSecs) == 1 && isPluginKindSection(allowedSecs[0]) {
		pluginErr = ctx.Err()
	}
	return homeBuild{mc: mc, served: served, section: buildSec, outcome: outcome, err: pluginErr, skipCache: skipCache}
}

// arrangeScopedHomeRows places the available library projections together
// before selecting the requested directory's slice.
func (s *Server) arrangeScopedHomeRows(ctx context.Context, pr *Request, rows []model.Hub, layoutIDs map[string]string, layoutTitles map[string][]frontend.Title, rowSections map[string]Section, onlySection int, excludeContinue, promoteContinue bool) []model.Hub {
	facts := make([]frontend.Hub, 0, len(rows))
	neutral := make([]frontend.NeutralHomeRow, 0, len(rows))
	for _, row := range rows {
		h, n := paintedLayoutFacts(row, layoutTitles[row.HubIdentifier])
		if id := layoutIDs[row.HubIdentifier]; id != "" {
			h.ID = id
			n.ProducerID = id
		}
		facts = append(facts, h)
		neutral = append(neutral, n)
	}
	arranged := s.arrangeHomeRows(ctx, pr, s.hubContext(pr, 0), "home", rows, facts, neutral)
	out := arranged[:0]
	for _, row := range arranged {
		sec := rowSections[row.HubIdentifier]
		if (onlySection != 0 && sec.ID != onlySection) || (sec.ID != 0 && !inLibraryBlock(row, sec)) {
			continue
		}
		if excludeContinue && (row.HubIdentifier == "home.ondeck" || row.HubIdentifier == "home.continue" && !promoteContinue) {
			continue
		}
		if sec.ID != 0 {
			s.recordPresentedHub(ctx, pr, sec.ID, row)
		}
		out = append(out, scopedHomeStyle(row))
	}
	return out
}
