package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// parseKeys parses a {key} path parameter that may be a comma list. Lists
// stop at maxExpand keys: every key costs a catalogue lookup (possibly a
// TMDB fetch), and hub keys never list more than a hub's 200 items.
func parseKeys(s string) ([]frontend.RatingKey, error) {
	var out []frontend.RatingKey
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if len(out) == maxExpand {
			break
		}
		k, err := frontend.ParseRatingKey(p)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	if len(out) == 0 {
		return nil, errors.New("no keys")
	}
	return out, nil
}

func keyParam(r *http.Request) (frontend.RatingKey, error) {
	return frontend.ParseRatingKey(chi.URLParam(r, "key"))
}

// itemContainer is the container for a single-section item response.
func (s *Server) itemContainer(t frontend.MediaType) *model.MediaContainer {
	mc := libraryContainer()
	if sec, ok := s.sectionFor(t); ok {
		mc.LibrarySectionID = model.Ptr(sec.ID)
		mc.LibrarySectionTitle = sec.Title
		mc.LibrarySectionUUID = sec.UUID
	}
	return mc
}

// titleVisible reports whether the user may see the title's section.
func (s *Server) titleVisible(ctx context.Context, u *frontend.User, t *frontend.Title) bool {
	return s.visibilityCtx(ctx).TitleAllowedContext(ctx, u, t) && s.plexMetaRatingAllowed(ctx, u, t)
}

// metadataKeys parses a detail key. Numeric rating keys stay as they are.
// A plex:// guid (More Ways to Watch keeps the discover identity and asks
// this server for it) resolves through the local mapping, falling back to a
// bounded live verification for a single movie/show identity when the local
// row is cold or withheld pending rule-2 verification (#654). A variant part
// id resolves to the title that owns that part, so a re-read of the part the
// client just selected still shows the subtitle.
func (s *Server) metadataKeys(ctx, lookupParent context.Context, raw string) ([]frontend.RatingKey, error) {
	raw = strings.TrimSpace(raw)
	if decoded, err := url.PathUnescape(raw); err == nil && decoded != "" {
		raw = decoded
	}
	if strings.Contains(raw, "://") {
		guidSrc := s.libraryGUIDs()
		if guidSrc == nil {
			return nil, errors.New("no keys")
		}
		// A list of plex.tv identities (Infuse resolves its Watchlist row
		// this way) names the library titles that have one; the others
		// are skipped, as unknown keys in a key list are.
		guids := strings.Split(raw, ",")
		var keys []frontend.RatingKey
		var unknown []string
		for _, guid := range guids {
			guid = strings.TrimSpace(guid)
			k, err := guidSrc.ExactKey(ctx, guid)
			if err != nil {
				if len(guids) == 1 {
					if errors.Is(err, frontend.ErrNotFound) {
						lookupCtx, cancel := context.WithTimeout(lookupParent, 5*time.Second)
						k, err = s.resolveGUID(lookupCtx, guid)
						cancel()
						if err == nil {
							return []frontend.RatingKey{k}, nil
						}
					}
					return nil, err
				}
				if errors.Is(err, frontend.ErrNotFound) {
					unknown = append(unknown, guid)
				}
				continue
			}
			keys = append(keys, k)
		}
		s.resolveGUIDsLater(unknown)
		if len(keys) == 0 {
			return nil, frontend.ErrNotFound
		}
		return keys, nil
	}
	keys, err := parseKeys(raw)
	if err != nil {
		return nil, err
	}
	for i, k := range keys {
		if mapped, rel, ok := s.partTitle(int64(k)); ok && rel != "" {
			keys[i] = mapped
		}
	}
	return keys, nil
}

// pendingDetailContainer is only used before any catalogue snapshot is
// available. A client must retry instead of caching it as the season list.
func pendingDetailContainer(w http.ResponseWriter) *model.MediaContainer {
	w.Header().Set("Cache-Control", "no-store")
	mc := libraryContainer()
	mc.Nocache = model.Ptr(true)
	return mc
}

// handleMetadataGUIDPath handles canonical Plex GUIDs whose slashes keep
// them off the numeric metadata routes.
func (s *Server) handleMetadataGUIDPath(w http.ResponseWriter, r *http.Request) {
	rctx := chi.RouteContext(r.Context())
	if rctx == nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	raw := strings.TrimPrefix(r.URL.Path, "/library/metadata/")
	if guid, ok := strings.CutSuffix(raw, "/children"); ok {
		rctx.URLParams.Add("key", guid)
		s.handleChildren(w, r)
		return
	}
	rctx.URLParams.Add("key", raw)
	s.handleMetadata(w, r)
}

func (s *Server) childrenKey(r *http.Request) (frontend.RatingKey, error) {
	raw := chi.URLParam(r, "key")
	if !strings.Contains(raw, "://") && !strings.Contains(raw, "%") {
		return keyParam(r)
	}
	keys, err := s.metadataKeys(r.Context(), r.Context(), raw)
	if err != nil {
		return 0, err
	}
	if len(keys) != 1 {
		return 0, frontend.ErrNotFound
	}
	return keys[0], nil
}

func (s *Server) handleMetadata(w http.ResponseWriter, r *http.Request) {
	if id := chi.URLParam(r, "key"); frontend.IsCatchUpID(id) {
		s.catchUpDetail(w, r, id)
		return
	}
	// Serve stored catalogue details while bounded enrichment fills the mirror.
	reqCtx := r.Context()
	ctx := s.exp().NoProviderWait(reqCtx)
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	r = r.WithContext(ctx)
	pr := FromContext(ctx)
	q := r.URL.Query()
	if pr.HasPage && q.Get("etherHub") != "" {
		s.handleHubItems(w, r)
		return
	}
	startDetailPageWait(pr)
	// Validate before any catalogue lookup or playback warm-up: these flags
	// have a boolean integer grammar even when their work is asynchronous.
	for _, name := range []string{"checkFiles", "skipRefresh", "asyncCheckFiles", "checkFileAvailability", "asyncAugmentMetadata", "asyncRefreshLocalMediaAgent", "asyncRefreshAnalysis"} {
		if values, present := q[name]; present {
			n, err := strconv.Atoi(values[0])
			if err != nil || (n != 0 && n != 1) {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
		}
	}
	keys, err := s.metadataKeys(ctx, reqCtx, chi.URLParam(r, "key"))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, frontend.ErrNotAvailable) {
			s.writeErr(w, r, err)
		} else {
			writeHTTPError(w, http.StatusNotFound)
		}
		return
	}
	if len(keys) > 1 {
		mc, ok := s.handleMetadataBatch(ctx, r, pr, q, keys)
		if !ok {
			s.writeErr(w, r, ctx.Err())
			return
		}
		if mc == nil {
			mc = libraryContainer()
		}
		wide := q.Get(wideShelfParam) == "1"
		ranked := q.Get(rankedShelfParam) == "1" && !plainRankedArtwork(pr) &&
			rankedMetadataOffset(pr, mc.Metadata, 0, wide)
		if pr.HasPage && q.Get(metadataPageParam) == "1" {
			// This is the listing key emitted for a merged Home row.
			// Its separate hubKey still refreshes the whole visible batch.
			total := len(mc.Metadata)
			lo, hi := pr.window(total)
			mc.Metadata = mc.Metadata[lo:hi]
			mc.SetPage(lo, total)
		}
		s.projectFileAvailability(r, mc)
		mc.Size = len(mc.Metadata)
		if ranked && len(mc.Metadata) != 0 {
			mc.Meta = rankedDisplayImageMeta(pr, mc.Metadata, wide)
		}
		s.write(w, r, mc)
		return
	}
	var mc *model.MediaContainer
	for _, k := range keys {
		var md model.Metadata
		switch k.Kind() {
		case frontend.KindCollection, frontend.KindSmart:
			if _, _, ok := k.PluginArtist(); ok {
				t, artist, err := s.spokenArtistDetail(ctx, pr, k)
				if err != nil {
					s.writeErr(w, r, err)
					return
				}
				md = artist
				if mc == nil {
					mc = s.titleContainer(ctx, t)
				}
				break
			}
			c, err := s.collection(ctx, pr.User, k)
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			md = s.collectionMetadata(c, ctx)
			if mc == nil {
				mc = s.itemContainer(c.Type)
			}
		case frontend.KindPlaylist:
			pl, err := s.playlist(ctx, pr.User, k)
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			md = s.playlistListingMetadata(ctx, pl)
			if pl.SmartURI != "" {
				md.Content = "library://x/directory/" + url.QueryEscape(pl.SmartURI)
			}
			if mc == nil {
				mc = libraryContainer()
			}
		case frontend.KindExtra:
			emd, ok := s.extraMetadataByKey(ctx, pr, k)
			if !ok {
				writeHTTPError(w, http.StatusNotFound)
				return
			}
			md = emd
			if mc == nil {
				mc = libraryContainer()
			}
		default:
			ctx = frontend.WithColdDetail(ctx, k)
			t, err := s.metadataTitle(ctx, pr, k)
			// A plugin item is authorized by the Experience lookup itself; the
			// built-in visibility policy maps a projected type onto a built-in
			// section and would wrongly hide a music/photo item.
			var watchlistFuture *frontend.Title
			if err == nil && !s.isExpKindKey(k) && !s.visibleTitle(ctx, pr.User, t) {
				err = frontend.ErrNotFound
				if s.admittedTitle(t) && s.watchlistAllowedTitle(ctx, pr, t) {
					ctx = withShelfMembers(ctx, []frontend.Title{*t})
					err = nil
				} else if s.futurePlaybackTitle(t) && s.watchlistAllowedTitle(ctx, pr, t) {
					watchlistFuture = t
				}
			}
			// Policy/storage reads can fail closed on cancellation. Do not turn
			// that interrupted lookup into a claim that the title disappeared.
			if ctx.Err() != nil {
				s.writeErr(w, r, ctx.Err())
				return
			}
			if errors.Is(err, frontend.ErrDetailPending) {
				mc = pendingDetailContainer(w)
				continue
			}

			if err != nil && q.Get("collection") == "" {
				if waiting := s.gatedEpisode(ctx, pr, t); waiting != nil {
					if variants := s.svc().variants; variants != nil && pr.User != nil && s.detailSearchAllowed(pr) && !s.detailBurst(pr, k) {
						variants.RefillSearchCache(waiting)
					}
					md = s.scheduledMetadata(ctx, pr, waiting)
					if mc == nil {
						mc = s.titleContainer(ctx, waiting)
					}
					mc.Metadata = append(mc.Metadata, md)
					continue
				}
				if future, e := s.scheduledEpisode(ctx, pr, k); e == nil {
					md = s.scheduledMetadata(ctx, pr, future)
					mc = s.titleContainer(ctx, future)
					mc.Metadata = append(mc.Metadata, md)
					continue
				}
			}
			if err != nil {
				if t, ck, e := s.lookupPlaceholder(ctx, pr, k, q.Get("collection")); e == nil {
					md = s.placeholderMetadata(ctx, pr, t, ck)
					mc = s.titleContainer(ctx, t)
					mc.Metadata = append(mc.Metadata, md)
					continue
				}
			}
			if errors.Is(err, frontend.ErrNotFound) && watchlistFuture == nil && q.Get("collection") == "" {
				watchlistFuture = s.watchlistFutureTitle(ctx, pr, k)
			}
			if err != nil && watchlistFuture != nil && q.Get("collection") == "" {
				md = s.watchlistPlaceholderMetadata(ctx, pr, watchlistFuture)
				mc = s.titleContainer(ctx, watchlistFuture)
				mc.Metadata = append(mc.Metadata, md)
				continue
			}
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			var warmDetail bool
			if isPlayable(t.Type) {
				s.recentClients.recordTitle(r, pr, t.Key, s.now())
				// Android TV and smart-TV HTML apps build their subtitle picker
				// from this refresh after a manual pick. Join only an already
				// pending download for this exact Part and client session;
				// browsing never starts one.
				if pr.User != nil && (plexMobileOrTVBedrockClient(pr) || plexSmartTVClient(pr)) {
					partID := s.playIDs.selectedPart(s.playIdentityFor(pr, t.Key))
					s.subtitlePicks.waitForPart(ctx, subtitlePickKey{
						user: pr.User.ID, key: t.Key, client: pr.ClientID, session: pr.SessionID, part: partID,
					})
				}
				// Plezy reuses this row at Play and trusts only its
				// selected subtitle: arm (or answer) its play-time
				// re-ask so first play sees probed tracks (#618). Run
				// before RefillSearchCache and scheduleDetailWarm so a
				// play re-ask starts or promotes the foreground flight
				// directly instead of spawning a competing speculative
				// search or warm-up; browsing fetches return
				// immediately and still run both below.
				s.plezyFirstPlay(ctx, reqCtx, pr, t, q, r.URL.RawQuery)
				if reqCtx.Err() != nil {
					return
				}
				playProbed := s.playIntentFirstPlay(ctx, reqCtx, pr, t, q)
				if reqCtx.Err() != nil {
					return
				}
				// Version discovery belongs to the open detail page, not to
				// admission of the independent playback warm-up. Start it first
				// so a warm-up that needs a search can join the same work.
				// Plugin items resolve through their plugin rather than the
				// built-in catalogue search cache or detail prewarmer.
				variants := s.svc().variants
				policy, _ := variants.(frontend.VersionDiscoveryPolicy)
				pr.versionDiscoveryOnPlay = policy != nil && policy.VersionDiscoveryOnPlay(ctx, pr.User, t)
				if !playProbed && !s.isExpKindKey(t.Key) && !pr.versionDiscoveryOnPlay {
					if pr.User != nil && s.detailSearchAllowed(pr) && !s.detailBurst(pr, t.Key) && variants != nil {
						// Repeated metadata fetches while the same page is being
						// watched must not retry a failed search on every fetch.
						watchKey := fmt.Sprintf("%d|%s|%d", pr.User.ID, pr.ClientID, t.Key)
						s.variantWatch.mu.Lock()
						watching := s.variantWatch.pending[watchKey]
						s.variantWatch.mu.Unlock()
						if !watching {
							pr.detailRefillRequested = true
							pr.detailRefill = variants.RefillSearchCache(t)
						}
					}
					warmDetail = true
				}
			}
			// Live session intent (#32): a single-item detail open.
			s.recordDetailIntent(ctx, pr, t)
			s.revealDetail(pr, t)
			// renderTitles uses verified cached GUIDs and queues missing identities.
			// Remote identity enrichment must not hold detail or Play requests.
			pr.versionItemKey = t.Key
			if metadataOptionOn(q.Get("checkFiles")) || metadataOptionOn(q.Get("asyncCheckFiles")) || metadataOptionOn(q.Get("checkFileAvailability")) {
				pr.versionFlowKey = t.Key
			}
			md = s.detail(ctx, pr, t, metadataOptionOn(q.Get("includeChildren")), metadataOptionOn(q.Get("includeOnDeck")), metadataOptionOn(q.Get("includeRelated")), metadataOptionOn(q.Get("includeExtras")), q.Get("extraTypes"))
			s.projectMetadataLocks(ctx, pr, t.Key, &md)
			if warmDetail && !pr.detailTracksKnown {
				s.scheduleSingleDetailWarm(ctx, pr, t)
			}
			if url := s.themeURL(*t, true); url != "" {
				switch t.Type {
				case frontend.TypeShow:
					md.Theme = url
				case frontend.TypeSeason:
					md.ParentTheme = url
				case frontend.TypeEpisode:
					md.GrandparentTheme = url
				}
			}
			if q.Get("includePreferences") == "1" {
				md.Preferences = s.itemTrackPreferences(ctx, pr, t)
			}
			applyRelatedCountCap(&md, q)
			if mc == nil {
				mc = s.titleContainer(ctx, t)
			}
		}
		mc.Metadata = append(mc.Metadata, md)
	}
	if mc == nil {
		mc = libraryContainer()
	}
	s.projectFileAvailability(r, mc)
	mc.Size = len(mc.Metadata)
	wide := q.Get(wideShelfParam) == "1"
	if q.Get(rankedShelfParam) == "1" && !plainRankedArtwork(pr) && rankedMetadataOffset(pr, mc.Metadata, 0, wide) {
		mc.Meta = rankedDisplayImageMeta(pr, mc.Metadata, wide)
	}
	s.write(w, r, mc)
}

func metadataOptionOn(raw string) bool {
	n, err := strconv.Atoi(raw)
	return err == nil && n == 1
}

func applyRelatedCountCap(md *model.Metadata, q url.Values) {
	raw, present := q["includeRelatedCount"]
	if !present || md.Related == nil {
		return
	}
	count, err := strconv.Atoi(raw[0])
	if err != nil || count < 0 {
		return
	}
	for i := range md.Related.Hub {
		h := &md.Related.Hub[i]
		if len(h.Metadata) > count {
			h.Metadata, h.More = h.Metadata[:count], true
		}
		if len(h.Directory) > count {
			h.Directory, h.More = h.Directory[:count], true
		}
		h.Size = len(h.Metadata) + len(h.Directory)
	}
}

// handleMetadataBatch serves multi-key /library/metadata/k1,k2,... requests
// (such as HubKey expansions) with batched catalogue hydration, watch-state,
// series visibility, GUID, artwork, and episode leaf-count queries instead of
// N single-item detail round-trips. It returns ok=false only if ctx cancelled.
func (s *Server) handleMetadataBatch(ctx context.Context, r *http.Request, pr *Request, q url.Values, keys []frontend.RatingKey) (*model.MediaContainer, bool) {
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	var preload []frontend.RatingKey
	seenPreload := make(map[frontend.RatingKey]bool, len(keys)*2)
	addPreload := func(k frontend.RatingKey) {
		if k != 0 && !s.isExpKindKey(k) && !seenPreload[k] {
			seenPreload[k] = true
			preload = append(preload, k)
		}
	}
	for _, k := range keys {
		switch k.Kind() {
		case frontend.KindCollection, frontend.KindSmart, frontend.KindPlaylist, frontend.KindExtra:
		default:
			addPreload(k)
			if parent := k.Parent(); parent != 0 {
				if k.Kind() == frontend.KindEpisode {
					parent = parent.Parent()
				}
				addPreload(parent)
			}
		}
	}
	if pre, ok := s.catalog().(frontend.StoredTitlePreloader); ok && len(preload) > 1 {
		pre.PreloadStored(ctx, preload)
	}

	type batchSlot struct {
		isTitle bool
		title   *frontend.Title
		plugin  bool
		md      model.Metadata
	}
	slots := make([]batchSlot, 0, len(keys))
	var checkSeries []frontend.Title
	var mc *model.MediaContainer
	ensureContainer := func(kind frontend.MediaType, plain bool) {
		if mc != nil {
			return
		}
		if plain {
			mc = libraryContainer()
		} else {
			mc = s.itemContainer(kind)
		}
	}

	for _, k := range keys {
		switch k.Kind() {
		case frontend.KindCollection, frontend.KindSmart:
			if _, _, ok := k.PluginArtist(); ok {
				t, md, err := s.spokenArtistDetail(ctx, pr, k)
				if err == nil {
					if mc == nil {
						mc = s.titleContainer(ctx, t)
					}
					slots = append(slots, batchSlot{md: md})
				}
				continue
			}
			c, err := s.collection(ctx, pr.User, k)
			if err != nil {
				continue
			}
			ensureContainer(c.Type, false)
			slots = append(slots, batchSlot{md: s.collectionMetadata(c, ctx)})
		case frontend.KindPlaylist:
			pl, err := s.playlist(ctx, pr.User, k)
			if err != nil {
				continue
			}
			md := s.playlistListingMetadata(ctx, pl)
			if pl.SmartURI != "" {
				md.Content = "library://x/directory/" + url.QueryEscape(pl.SmartURI)
			}
			ensureContainer("", true)
			slots = append(slots, batchSlot{md: md})
		case frontend.KindExtra:
			emd, ok := s.extraMetadataByKey(ctx, pr, k)
			if !ok {
				continue
			}
			ensureContainer("", true)
			slots = append(slots, batchSlot{md: emd})
		default:
			t, err := s.metadataTitle(ctx, pr, k)
			if ctx.Err() != nil {
				return nil, false
			}
			if err != nil || t == nil {
				continue
			}
			if !s.isExpKindKey(k) {
				checkSeries = append(checkSeries, *t)
			}
			slots = append(slots, batchSlot{isTitle: true, title: t, plugin: s.isExpKindKey(k)})
		}
	}

	if len(checkSeries) > 0 {
		ctx = s.withRatingBatch(ctx, pr.User, checkSeries)
		ctx = s.withSeriesRows(ctx, pr.User, checkSeries)
	}

	var uniqueTitles []frontend.Title
	seenUnique := make(map[frontend.RatingKey]bool, len(slots))
	hasShowOrSeason := false
	var firstTitle *frontend.Title
	kept := slots[:0]
	var watchlistAllowed []frontend.Title
	for _, slot := range slots {
		if !slot.isTitle {
			kept = append(kept, slot)
			continue
		}
		if !slot.plugin && !s.visibleTitle(ctx, pr.User, slot.title) {
			if ctx.Err() != nil {
				return nil, false
			}
			if s.admittedTitle(slot.title) && s.watchlistAllowedTitle(ctx, pr, slot.title) {
				watchlistAllowed = append(watchlistAllowed, *slot.title)
			} else {
				continue
			}
		}
		if ctx.Err() != nil {
			return nil, false
		}
		s.rememberTitle(slot.title)
		if firstTitle == nil {
			firstTitle = slot.title
		}
		if slot.title.Type == frontend.TypeShow || slot.title.Type == frontend.TypeSeason {
			hasShowOrSeason = true
		}
		if !seenUnique[slot.title.Key] {
			seenUnique[slot.title.Key] = true
			uniqueTitles = append(uniqueTitles, *slot.title)
		}
		kept = append(kept, slot)
	}
	if len(watchlistAllowed) > 0 {
		ctx = withShelfMembers(ctx, uniqueTitles)
	}
	slots = kept
	if mc == nil && firstTitle != nil {
		// Resolve the page's sections together; the container and each
		// row read the result.
		s.sectionsForTitles(ctx, uniqueTitles)
		mc = s.titleContainer(ctx, firstTitle)
	}

	includeChildren := metadataOptionOn(q.Get("includeChildren"))
	includeOnDeck := metadataOptionOn(q.Get("includeOnDeck"))
	includeRelated := metadataOptionOn(q.Get("includeRelated"))
	includeExtras := metadataOptionOn(q.Get("includeExtras"))
	includePrefs := q.Get("includePreferences") == "1"
	extraTypes := q.Get("extraTypes")
	needsMedia := metadataOptionOn(q.Get("includeChapters")) ||
		metadataOptionOn(q.Get("includeMarkers")) ||
		metadataOptionOn(q.Get("includeStreams")) ||
		metadataOptionOn(q.Get("checkFiles")) ||
		metadataOptionOn(q.Get("asyncCheckFiles")) ||
		metadataOptionOn(q.Get("checkFileAvailability"))

	renderedByKey := make(map[string]model.Metadata, len(uniqueTitles))
	var memo showEpisodes
	if len(uniqueTitles) > 0 {
		now := s.now()
		recorded := 0
		for i := range uniqueTitles {
			if isPlayable(uniqueTitles[i].Type) {
				s.recentClients.recordTitle(r, pr, uniqueTitles[i].Key, now)
				recorded++
				if recorded >= 50 {
					break
				}
			}
		}
		rendered := s.renderTitles(ctx, pr, uniqueTitles, renderOpts{
			detail:            true,
			batchDetail:       true,
			skipExcludedMedia: !needsMedia,
			skipLeafCounts:    true,
			media:             true,
		})
		if hasShowOrSeason {
			var states map[frontend.RatingKey]frontend.WatchStatus
			memo, states = s.prefetchListEpisodes(ctx, pr, uniqueTitles)
			s.applyLeafCountsWith(ctx, pr, rendered, uniqueTitles, memo, states)
		}
		for i := range rendered {
			renderedByKey[rendered[i].RatingKey] = rendered[i]
		}
	}
	if memo == nil {
		memo = showEpisodes{}
	}

	if mc == nil {
		mc = libraryContainer()
	}
	optionalCtx, cancel := frontend.WithDetailEnrichment(ctx)
	defer cancel()
	for _, slot := range slots {
		if !slot.isTitle {
			mc.Metadata = append(mc.Metadata, slot.md)
			continue
		}
		md, ok := renderedByKey[slot.title.Key.String()]
		if !ok {
			continue
		}
		s.projectDetailBlocks(ctx, optionalCtx, pr, slot.title, &md, memo, includeChildren, includeOnDeck, includeRelated, includeExtras, extraTypes)
		if includePrefs {
			md.Preferences = s.itemTrackPreferences(ctx, pr, slot.title)
		}
		applyRelatedCountCap(&md, q)
		mc.Metadata = append(mc.Metadata, md)
	}
	return mc, true
}

// detail renders a full item page.
func (s *Server) detail(ctx context.Context, pr *Request, t *frontend.Title, children, onDeck, related, extras bool, extraTypes string) model.Metadata {
	s.rememberTitle(t)
	memo := showEpisodes{}
	ts := []frontend.Title{*t}
	items := s.renderTitles(ctx, pr, ts, renderOpts{detail: true, media: true})
	if len(items) == 0 {
		return model.Metadata{}
	}
	s.applyLeafCounts(ctx, pr, items, ts, memo)
	md := items[0]

	// Per-viewer decision header (#31); detail pages only, never lists.
	s.decorateDetail(ctx, pr, t, &md)
	s.projectDetailBlocks(ctx, ctx, pr, t, &md, memo, children, onDeck, related, extras, extraTypes)
	if extras || related {
		s.refreshDetailGUID(ctx, t, &md, extras)
	}
	return md
}

type boundedGUIDResolver interface {
	ResolveBounded(context.Context, frontend.RatingKey, time.Duration) string
}

// refreshDetailGUID updates a detail response's primary guid (and hierarchy
// guids) and provider credits (real 24-hex person tagKeys, fallback thumbs,
// slug and age rating) when a verified plex:// identity became available
// during the request or within a short first-open allowance. Only called
// for detail page opens (includeExtras=1 or includeRelated=1), never for bare
// metadata/Play requests or batches.
func (s *Server) refreshDetailGUID(ctx context.Context, t *frontend.Title, md *model.Metadata, extras bool) {
	guidSrc := s.libraryGUIDs()
	if guidSrc == nil || t == nil || md == nil {
		return
	}
	cold := frontend.ColdDetail(ctx, t.Key)
	ctx, cancel := frontend.WithDetailEnrichment(ctx)
	defer cancel()
	if !strings.HasPrefix(md.GUID, "plex://") && !virtualPlexSeason(t) {
		if g := guidSrc.Cached(ctx, t.Key); g != "" {
			md.GUID = g
		} else if extras && cold && (t.Type == frontend.TypeMovie || t.Type == frontend.TypeShow) {
			if resolver, ok := guidSrc.(boundedGUIDResolver); ok {
				if g := resolver.ResolveBounded(ctx, t.Key, 0); g != "" {
					md.GUID = g
				}
			}
		}
	}
	if strings.HasPrefix(md.GUID, "plex://") && t.Type != frontend.TypeSeason {
		if credSrc := s.libraryCredits(); credSrc != nil {
			credits, ok := credSrc.CachedCredits(ctx, t.Key, md.GUID)
			if !ok {
				credits, ok = credSrc.ResolveCreditsBounded(ctx, t.Key, md.GUID, 0)
			}
			if ok {
				s.applyDetailCredits(ctx, t, md, credits)
			}
		}
	}
	switch t.Type {
	case frontend.TypeSeason:
		if !virtualPlexSeason(t) && !strings.HasPrefix(md.ParentGUID, "plex://") && titleShow(t) != 0 {
			if sg := guidSrc.Cached(ctx, titleShow(t)); sg != "" {
				md.ParentGUID = sg
			}
		}
	case frontend.TypeEpisode:
		if titleShow(t) != 0 {
			if !strings.HasPrefix(md.GrandparentGUID, "plex://") {
				if sg := guidSrc.Cached(ctx, titleShow(t)); sg != "" {
					md.GrandparentGUID = sg
				}
			}
			if !strings.HasPrefix(md.ParentGUID, "plex://") && !strings.HasPrefix(md.ParentGUID, "local://episode-order/") {
				if seag := guidSrc.Cached(ctx, titleParent(t)); seag != "" {
					md.ParentGUID = seag
				}
			}
		}
	}
}

func (s *Server) projectDetailBlocks(ctx, optionalCtx context.Context, pr *Request, t *frontend.Title, md *model.Metadata, memo showEpisodes, children, onDeck, related, extras bool, extraTypes string) {
	if memo == nil {
		memo = showEpisodes{}
	}
	if children && t.Type == frontend.TypeShow {
		if s.isExpKindKey(t.Key) {
			if kids, err := s.kindChildrenForParent(ctx, pr, t); err == nil {
				base, _ := s.kindSectionBaseForTitle(ctx, t)
				rendered := s.renderTitles(ctx, pr, kids, renderOpts{media: true, inSection: true, storedOnly: true, skipLeafCounts: true})
				for i := range rendered {
					rendered[i].Type = kindTypeForBase(base, rendered[i].Type, &kids[i])
				}
				md.Children = &model.Children{Size: len(rendered), Metadata: rendered}
			}
		} else if kids, err := s.metadataChildren(ctx, pr, t.Key); err == nil {
			rendered := s.renderTitles(ctx, pr, kids, renderOpts{media: true, inSection: true, skipLeafCounts: t.Type == frontend.TypeShow})
			if t.Type == frontend.TypeShow {
				s.applyLeafCounts(ctx, pr, rendered, kids, memo)
			}
			md.Children = &model.Children{Size: len(rendered), Metadata: rendered}
		}
	}
	if onDeck && (t.Type == frontend.TypeShow || t.Type == frontend.TypeSeason) {
		show := t.Key
		if t.Type == frontend.TypeSeason {
			show = titleShow(t)
		}
		if ep, st := s.showOnDeck(ctx, pr, show, memo); ep != nil && (t.Type != frontend.TypeSeason || ep.Season == t.Season) {
			// The show page's Play button plays this episode: resolve,
			// open and probe it so OnDeck and the following Play have its tracks.
			if noWarm, _ := ctx.Value(structuralProjectionKey{}).(bool); !noWarm {
				s.scheduleDetailWarm(ctx, pr, ep)
			}
			if items := s.renderTitles(ctx, pr, []frontend.Title{*ep}, renderOpts{media: true, state: st}); len(items) > 0 {
				if extras {
					items[0].Extras = s.projectDetailExtras(optionalCtx, pr, ep, extraTypes)
				}
				md.OnDeck = &model.OnDeck{Metadata: items[0]}
			}
		}
	}
	if related {
		hubs := s.renderDetailRelated(optionalCtx, pr, t.Key, t, 12)
		if s.recommender() != nil || len(hubs) > 0 {
			md.Related = &model.Related{Hub: hubs}
		}
	}
	if extras {
		ex := s.projectDetailExtras(optionalCtx, pr, t, extraTypes)
		md.Extras = ex
		if len(ex.Metadata) > 0 {
			md.PrimaryExtraKey = "/library/metadata/" + ex.Metadata[0].RatingKey
		}
	}
}

func (s *Server) projectDetailExtras(ctx context.Context, pr *Request, title *frontend.Title, extraTypes string) *model.Extras {
	result := &model.Extras{}
	if ctx.Err() != nil {
		return result
	}
	ctx, pr, cancel := optionalDetailRequest(ctx, pr)
	defer cancel()
	for _, e := range s.extrasFor(ctx, pr, title, extraTypes) {
		if ctx.Err() != nil {
			break
		}
		result.Metadata = append(result.Metadata, s.extraMetadata(ctx, e, title, true))
	}
	if ctx.Err() == nil && s.isExpKindKey(title.Key) {
		page := s.artistMusicVideos(ctx, pr, title, 0, 200, requestedExtraTypes(extraTypes))
		if pr.versionErr == nil {
			result.Metadata = append(result.Metadata, page.Items...)
		}
	}
	result.Size = len(result.Metadata)
	return result
}

// sameDayUnavailable is a local visibility lookup. Merely browsing must never
// spend search quota trying to discover an upload.
func (s *Server) sameDayUnavailable(ctx context.Context, pr *Request, t *frontend.Title) bool {
	return s.exp().SameDayUnavailable(ctx, t, s.now(), s.filterAvailable(), s.svc().variants)
}

// sameDayUnavailableFunc precomputes SameDayUnavailable across items in one
// batched availability filter call instead of issuing a per-episode DB check.
func (s *Server) sameDayUnavailableFunc(ctx context.Context, pr *Request, items []frontend.Title) func(*frontend.Title) bool {
	filter := s.filterAvailable()
	if filter == nil || len(items) == 0 {
		return func(t *frontend.Title) bool { return s.sameDayUnavailable(ctx, pr, t) }
	}
	var candidates []frontend.Title
	seen := make(map[frontend.RatingKey]bool, len(items))
	for i := range items {
		t := &items[i]
		if t.Type == frontend.TypeEpisode && !t.Released.IsZero() && !seen[t.Key] {
			seen[t.Key] = true
			candidates = append(candidates, *t)
		}
	}
	if len(candidates) == 0 {
		return func(t *frontend.Title) bool { return s.sameDayUnavailable(ctx, pr, t) }
	}
	admitted := make(map[frontend.RatingKey]bool, len(candidates))
	for _, t := range filter(ctx, candidates) {
		admitted[t.Key] = true
	}
	return func(t *frontend.Title) bool {
		if t == nil || t.Type != frontend.TypeEpisode || t.Released.IsZero() {
			return false
		}
		if seen[t.Key] {
			return !admitted[t.Key]
		}
		return s.sameDayUnavailable(ctx, pr, t)
	}
}

// showOnDeck picks the episode to resume or start next.
func (s *Server) showOnDeck(ctx context.Context, pr *Request, show frontend.RatingKey, memo showEpisodes) (*frontend.Title, map[frontend.RatingKey]frontend.WatchStatus) {
	eps, err := s.episodesOfShow(ctx, pr, memo, show)
	if err != nil {
		return nil, nil
	}
	if len(eps) == 0 && frontend.ColdDetail(ctx, show) {
		seasons, _ := s.metadataChildren(ctx, pr, show)
		seasonCtx := s.withRatingBatch(ctx, pr.User, seasons)
		vis := s.visibilityCtx(ctx)
		for _, season := range seasons {
			if season.Season > 0 && season.ChildCount > 0 && s.visibleTitleWith(seasonCtx, vis, pr.User, &season) {
				eps, _ = s.metadataChildren(frontend.WithColdDetail(ctx, season.Key), pr, season.Key)
				break
			}
		}
	}
	if len(eps) == 0 {
		return nil, nil
	}
	st := s.stateFor(ctx, pr, eps)
	return s.exp().ShowOnDeck(eps, st, s.sameDayUnavailableFunc(ctx, pr, eps)), st
}

const detailWarmWaitBudget = 1500 * time.Millisecond

// detailVariantReserve is the part of a Bedrock detail/queue allowance the
// source probe never consumes, so version discovery always has time left in
// the same total bound.
const detailVariantReserve = 500 * time.Millisecond

// Apple TV can refresh detail metadata and obtains the admitted source's
// tracks again on Play. Keep speculative preparation behind its browse
// pages; share a short allowance across the probe and version discovery.
// Android and iOS Bedrock players populate their subtitle picker from the
// pre-play detail/queue item and do not re-fetch metadata once playback starts.
func startDetailPageWait(pr *Request) {
	if plexMobileOrTVBedrockClient(pr) {
		// Android builds its subtitle picker from this response; a cold
		// probe needs the measured four-second allowance. Persisted probes
		// return before any wait in warmDetail.
		pr.detailWaitUntil = time.Now().Add(4 * time.Second)
	} else if webTrackPickerClient(pr) {
		pr.detailWaitUntil = time.Now().Add(detailWarmWaitBudget + detailVariantReserve)
	} else if pr != nil && (strings.EqualFold(pr.Platform, "tvOS") || strings.EqualFold(pr.Product, "Plex for Apple TV")) {
		pr.detailWaitUntil = time.Now().Add(250 * time.Millisecond)
	}
}

// warmDetail schedules a detail-page warm-up for t and waits up to a bounded
// budget for its probe when no session, resumed probe or warm probe is ready
// yet, so the first detail/season/show open renders the file's real audio and
// subtitle tracks instead of an estimate.
func (s *Server) warmDetail(ctx context.Context, pr *Request, t *frontend.Title) {
	if t == nil || !isPlayable(t.Type) || s.playback() == nil || libraryToolClient(pr) {
		return
	}
	// A persisted probe describes the exact resume release already selected
	// for this viewer and profile. Rendering it needs no source admission.
	if _, _, ok := s.resumedTracks(ctx, pr, t); ok {
		return
	}
	if plexMobileOrTVBedrockClient(pr) {
		if _, ok := s.playback().(frontend.MetadataProber); ok {
			// A single wait: do not add speculative warmDetail's allowance
			// after the metadata probe's own bounded wait. Errors/timeouts
			// preserve the normal detail response and background preparation.
			err := s.probeDetailTracks(ctx, pr, t)
			if err != nil && !errors.Is(err, context.Canceled) {
				if warm, ok := s.playback().(frontend.Prewarmer); ok {
					warm.Prewarm(ctx, pr.User, t.Key, s.clientCapsForKey(pr, t.Key), frontend.PrewarmOptions{Reason: frontend.PrewarmDetail, PlayIntent: true})
				}
			}
			return
		}
	}
	caps := s.clientCapsForKey(pr, t.Key)
	if warm, ok := s.playback().(frontend.Prewarmer); ok {
		// Plex builds these caps from the device's own profile: a held
		// detail page may warm one cached add-on stream (PlayIntent).
		warm.Prewarm(ctx, pr.User, t.Key, caps, frontend.PrewarmOptions{Reason: frontend.PrewarmDetail, PlayIntent: true})
	}
	if pr == nil || pr.User == nil {
		return
	}
	if ps, ok := s.playback().SessionFor(pr.User.ID, pr.ClientID, t.Key); ok && ps != nil {
		return
	}
	if _, _, ok := s.resumedTracks(ctx, pr, t); ok {
		return
	}
	if wp, ok := s.playback().(frontend.WarmProber); ok {
		if _, warm := wp.WarmProbeInfo(pr.User, caps, t.Key); warm {
			return
		}
	}
	// Samsung refreshes detail repeatedly while browsing. Preparation already
	// runs in the shared flight; use cached tracks until playback admits a source.
	if pr.detailWaitUntil.IsZero() {
		return
	}
	if waiter, ok := s.playback().(frontend.WarmProbeWaiter); ok {
		budget := detailWarmWaitBudget
		if !pr.detailWaitUntil.IsZero() {
			budget = min(budget, time.Until(pr.detailWaitUntil))
		}
		waiter.WaitWarmProbe(ctx, pr.User, caps, t.Key, budget)
	}
}

// seasonNextEpisode picks the episode a viewer opening a season page is most
// likely to play first: an in-progress episode, else the episode after the
// last watched one, else the first aired episode.
func (s *Server) seasonNextEpisode(ctx context.Context, pr *Request, eps []frontend.Title) *frontend.Title {
	if len(eps) == 0 {
		return nil
	}
	now := s.now()
	return s.exp().SeasonNextEpisode(eps, s.stateFor(ctx, pr, eps), now, s.sameDayUnavailableFunc(ctx, pr, eps))
}

func (s *Server) handleChildren(w http.ResponseWriter, r *http.Request) {
	if id := chi.URLParam(r, "key"); frontend.IsCatchUpID(id) {
		s.catchUpBrowse(w, r, id, false)
		return
	}
	r = r.WithContext(s.exp().NoProviderWait(r.Context()))
	ctx := r.Context()
	pr := FromContext(ctx)
	startDetailPageWait(pr)
	k, err := s.childrenKey(r)
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if _, _, ok := k.PluginArtist(); ok {
		s.writeSpokenAuthorChildren(w, r, pr, k)
		return
	}
	switch k.Kind() {
	case frontend.KindCollection, frontend.KindSmart:
		s.collectionItems(w, r, k)
		return
	case frontend.KindPlaylist:
		s.handlePlaylistItems(w, r)
		return
	}
	ctx = frontend.WithColdDetail(ctx, k)
	parent, err := s.metadataTitle(ctx, pr, k)
	watchlistParent := false
	if err == nil && !s.isExpKindKey(k) && !s.visibleTitle(ctx, pr.User, parent) {
		if s.admittedTitle(parent) && s.watchlistAllowedTitle(ctx, pr, parent) {
			watchlistParent = true
		} else {
			err = frontend.ErrNotFound
		}
	}
	if errors.Is(err, frontend.ErrDetailPending) {
		s.write(w, r, pendingDetailContainer(w))
		return
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if s.plexTypeFor(ctx, parent) == "playlist" {
		s.writePluginPlaylistItems(w, r, parent)
		return
	}
	if (parent.Type == frontend.TypeMovie || parent.Type == frontend.TypeEpisode) && !s.isSpokenAlbum(ctx, parent) {
		writeHTTPError(w, http.StatusBadRequest)
		return
	}
	s.rememberTitle(parent) // seasons render the show's studio/year/logo
	if s.isExpKindKey(k) {
		kids, err := s.kindChildrenForParent(ctx, pr, parent)
		if err != nil && !errors.Is(err, frontend.ErrNotFound) {
			s.writeErr(w, r, err)
			return
		}
		s.writeKindChildren(w, r, pr, parent, kids)
		return
	}
	kids, err := s.metadataChildren(ctx, pr, k)
	if err != nil && !errors.Is(err, frontend.ErrNotFound) {
		s.writeErr(w, r, err)
		return
	}
	s.revealDetail(pr, parent)
	mc := s.titleContainer(ctx, parent)
	mc.Key = parent.Key.String()
	mc.Nocache = model.Ptr(true)
	mc.Thumb = s.thumbURL(parent)
	mc.Art = s.artURL(parent)
	var allLeaves *model.Directory
	switch parent.Type {
	case frontend.TypeShow:
		mc.Summary = parent.Summary
		mc.ParentIndex = model.Ptr(1)
		mc.ParentTitle = parent.Title
		mc.ParentYear = parent.Year
		mc.Title1 = mc.LibrarySectionTitle
		mc.Title2 = parent.Title
		mc.ViewGroup = "season"
		mc.ViewMode = 65593
		if r.URL.Query().Get("excludeAllLeaves") != "1" {
			allLeaves = &model.Directory{LeafCount: model.Ptr(parent.LeafCount), Thumb: s.thumbURL(parent), ViewedLeafCount: model.Ptr(0),
				Key: "/library/metadata/" + parent.Key.String() + "/allLeaves", Title: "All episodes"}
		}
	case frontend.TypeSeason:
		show := parent.ShowKey
		if show == 0 {
			show = parent.Key.Parent()
		}
		mc.ParentIndex = model.Ptr(parent.Season)
		mc.ParentTitle = ""
		// PMS always sends parentTitle here, empty.
		mc.Extra = append(mc.Extra, model.A("parentTitle", ""))
		if st, err := s.catalog().Get(ctx, show); err == nil && st != nil {
			s.rememberTitle(st)
			if st.ContentRating != "" {
				mc.Extra = append(mc.Extra, model.A("grandparentContentRating", st.ContentRating))
			}
			if len(st.Studios) > 0 {
				mc.Extra = append(mc.Extra, model.A("grandparentStudio", st.Studios[0]))
			}
		}
		mc.GrandparentRatingKey = int64(show)
		mc.GrandparentTitle = parent.ShowTitle
		mc.GrandparentThumb = "/library/metadata/" + show.String() + "/thumb/" + imageStamp(parent)
		if mc.Art == "" {
			mc.Art = "/library/metadata/" + show.String() + "/art/" + imageStamp(parent)
		}
		mc.Title1 = parent.ShowTitle
		mc.Title2 = seasonTitle(parent)
		mc.ViewGroup = "episode"
		mc.ViewMode = viewModeList
	default:
		mc.ViewMode = viewModeList
	}
	var usedWatchlistKids bool
	kids, usedWatchlistKids = s.visibleOrWatchlistTitles(ctx, pr, kids)
	if watchlistParent || usedWatchlistKids {
		ctx = withShelfMembers(ctx, kids)
	}
	if parent.Type == frontend.TypeShow && r.URL.Query().Has("unwatched") {
		if r.URL.Query().Get("unwatched") != "1" {
			kids = nil
		} else {
			eps, _ := s.episodesOfShow(ctx, pr, nil, k)
			states := s.stateFor(ctx, pr, eps)
			hasUnplayed := map[int]bool{}
			for _, ep := range eps {
				if !s.isQueueSpecial(ctx, pr, &ep) && states[ep.Key].ViewCount == 0 {
					hasUnplayed[ep.Season] = true
				}
			}
			filtered := kids[:0]
			for _, season := range kids {
				if season.Season != 0 && hasUnplayed[season.Season] {
					filtered = append(filtered, season)
				}
			}
			kids = filtered
		}
	}

	childQ := r.URL.Query()
	if parent.Type == frontend.TypeShow {
		for name := range childQ {
			if strings.TrimRight(name, "!<>=") == "unwatched" {
				childQ.Del(name)
			}
		}
	}
	kids, err = s.childQuery(ctx, pr, kids, childQ)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	// Establish the visible collection before computing offsets and totals.
	// Rendering must use that same set even if availability changes.
	ctx = withStoredPolicy(ctx)
	waiting := s.gatedSeasonEpisodes(ctx, pr, parent, kids)
	kids = s.openableTitles(ctx, pr.User, kids, shelfContainsAll(ctx, kids))
	opts := renderOpts{media: true, inSection: true, membershipChecked: true, skipLeafCounts: parent.Type == frontend.TypeShow}
	kids, placeholders := appendEpisodePlaceholders(kids, waiting, s.scheduledEpisodes(ctx, pr, k))
	lo, hi := pr.window(len(kids))
	page := kids[lo:hi]
	playable := page
	if len(placeholders) > 0 {
		playable = make([]frontend.Title, 0, len(page))
		now := s.now()
		recorded := 0
		for _, child := range page {
			if !placeholders[child.Key] {
				playable = append(playable, child)
				if isPlayable(child.Type) && recorded < 50 {
					s.recentClients.recordTitle(r, pr, child.Key, now)
					recorded++
				}
			}
		}
	}
	if parent.Type == frontend.TypeSeason {
		if ep := s.seasonNextEpisode(ctx, pr, playable); ep != nil {
			s.scheduleDetailWarm(ctx, pr, ep)
		}
	}
	rendered := s.renderTitles(ctx, pr, playable, opts)
	if len(placeholders) == 0 {
		mc.Metadata = rendered
	} else {
		byKey := make(map[string]model.Metadata, len(rendered))
		for _, md := range rendered {
			byKey[md.RatingKey] = md
		}
		for _, child := range page {
			if placeholders[child.Key] {
				mc.Metadata = append(mc.Metadata, s.scheduledMetadata(ctx, pr, &child))
			} else if md, ok := byKey[child.Key.String()]; ok {
				mc.Metadata = append(mc.Metadata, md)
			}
		}
	}
	if parent.Type == frontend.TypeShow {
		s.applyLeafCounts(ctx, pr, mc.Metadata, page, nil)
		if allLeaves != nil {
			viewed, leaves := 0, 0
			for _, m := range mc.Metadata {
				if m.ViewedLeafCount != nil {
					viewed += *m.ViewedLeafCount
				}
				if m.LeafCount != nil {
					leaves += *m.LeafCount
				}
			}
			allLeaves.ViewedLeafCount = model.Ptr(viewed)
			if lo == 0 && hi == len(kids) {
				// Every season is on this page: total the same per-season
				// counts the viewed total comes from.
				allLeaves.LeafCount = model.Ptr(leaves)
			}
			mc.Directory = []model.Directory{*allLeaves}
		}
	}
	// PMS repeats the show theme on its children: the container's theme plus
	// parentTheme on seasons / grandparentTheme on the season's episodes.
	// Cache-only: the detail open is what fetches.
	if url := s.themeURL(*parent, false); url != "" {
		mc.Theme = url
		if parent.Type == frontend.TypeSeason {
			mc.Extra = append(mc.Extra, model.A("grandparentTheme", url))
		}
		for n := range mc.Metadata {
			switch mc.Metadata[n].Type {
			case "season":
				mc.Metadata[n].ParentTheme = url
			case "episode":
				mc.Metadata[n].GrandparentTheme = url
			}
		}
	}
	mc.Size = len(mc.Metadata) + len(mc.Directory)
	if pr.HasPage {
		mc.SetPage(lo, len(kids))
	}
	s.write(w, r, mc)
}

func (s *Server) handleAllLeaves(w http.ResponseWriter, r *http.Request) {
	if id := chi.URLParam(r, "key"); frontend.IsCatchUpID(id) {
		s.catchUpBrowse(w, r, id, true)
		return
	}
	r = r.WithContext(s.exp().NoProviderWait(r.Context()))
	ctx := r.Context()
	pr := FromContext(ctx)
	startDetailPageWait(pr)
	k, err := keyParam(r)
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	ctx = frontend.WithColdDetail(ctx, k)
	if k.Kind() == frontend.KindShow {
		ctx = frontend.WithCompleteEpisodeList(ctx, k)
	}
	parent, err := s.metadataTitle(frontend.WithNoContainerExpand(ctx), pr, k)
	watchlistParent := false
	if err == nil && !s.isExpKindKey(k) && !s.visibleTitle(ctx, pr.User, parent) {
		if s.admittedTitle(parent) && s.watchlistAllowedTitle(ctx, pr, parent) {
			watchlistParent = true
		} else {
			err = frontend.ErrNotFound
		}
	}
	if errors.Is(err, frontend.ErrDetailPending) {
		s.write(w, r, pendingDetailContainer(w))
		return
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	s.revealDetail(pr, parent)
	if s.isSpokenAlbum(ctx, parent) {
		kids, err := s.kindChildrenForParent(ctx, pr, parent)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		s.writeKindChildren(w, r, pr, parent, kids)
		return
	}
	var eps []frontend.Title
	switch parent.Type {
	case frontend.TypeShow:
		eps, err = s.metadataGrandchildrenOf(ctx, pr, parent)
	case frontend.TypeSeason:
		eps, err = s.metadataChildren(ctx, pr, k)
	default:
		eps = []frontend.Title{*parent}
	}
	if err != nil && !errors.Is(err, frontend.ErrNotFound) {
		s.writeErr(w, r, err)
		return
	}
	mc := s.titleContainer(ctx, parent)
	mc.Key = parent.Key.String()
	mc.Title1 = parent.Title
	mc.Title2 = "All Episodes"
	mc.ViewGroup = "episode"
	if s.isExpKindKey(k) {
		if base, ok := s.kindSectionBaseForTitle(ctx, parent); ok {
			switch base {
			case plexBaseArtist:
				mc.Title2 = "All Tracks"
				mc.ViewGroup = plexBaseTrack
			case plexBasePhoto:
				mc.Title2 = "All Photos"
				mc.ViewGroup = plexBasePhoto
			}
		}
	} else if parent.Type == frontend.TypeMovie {
		mc.ViewGroup = "movie"
	}
	mc.ViewMode = viewModeList
	mc.Mixed = model.Ptr(true)
	// Filter before paging, as handleChildren does, so the window and
	// totalSize count only episodes the viewer may see.
	var usedWatchlistEps bool
	eps, usedWatchlistEps = s.visibleOrWatchlistTitles(ctx, pr, eps)
	if watchlistParent || usedWatchlistEps {
		ctx = withShelfMembers(ctx, eps)
	}
	tvShow := s.isTVShow(ctx, parent)
	if r.URL.Query().Has("unwatched") {
		n, err := strconv.ParseInt(r.URL.Query().Get("unwatched"), 10, 32)
		if err != nil || n < 0 || n > 1 || strings.HasPrefix(r.URL.Query().Get("unwatched"), "-") {
			writeHTTPError(w, 400)
			return
		}
		if n == 1 {
			states := s.stateFor(ctx, pr, eps)
			filtered := eps[:0]
			for _, ep := range eps {
				if (!tvShow || !s.isQueueSpecial(ctx, pr, &ep)) && states[ep.Key].ViewCount == 0 {
					filtered = append(filtered, ep)
				}
			}
			eps = filtered
		}
	}
	leafQ := r.URL.Query()
	leafQ.Del("unwatched")
	eps, err = s.childQuery(ctx, pr, eps, leafQ)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if tvShow {
		specials := make(map[frontend.RatingKey]bool)
		for _, ep := range eps {
			if s.isQueueSpecial(ctx, pr, &ep) {
				specials[ep.Key] = true
			}
		}
		slices.SortStableFunc(eps, func(a, b frontend.Title) int {
			switch {
			case specials[a.Key] && !specials[b.Key]:
				return 1
			case !specials[a.Key] && specials[b.Key]:
				return -1
			default:
				return 0
			}
		})
	}
	lo, hi := pr.window(len(eps))
	now := s.now()
	recorded := 0
	for i := lo; i < hi && recorded < 50; i++ {
		if isPlayable(eps[i].Type) {
			s.recentClients.recordTitle(r, pr, eps[i].Key, now)
			recorded++
		}
	}
	mc.Metadata = s.renderTitles(ctx, pr, eps[lo:hi], renderOpts{media: true, inSection: true, storedOnly: s.isExpKindKey(k)})
	mc.Size = len(mc.Metadata)
	if pr.HasPage {
		mc.SetPage(lo, len(eps))
	}
	s.write(w, r, mc)
}

func (s *Server) handleParent(w http.ResponseWriter, r *http.Request) {
	k, err := keyParam(r)
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	ctx, pr := r.Context(), FromContext(r.Context())
	title, err := s.metadataTitle(ctx, pr, k)
	if err != nil || title == nil || !s.visibleOrWatchlistTitle(ctx, pr, title) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	up := s.presentedParent(ctx, pr, title)
	if strings.HasSuffix(r.URL.Path, "/grandparent") {
		if title.Type == frontend.TypeEpisode {
			up = titleShow(title)
		} else {
			up = 0
		}
	}
	if up == 0 {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	s.renderSingle(w, r, up)
}

// handleSubscriptionModes is /library/metadata/{key}/subscription/modes.
// Plex for Mac's built-in server asks for it before it creates a download;
// a 404 ends the Download flow (#365). PMS answers the item as one
// Directory (guid, ratingKey, thumb, title, type, year) in a library
// container carrying its section and type, captured from PMS 1.43.
func (s *Server) handleSubscriptionModes(w http.ResponseWriter, r *http.Request) {
	k, err := keyParam(r)
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	ctx := r.Context()
	pr := FromContext(ctx)
	t, err := s.metadataTitle(ctx, pr, k)
	if err == nil && !s.visibleOrWatchlistTitle(ctx, pr, t) {
		err = frontend.ErrNotFound
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if !s.visibleTitle(ctx, pr.User, t) {
		ctx = withShelfMembers(ctx, []frontend.Title{*t})
	}
	md := s.metadata(ctx, pr, t, renderOpts{})
	dir := model.Directory{Extra: []model.Attr{
		model.A("guid", md.GUID),
		model.A("ratingKey", md.RatingKey),
		model.A("thumb", md.Thumb),
		model.A("title", md.Title),
		model.A("type", md.Type),
	}}
	if md.Year > 0 {
		dir.Extra = append(dir.Extra, model.A("year", md.Year))
	}
	mc := &model.MediaContainer{
		Identifier:      model.LibraryIdentifier,
		MediaTagPrefix:  model.MediaTagPrefix,
		MediaTagVersion: model.MediaTagVersion,
		Directory:       []model.Directory{dir},
		Size:            1,
		Extra:           []model.Attr{model.A("type", md.Type)},
	}
	if sec, ok := s.sectionForTitle(ctx, t); ok {
		mc.LibrarySectionID = model.Ptr(sec.ID)
	}
	s.write(w, r, mc)
}

// renderSingle writes one item as a detail container.
func (s *Server) renderSingle(w http.ResponseWriter, r *http.Request, k frontend.RatingKey) {
	ctx := r.Context()
	pr := FromContext(ctx)
	t, err := s.metadataTitle(ctx, pr, k)
	if err == nil && !s.visibleOrWatchlistTitle(ctx, pr, t) {
		err = frontend.ErrNotFound
	}
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if !s.visibleTitle(ctx, pr.User, t) {
		ctx = withShelfMembers(ctx, []frontend.Title{*t})
	}
	mc := s.titleContainer(ctx, t)
	mc.Metadata = []model.Metadata{s.detail(ctx, pr, t, false, false, false, false, "")}
	mc.Size = 1
	s.write(w, r, mc)
}

func (s *Server) handleSimilar(w http.ResponseWriter, r *http.Request) {
	ctx := s.exp().NoProviderWait(r.Context())
	pr := FromContext(ctx)
	k, err := keyParam(r)
	if err != nil || !s.relatedSourceVisible(ctx, pr, k) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	limit := 20
	if n, _ := strconv.Atoi(r.URL.Query().Get("count")); n > 0 {
		limit = min(n, 100)
	}
	ctx, pr, cancel := optionalDetailRequest(ctx, pr)
	defer cancel()
	items, err := s.recommendationCandidates(ctx, pr.User, limit, func(ctx context.Context, fetch int) ([]frontend.Title, error) {
		return s.catalog().Similar(ctx, k, fetch)
	})
	if err != nil && ctx.Err() == nil && !errors.Is(err, frontend.ErrNotFound) {
		s.writeErr(w, r, err)
		return
	}
	mc := libraryContainer()
	if ctx.Err() == nil {
		rendered := s.renderTitles(ctx, pr, s.filterAllowed(ctx, pr.User, items), renderOpts{media: true})
		if ctx.Err() == nil && pr.versionErr == nil {
			mc.Metadata = rendered
		}
	}
	lo, hi := pr.window(len(mc.Metadata))
	mc.SetPage(lo, len(mc.Metadata))
	mc.Metadata = mc.Metadata[lo:hi]
	mc.Size = len(mc.Metadata)
	s.write(w, r, mc)
}

// handleItemOnDeck is /library/metadata/{show}/onDeck.
func (s *Server) handleItemOnDeck(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pr := FromContext(ctx)
	k, err := keyParam(r)
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	mc := libraryContainer()
	if k.Kind() == frontend.KindShow {
		ctx = frontend.WithColdDetail(s.exp().NoProviderWait(ctx), k)
		show, err := s.metadataTitle(ctx, pr, k)
		if err == nil && !s.visibleOrWatchlistTitle(ctx, pr, show) {
			err = frontend.ErrNotFound
		}
		if errors.Is(err, frontend.ErrDetailPending) {
			s.write(w, r, pendingDetailContainer(w))
			return
		}
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		if !s.visibleTitle(ctx, pr.User, show) {
			ctx = withShelfMembers(ctx, []frontend.Title{*show})
		}
		if ep, st := s.showOnDeck(ctx, pr, k, nil); ep != nil {
			s.scheduleDetailWarm(ctx, pr, ep)
			mc.Metadata = s.renderTitles(ctx, pr, []frontend.Title{*ep}, renderOpts{media: true, state: st})
		}
	}
	mc.Size = len(mc.Metadata)
	s.write(w, r, mc)
}

// ---------------------------------------------------------------------------
// Collections

func (s *Server) collection(ctx context.Context, u *frontend.User, k frontend.RatingKey) (*frontend.Collection, error) {
	return s.collectionSelection(ctx).Get(ctx, u, k, collectionDevice(ctx), true)
}

func (s *Server) collectionRaw(ctx context.Context, u *frontend.User, k frontend.RatingKey) (*frontend.Collection, error) {
	return s.collectionSelection(ctx).Get(ctx, u, k, "", false)
}

func collectionDevice(ctx context.Context) string {
	pr := FromContext(ctx)
	return frontend.ClassifyDevice(pr.Product, pr.Platform, pr.Device)
}

func (s *Server) collectionSelection(ctx context.Context) frontend.ScopedCollection {
	return s.exp().NewScopedCollection(frontend.ScopedCollectionOptions{
		Collections:    s.collections(),
		Visibility:     s.visibilityCtx(ctx),
		Now:            s.now,
		Unrestricted:   func(viewer *frontend.User) bool { return !s.viewerRestricted(viewer) },
		TitleAllowed:   s.titleAllowed,
		PreloadRatings: s.withRatingBatch,
		Openable: func(ctx context.Context, viewer *frontend.User, items []frontend.Title) []frontend.Title {
			return s.openableTitles(withStoredPolicy(ctx), viewer, items, false)
		},
	})
}

func (s *Server) lookupPlaceholder(ctx context.Context, pr *Request, key frontend.RatingKey, raw string) (*frontend.Title, frontend.RatingKey, error) {
	var requested *frontend.RatingKey
	if raw != "" {
		collection, err := frontend.ParseRatingKey(raw)
		if err != nil {
			return nil, 0, frontend.ErrNotFound
		}
		requested = &collection
	}
	return s.collectionSelection(ctx).Placeholder(ctx, pr.User, key, requested, frontend.ClassifyDevice(pr.Product, pr.Platform, pr.Device))
}

func (s *Server) scopedCollectionCounts(ctx context.Context, u *frontend.User, cs []frontend.Collection) []frontend.Collection {
	return s.collectionSelection(ctx).Counts(ctx, u, cs, collectionDevice(ctx))
}

func (s *Server) collectionMetadata(c *frontend.Collection, contexts ...context.Context) model.Metadata {
	rk := c.Key.String()
	m := model.Metadata{
		RatingKey: rk,
		Key:       "/library/collections/" + rk + "/children",
		GUID:      "collection://" + rk,
		Type:      "collection",
		Title:     c.Title,
		TitleSort: c.SortTitle,
		Subtype:   string(c.Type),
		Summary:   c.Summary,
		Index:     model.Ptr(0),
		Thumb:     "/library/metadata/" + rk + "/thumb/" + collectionStamp(c),
		AddedAt:   s.now().Unix(),
		UpdatedAt: s.now().Unix(),
	}
	// PMS omits childCount for an empty collection on detail and listing
	// responses, while retaining the collection itself.
	if c.ChildCount > 0 {
		m.ChildCount = model.Ptr(c.ChildCount)
	}
	if c.BackdropPath != "" {
		m.Art = "/library/metadata/" + rk + "/art/" + collectionStamp(c)
	}
	// PMS reports a collection's smart flag as the string "1"/"0".
	smart := "0"
	if c.Kind != "user" && c.Kind != "franchise" {
		smart = "1"
	}
	m.Extra = []model.Attr{model.A("smart", smart)}
	if smart == "1" {
		// Ether evaluates these rules itself, so the content URI opens the
		// evaluated membership through the same authorized children route.
		m.Extra = append(m.Extra, model.A("content", "server://"+s.identity().MachineIdentifier+"/com.plexapp.plugins.library"+m.Key))
	}
	if sec, ok := s.sectionFor(c.Type); ok {
		m.LibrarySectionID = sec.ID
		m.LibrarySectionKey = "/library/sections/" + strconv.Itoa(sec.ID)
		m.LibrarySectionTitle = sec.Title
	}
	m.Image = []model.Image{{Alt: c.Title, Type: "coverPoster", URL: m.Thumb}}
	if m.Art != "" {
		m.Image = append(m.Image, model.Image{Alt: c.Title, Type: "background", URL: m.Art})
	}
	m.UltraBlurColors = s.ultraBlurFor(c.Key, c.BackdropPath)
	if len(contexts) > 0 {
		s.applyListWatch(contexts[0], &m, c.Key)
	}
	return m
}

// collectionRows renders a listing's collections with their watch state
// read in one batch, not one read per collection.
func (s *Server) collectionRows(ctx context.Context, cs []frontend.Collection, sec *Section) []model.Metadata {
	if len(cs) == 0 {
		return nil
	}
	var state map[frontend.RatingKey]frontend.WatchStatus
	if pr := FromContext(ctx); pr != nil && pr.User != nil && s.state() != nil {
		keys := make([]frontend.RatingKey, len(cs))
		for i := range cs {
			keys[i] = cs[i].Key
		}
		var err error
		if state, err = s.state().GetMany(ctx, pr.User.ID, keys); err != nil {
			state = nil
		}
	}
	out := make([]model.Metadata, 0, len(cs))
	for i := range cs {
		m := s.collectionMetadata(&cs[i])
		if sec != nil {
			m.LibrarySectionID = sec.ID
			m.LibrarySectionTitle = sec.Title
			m.LibrarySectionKey = "/library/sections/" + sec.IDString()
		}
		if state != nil {
			st := state[cs[i].Key]
			m.UserRating = st.UserRating
			m.ViewOffset = ms(st.ViewOffset)
			m.ViewCount = st.ViewCount
			m.LastViewedAt = unixOrZero(st.LastViewedAt)
			m.LastRatedAt = unixOrZero(st.LastRatedAt)
		}
		out = append(out, m)
	}
	return out
}

func (s *Server) sectionCollections(w http.ResponseWriter, r *http.Request, sec Section, sub string) {
	ctx := r.Context()
	pr := FromContext(ctx)
	mc := s.sectionContainer(sec)
	_, mc.Title2 = sectionTypeTitle(sec)
	mc.ViewGroup = string(sec.Type)
	q := r.URL.Query()
	order, useServerRank, err := s.sectionCollectionOrder(ctx, sub, q.Get("sort"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	ctx = frontend.WithCollectionOrder(ctx, order)
	rows := func(items []frontend.Collection, offset int) []model.Metadata {
		out := s.collectionRows(ctx, items, &sec)
		if useServerRank {
			applySectionCollectionRank(out, offset)
		}
		return out
	}
	matchTitle := collectionTitlePredicate(q)
	// Bound unpaged directory responses (like /studio and /country at 200,
	// or defaultUnpagedLimit for /collections) so listing collections never
	// scales with the library.
	offset, size := pr.Start, pr.Size
	if !pr.HasPage {
		offset = 0
		if sub == "collection" {
			size = 200
		} else {
			size = defaultUnpagedLimit
		}
	}
	scoped := s.sectionHasLibraryScope(ctx, sec, pr.User)
	if scoped || useServerRank || matchTitle != nil {
		cq := frontend.CollectionQuery{
			ViewID: sec.IDString(), Limit: size, Offset: offset, IndexedOnly: true, Order: order,
			MatchTitle: matchTitle, CountOnly: size == 0,
		}
		page, err := s.exp().Collections(ctx, pr.User, plexDevice(pr), cq)
		if err != nil && !errors.Is(err, frontend.ErrNotFound) && !errors.Is(err, frontend.ErrNotAvailable) {
			s.writeErr(w, r, err)
			return
		}
		// Scoped libraries must never fall back to the unscoped catalogue.
		if err == nil || scoped {
			if size == 0 {
				page.Items = nil
			}
			mc.Metadata = rows(page.Items, offset)
			mc.Size = len(mc.Metadata)
			mc.SetPage(offset, page.Total)
			s.write(w, r, mc)
			return
		}
	}
	// Catalogue collections are typed by movie or show and belong to the
	// built-in libraries. A plugin library has none of them.
	if matchTitle == nil && s.collections() != nil && sec.PluginID == "" {
		if pager, ok := s.collections().(frontend.CollectionPager); ok {
			page, total, err := pager.ListPage(ctx, pr.User, sec.Type, offset, size)
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			before := len(page)
			page = s.scopedCollectionCounts(ctx, pr.User, page)
			if dropped := before - len(page); dropped > 0 && total >= dropped {
				total -= dropped
			}
			mc.Metadata = rows(page, offset)
			mc.Size = len(mc.Metadata)
			mc.SetPage(offset, total)
			s.write(w, r, mc)
			return
		}
	}
	var all []frontend.Collection
	if s.collections() != nil && sec.PluginID == "" {
		cs, err := s.collections().List(ctx, pr.User, sec.Type)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		all = cs
	}
	all = s.scopedCollectionCounts(ctx, pr.User, all)
	frontend.SortCollectionHeaders(all, order)
	all = filterCollectionTitles(all, q)
	lo, hi := pr.window(len(all))
	if !pr.HasPage && hi-lo > size {
		hi = lo + size
	}
	mc.Metadata = rows(all[lo:hi], lo)
	mc.Size = len(mc.Metadata)
	mc.SetPage(lo, len(all))
	s.write(w, r, mc)
}

// handleCollections is /library/collections (all sections).
func (s *Server) handleCollections(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pr := FromContext(ctx)
	mc := libraryContainer()
	limit := defaultUnpagedLimit
	if pr.HasPage {
		limit = pr.Size
	}
	order, useServerRank, err := s.sectionCollectionOrder(ctx, "collections", r.URL.Query().Get("sort"))
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	ctx = frontend.WithCollectionOrder(ctx, order)
	if useServerRank || order.Mode.Valid() {
		query := frontend.CollectionQuery{Offset: pr.Start, Limit: limit, Order: order, CountOnly: limit == 0}
		result, err := s.exp().Collections(ctx, pr.User, plexDevice(pr), query)
		if err == nil {
			if limit > 0 {
				mc.Metadata = s.collectionRows(ctx, result.Items, nil)
				if useServerRank {
					applySectionCollectionRank(mc.Metadata, pr.Start)
				}
			}
			mc.SetPage(pr.Start, result.Total)
			mc.Size = len(mc.Metadata)
			s.write(w, r, mc)
			return
		}
		if !errors.Is(err, frontend.ErrNotAvailable) && !errors.Is(err, frontend.ErrNotFound) {
			s.writeErr(w, r, err)
			return
		}
	}
	var page []frontend.Collection
	total := 0
	appendVisible := func(batch []frontend.Collection) {
		visible := s.scopedCollectionCounts(ctx, pr.User, batch)
		start := min(max(pr.Start-total, 0), len(visible))
		end := start + min(limit-len(page), len(visible)-start)
		page = append(page, visible[start:end]...)
		total += len(visible)
	}
	if source := s.collections(); source != nil {
		pager, hasPager := source.(frontend.CollectionPager)
		for _, sec := range s.userSections(pr.User) {
			if sec.PluginID != "" {
				continue
			}
			if !hasPager {
				cs, err := source.List(ctx, pr.User, sec.Type)
				if err != nil {
					s.writeErr(w, r, err)
					return
				}
				appendVisible(cs)
				continue
			}
			for offset := 0; ; {
				cs, sectionTotal, err := pager.ListPage(ctx, pr.User, sec.Type, offset, defaultUnpagedLimit)
				if err != nil {
					s.writeErr(w, r, err)
					return
				}
				appendVisible(cs)
				offset += len(cs)
				if len(cs) == 0 || offset >= sectionTotal {
					break
				}
			}
		}
	}
	mc.Metadata = s.collectionRows(ctx, page, nil)
	if useServerRank {
		applySectionCollectionRank(mc.Metadata, pr.Start)
	}
	mc.SetPage(pr.Start, total)
	mc.Size = len(mc.Metadata)
	s.write(w, r, mc)
}

func (s *Server) handleCollection(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	k, err := keyParam(r)
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	c, err := s.collection(ctx, FromContext(ctx).User, k)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	mc := s.itemContainer(c.Type)
	mc.Metadata = []model.Metadata{s.collectionMetadata(c, ctx)}
	mc.Size = 1
	s.write(w, r, mc)
}

func (s *Server) handleCollectionItems(w http.ResponseWriter, r *http.Request) {
	if s.serveCollectionShelf(w, r) {
		return
	}
	k, err := keyParam(r)
	if err != nil {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	s.collectionItems(w, r, k)
}

func (s *Server) collectionItems(w http.ResponseWriter, r *http.Request, k frontend.RatingKey) {
	ctx := r.Context()
	pr := FromContext(ctx)
	c, err := s.collectionRaw(ctx, pr.User, k)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	if !c.Upcoming && !k.IsEphemeral() {
		s.collectionMemberPage(w, r, c, k)
		return
	}
	offset, size := pr.pageOf(0)
	mc := s.collectionItemsContainer(c, k)
	if strings.HasPrefix(r.URL.Path, "/library/metadata/") {
		mc.SetSyncProjection(true)
	}
	if !c.Upcoming {
		sqlAvail, _ := s.catalog().(frontend.SQLAvailabilityCatalog)
		if sqlAvail != nil && sqlAvail.BrowseAvailabilityInSQL() && !s.viewerRestricted(pr.User) && shelfToken(r.URL.RawQuery) == "" && !s.plexMetaOn() {
			page, err := s.collectionSelection(ctx).Page(ctx, pr.User, c, k, collectionDevice(ctx), offset, size)
			if err != nil {
				s.writeErr(w, r, err)
				return
			}
			mc.Metadata = s.renderTitles(ctx, pr, page.Items, renderOpts{media: true, availabilityInSQL: true})
			total := page.Total
			if len(mc.Metadata) < len(page.Items) && offset+len(page.Items) >= total {
				total = max(offset+len(mc.Metadata), 0)
			}
			mc.Size = len(mc.Metadata)
			mc.SetPage(min(offset, total), total)
			if shelfRanked(r.URL.Query(), c.RankedTop10) {
				paintRankedCollection(pr, mc, offset, r.URL.Query().Get(wideShelfParam) == "1")
			}
			s.write(w, r, mc)
			return
		}
		all, err := s.collectionSelection(ctx).Page(ctx, pr.User, c, k, collectionDevice(ctx), 0, 5000)
		if err != nil {
			s.writeErr(w, r, err)
			return
		}
		members := s.openableTitles(withStoredPolicy(ctx), pr.User, all.Items, false)
		seen := make(map[frontend.RatingKey]bool, len(members))
		uniq := members[:0]
		for _, item := range members {
			if !seen[item.Key] {
				seen[item.Key] = true
				uniq = append(uniq, item)
			}
		}
		total := len(uniq)
		offset = min(offset, total)
		end := offset + min(size, total-offset)
		mc.Metadata = s.renderTitles(ctx, pr, uniq[offset:end], renderOpts{media: true, availabilityInSQL: true})
		mc.Size = len(mc.Metadata)
		mc.SetPage(offset, total)
		if shelfRanked(r.URL.Query(), c.RankedTop10) {
			paintRankedCollection(pr, mc, offset, r.URL.Query().Get(wideShelfParam) == "1")
		}
		s.write(w, r, mc)
		return
	}
	page, err := s.collectionSelection(ctx).Page(ctx, pr.User, c, k, collectionDevice(ctx), offset, size)
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	now := s.now()
	var released []frontend.Title
	for i := range page.Items {
		if !page.Items[i].IsFutureRelease(now) {
			released = append(released, page.Items[i])
		}
	}
	var rendered []model.Metadata
	if len(released) > 0 {
		rendered = s.renderTitles(ctx, pr, released, renderOpts{media: true, availabilityInSQL: true})
	}
	renderedByKey := make(map[string]model.Metadata, len(rendered))
	for _, md := range rendered {
		renderedByKey[md.RatingKey] = md
	}
	mc.Metadata = make([]model.Metadata, 0, len(page.Items))
	for i := range page.Items {
		t := &page.Items[i]
		if t.IsFutureRelease(now) {
			mc.Metadata = append(mc.Metadata, s.placeholderMetadata(ctx, pr, t, k))
		} else if md, ok := renderedByKey[t.Key.String()]; ok {
			mc.Metadata = append(mc.Metadata, md)
		}
	}
	offset = min(offset, page.Total)
	mc.Size = len(mc.Metadata)
	mc.SetPage(offset, page.Total)
	if shelfRanked(r.URL.Query(), c.RankedTop10) {
		paintRankedCollection(pr, mc, offset, r.URL.Query().Get(wideShelfParam) == "1")
	}
	s.write(w, r, mc)
}

// Stored collection grids use the same scoped membership generations as shelf rows.
// Ephemeral search collections have a separately paged catalogue source.
// Admission and duplicate removal happen before offsets; decoration is limited
// to the requested page. A missing title must never shorten a raw source page
// while leaving the client to advance through a different offset space.
func (s *Server) collectionMemberPage(w http.ResponseWriter, r *http.Request, c *frontend.Collection, k frontend.RatingKey) {
	ctx := withStoredPolicy(r.Context())
	pr := FromContext(ctx)
	selected, _, err := s.collectionSnapshot(ctx, pr, c, k, "")
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	// Retain the discovery cut, but recheck current authorization before paging.
	selected = s.openableTitles(withShelfMembers(ctx, selected), pr.User, selected, true)
	offset, size := pr.pageOf(0)
	total := len(selected)
	offset = min(offset, total)
	end := offset + min(size, total-offset)
	mc := s.collectionItemsContainer(c, k)
	if strings.HasPrefix(r.URL.Path, "/library/metadata/") {
		mc.SetSyncProjection(true)
	}
	page, err := s.collectionSelectionDetails(ctx, k, selected[offset:end])
	if err != nil {
		s.writeErr(w, r, err)
		return
	}
	mc.Metadata = s.renderTitles(withShelfMembers(ctx, page), pr, page, renderOpts{media: true, availabilityInSQL: true})
	mc.Size = len(mc.Metadata)
	mc.SetPage(offset, total)
	if shelfRanked(r.URL.Query(), c.RankedTop10) {
		paintRankedCollection(pr, mc, offset, r.URL.Query().Get(wideShelfParam) == "1")
	}
	s.write(w, r, mc)
}

// Collection grids and previews read the same source order and admission cut.
// The source build hash changes on edits or ordered membership changes, not
// when show facts (air dates/availability) change while a viewer is browsing.
func (s *Server) collectionSnapshot(ctx context.Context, pr *Request, c *frontend.Collection, k frontend.RatingKey, mediaType frontend.MediaType) ([]frontend.Title, string, error) {
	h := frontend.Hub{ID: "collection.grid." + k.String(), Key: k}
	if mediaType != "" {
		h.ID += "." + string(mediaType)
	}
	revision := c.MembershipRevision
	if revision == "" {
		revision = c.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	return s.shelfSnapshotRevision(ctx, pr, h, hubCtx{}, revision, func() ([]frontend.Title, []model.Metadata, error) {
		var members []frontend.Title
		if mediaType != "" {
			// Filter a projection of the canonical cut, never a fresh source read.
			all, _, err := s.collectionSnapshot(ctx, pr, c, k, "")
			if err != nil {
				return nil, nil, err
			}
			for _, title := range all {
				if title.Type == mediaType {
					members = append(members, title)
				}
			}
		} else {
			var handled bool
			if source, ok := s.collections().(collectionSelectionSource); ok {
				var err error
				members, handled, err = source.CollectionSelectionRows(ctx, pr.User, k)
				if err != nil {
					return nil, nil, err
				}
			}
			if !handled {
				page, err := s.collectionSelection(ctx).Page(ctx, pr.User, c, k, collectionDevice(ctx), 0, int(^uint(0)>>1))
				if err != nil {
					return nil, nil, err
				}
				members = page.Items
			}
			members = s.openableTitles(withStoredPolicy(ctx), pr.User, members, false)
		}
		identities := make([]model.Metadata, 0, len(members))
		for _, title := range members {
			identities = append(identities, model.Metadata{RatingKey: title.Key.String()})
		}
		return members, identities, nil
	})
}

type collectionSelectionSource interface {
	CollectionSelectionRows(context.Context, *frontend.User, frontend.RatingKey) ([]frontend.Title, bool, error)
	CollectionSelectionDetails(context.Context, frontend.RatingKey, []frontend.Title) ([]frontend.Title, error)
}

func (s *Server) collectionSelectionDetails(ctx context.Context, key frontend.RatingKey, items []frontend.Title) ([]frontend.Title, error) {
	if source, ok := s.collections().(collectionSelectionSource); ok && len(items) > 0 {
		return source.CollectionSelectionDetails(ctx, key, items)
	}
	return items, nil
}

func (s *Server) collectionItemsContainer(c *frontend.Collection, k frontend.RatingKey) *model.MediaContainer {
	mc := s.itemContainer(c.Type)
	mc.Key = k.String()
	mc.Title1 = c.Title
	mc.Title2 = c.Title
	mc.Summary = c.Summary
	mc.Thumb = "/library/metadata/" + k.String() + "/thumb/" + collectionStamp(c)
	mc.ViewGroup = string(c.Type)
	mc.ViewMode = viewModeList
	return mc
}

func (s *Server) watchlistPlaceholderMetadata(ctx context.Context, pr *Request, t *frontend.Title) model.Metadata {
	md := s.metadata(ctx, pr, t, renderOpts{})
	md.Key = "/library/metadata/" + t.Key.String()
	md.Thumb = s.thumbURL(t)
	md.Art = s.artURL(t)
	md.Image = nil
	return md
}

func (s *Server) placeholderMetadata(ctx context.Context, pr *Request, t *frontend.Title, collection frontend.RatingKey) model.Metadata {
	md := s.metadata(ctx, pr, t, renderOpts{})
	md.Key = "/library/metadata/" + t.Key.String() + "?collection=" + collection.String()
	// Future placeholders use base TMDB artwork through the collection-scoped
	// image handler; overlays and custom poster providers require released titles.
	md.Thumb = s.thumbURL(t)
	md.Art = s.artURL(t)
	if md.Thumb != "" {
		md.Thumb += "?collection=" + collection.String()
	}
	if md.Art != "" {
		md.Art += "?collection=" + collection.String()
	}
	md.Image = nil
	return md
}

// Prefer exact facts for the TV picker, without making a slow source fail
// the detail page. Completed background probes are visible on later reads.
func (s *Server) probeDetailTracks(ctx context.Context, pr *Request, t *frontend.Title) error {
	if pr == nil || pr.User == nil || s.playback() == nil {
		return nil
	}
	if _, _, exact := s.mediaInfoWithSource(ctx, pr, t); exact {
		return nil
	}
	if prober, ok := s.playback().(frontend.MetadataProber); ok {
		if !pr.detailWaitUntil.IsZero() {
			var cancel context.CancelFunc
			// The probe may use the allowance except for a reserve that
			// version discovery (detailVariantContext) always keeps.
			ctx, cancel = context.WithDeadline(ctx, pr.detailWaitUntil.Add(-detailVariantReserve))
			defer cancel()
		}
		return prober.ProbeMetadata(ctx, pr.User, t.Key, s.clientCapsForKey(pr, t.Key))
	}
	return nil
}

// Disabled warming on Plex Android/iOS permits cached metadata reads only: neither
// the required probe nor version discovery may start a fresh indexer search.
// Other clients retain their existing discovery policy.
func (s *Server) detailSearchAllowed(pr *Request) bool {
	if libraryToolClient(pr) {
		// A monitoring or library tool reading metadata is not a viewer.
		return false
	}
	if !plexMobileOrTVBedrockClient(pr) {
		return true
	}
	c := s.cfg().Cache
	return !c.DisableSpeculation && c.Mode != "off" && c.DetailWarmup != "off"
}

// detailBurst reports a client reading detail pages faster than a person
// could (a library sync such as Tracearr). Such a client gets no detail
// searches or warm-ups; see playback.Manager.DetailBurst.
func (s *Server) detailBurst(pr *Request, key frontend.RatingKey) bool {
	return pr.User != nil && frontend.DetailBurst(pr.User.ID, pr.ClientID, key)
}

// An ordinary single-item read can schedule background preparation. Play
// intent and queue reads have their own probe path.
func (s *Server) scheduleSingleDetailWarm(ctx context.Context, pr *Request, t *frontend.Title) {
	if pr.User == nil || libraryToolClient(pr) || !s.playableTitle(ctx, pr.User, t) {
		return
	}
	if warm, ok := s.playback().(frontend.Prewarmer); ok {
		warm.Prewarm(ctx, pr.User, t.Key, s.clientCapsForKey(pr, t.Key), frontend.PrewarmOptions{
			Reason: frontend.PrewarmDetail, PlayIntent: true, MetadataOnly: true,
		})
	}
}

// Detail-family GETs schedule preparation. Flagged Plex clients retain their
// bounded cached-source probe exception so their first subtitle picker works.
func (s *Server) scheduleDetailWarm(ctx context.Context, pr *Request, t *frontend.Title) {
	if t == nil || pr == nil || pr.User == nil || s.isExpKindKey(t.Key) || !isPlayable(t.Type) || libraryToolClient(pr) {
		return
	}
	// Persisted tracks already describe the selected resume source. Version
	// discovery is scheduled independently; do not reopen that source just
	// because a client refreshed its detail page after a restart.
	if _, _, ok := s.resumedTracks(ctx, pr, t); ok {
		return
	}
	if plexMobileOrTVBedrockClient(pr) || webTrackPickerClient(pr) {
		// These clients build their track picker from the first response.
		s.warmDetail(ctx, pr, t)
		return
	}
	if warm, ok := s.playback().(frontend.Prewarmer); ok {
		warm.Prewarm(ctx, pr.User, t.Key, s.clientCapsForKey(pr, t.Key), frontend.PrewarmOptions{Reason: frontend.PrewarmDetail, PlayIntent: true})
	}
}

func webTrackPickerClient(pr *Request) bool {
	return pr != nil && (browserClient(pr) || strings.EqualFold(pr.Product, "Vela") || strings.EqualFold(pr.Product, "Mave"))
}

func (s *Server) revealDetail(pr *Request, t *frontend.Title) {
	if t == nil || pr == nil || pr.User == nil || s.isExpKindKey(t.Key) || libraryToolClient(pr) {
		return
	}
	switch t.Type {
	case frontend.TypeShow, frontend.TypeSeason, frontend.TypeEpisode:
	default:
		return
	}
	if dr, ok := s.playback().(frontend.DetailRevealer); ok {
		dr.RevealDetail(pr.User, pr.ClientID, t.Key)
	}
}
