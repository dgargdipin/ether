package debrid

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// TorrentResolver fills a torrent release's info hash and magnet (by
// downloading its .torrent when the indexer gave neither). Implemented by
// *newznab.Manager.
type TorrentResolver interface {
	ResolveTorrent(ctx context.Context, r core.Release) (core.Release, error)
}

// Indexer wraps the aggregate indexer: torrent results are kept only while
// a debrid provider is enabled (annotated with cache availability where a
// provider offers a bulk check), and FetchNZB returns a debrid payload for
// torrents while Usenet releases go to the inner indexer unchanged.
//
// A Stremio addon's own HTTP stream links (core.ProtocolHTTP) need no
// debrid account. Without one, a torrent the addon also linked plays
// through that link instead; with cached-only on, links the addon labels
// only as uncached are left out (the label is a hint, never proof: the
// probe in FetchNZB decides). Usenet results are left out while no Usenet
// provider is enabled.
type Indexer struct {
	inner   core.Indexer
	svc     *Service
	flights flight.Group[string, []byte]
	// usenetReady reports whether a Usenet provider is enabled; nil means
	// unknown (no debrid-only source check).
	usenetReady func() bool
	// pluginSources reports whether an enabled plugin source can answer
	// searches. It only keeps MissingSources from calling such a setup
	// empty: plugin sources do not make a Usenet release playable.
	pluginSources         func() bool
	packNamer             PackNamer
	checkUsenetDescriptor func(core.Release, []byte) error
}

var _ core.Indexer = (*Indexer)(nil)

// NewIndexer wraps inner.
func NewIndexer(inner core.Indexer, svc *Service) *Indexer { return &Indexer{inner: inner, svc: svc} }

// SetUsenetReady wires the "is a Usenet provider enabled" check used by
// MissingSources. Call before the indexer is used.
// SetPackNamer sets what reads real file names out of an obfuscated Usenet
// season pack (PAR2) so its wanted episode can be found. Without one, only
// packs with readable file names resolve.
func (x *Indexer) SetPackNamer(n PackNamer) { x.packNamer = n }

// SetUsenetDescriptorCheck installs the playback policy for original NZBs
// before narrowing a pack or probing its obfuscated filenames.
func (x *Indexer) SetUsenetDescriptorCheck(check func(core.Release, []byte) error) {
	x.checkUsenetDescriptor = check
}

func (x *Indexer) SetUsenetReady(fn func() bool) { x.usenetReady = fn }

// SetPluginSources wires the "is a plugin source enabled" check used by
// MissingSources. It does not count as a Usenet provider: a Usenet release
// still needs one to play.
func (x *Indexer) SetPluginSources(fn func() bool) { x.pluginSources = fn }

// sourceInventory is what MissingSources needs from the inner indexer
// (implemented by *newznab.Manager).
type sourceInventory interface {
	MissingSources() error
	HasTorrentIndexer() bool
}

// MissingSources reports core.ErrNoSources when no indexer is enabled, and
// core.ErrNoTorrentSources when debrid is the only way to play (no Usenet
// provider) but no enabled indexer returns torrents.
func (x *Indexer) NativeLocalFileReleases(ctx context.Context, req core.SearchRequest) []core.Release {
	if inner, ok := x.inner.(core.NativeLocalFileIndexer); ok {
		return inner.NativeLocalFileReleases(ctx, req)
	}
	return nil
}

func (x *Indexer) MissingSources() error {
	inv, ok := x.inner.(sourceInventory)
	if !ok {
		return nil
	}
	if err := inv.MissingSources(); err != nil {
		return err
	}
	direct := false
	if sources, ok := x.inner.(interface{ HasDirectSources() bool }); ok {
		direct = sources.HasDirectSources()
	}
	if !direct && x.pluginSources != nil {
		direct = x.pluginSources()
	}
	if !direct && x.usenetReady != nil && !x.usenetReady() && x.svc != nil && x.svc.Enabled() && !inv.HasTorrentIndexer() {
		return core.ErrNoTorrentSources
	}
	return nil
}

// Inner returns the wrapped indexer.
func (x *Indexer) Inner() core.Indexer { return x.inner }

// ResolveTorrent implements TorrentResolver by forwarding to the wrapped
// indexer (for example VODIndexer -> StreamSources -> newznab.Manager ->
// cardigann.Runner), filling a torrent release's info hash, magnet and
// optional .torrent metainfo file list.
func (x *Indexer) ResolveTorrent(ctx context.Context, r core.Release) (core.Release, error) {
	if tr, ok := x.inner.(TorrentResolver); ok {
		return tr.ResolveTorrent(ctx, r)
	}
	if r.InfoHash != "" {
		return r, nil
	}
	return r, fmt.Errorf("debrid: torrent %q has no info hash: %w", r.Name, core.ErrReleaseRejected)
}

// StripLinkAuth forwards credential stripping to the wrapped indexer so
// plugin-facing source candidates do not carry indexer API keys or secrets.
func (x *Indexer) StripLinkAuth(r core.Release) core.Release {
	if s, ok := x.inner.(interface {
		StripLinkAuth(core.Release) core.Release
	}); ok {
		return s.StripLinkAuth(r)
	}
	return r
}

// Name implements core.Indexer.
func (x *Indexer) Name() string { return x.inner.Name() }

// Search implements core.Indexer.
func (x *Indexer) LocalFileReleases(ctx context.Context, req core.SearchRequest) ([]core.Release, bool) {
	if local, ok := x.inner.(core.LocalFileIndexer); ok {
		return local.LocalFileReleases(ctx, req)
	}
	return nil, true
}

func (x *Indexer) MayHaveLocalFile(ctx context.Context, req core.SearchRequest) bool {
	if p, ok := x.inner.(core.LocalFilePresence); ok {
		return p.MayHaveLocalFile(ctx, req)
	}
	_, hasFolders := x.inner.(core.LocalFileIndexer)
	_, hasNative := x.inner.(core.NativeLocalFileIndexer)
	return hasFolders || hasNative
}

func (x *Indexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	// Keep reads inventory once across searches. Skip playback cache probes,
	// list warmups and follow-up pack queries. The resolver owns FinishSearch.
	if core.KeptBackground(ctx) && core.IndexerPurpose(ctx) == core.IndexerPurposeKeep {
		return x.inner.Search(ctx, req)
	}
	return x.SearchWith(ctx, req, nil)
}

// EnabledIndexerStatuses forwards enabled indexer status listing to the
// wrapped indexer.
func (x *Indexer) EnabledIndexerStatuses(status string) []core.IndexerSearchStatus {
	if dir, ok := x.inner.(core.IndexerDirectory); ok {
		return dir.EnabledIndexerStatuses(status)
	}
	return nil
}

// EnabledIndexers forwards enabled indexer listing to the wrapped indexer.
func (x *Indexer) EnabledIndexers() []core.IndexerSearchStatus {
	if dir, ok := x.inner.(core.IndexerDirectory); ok {
		return dir.EnabledIndexers()
	}
	return []core.IndexerSearchStatus{}
}

// SearchWithOptions forwards controlled fan-out options to the wrapped indexer
// and filters results through playable + debrid cache availability. Early
// return and bounded-wait calls avoid adding a blocking post-search CheckCached
// round-trip on top of the caller's wait budget.
func (x *Indexer) SearchWithOptions(ctx context.Context, req core.SearchRequest, opts core.IndexerSearchOptions) (core.IndexerSearchResult, error) {
	csi, ok := x.inner.(core.ControlledSearchIndexer)
	if !ok {
		if opts.FirstResults || opts.MinResults > 0 || opts.WaitTimeout > 0 {
			// A bounded search does not ask of its own: the plain search
			// joins a gather it does not own.
			ctx, _, _ = core.WithSearchGather(ctx)
		}
		started := time.Now()
		rels, err := x.Search(ctx, req)
		if err != nil {
			return core.IndexerSearchResult{}, err
		}
		name := x.Name()
		return core.IndexerSearchResult{
			Releases: rels,
			Indexers: []core.IndexerSearchStatus{{
				IndexerID: name,
				Indexer:   name,
				Status:    core.IndexerStatusAnswered,
				Results:   len(rels),
				MS:        max(int64(0), time.Since(started).Milliseconds()),
			}},
		}, nil
	}
	if publish := opts.ContinueSearch; publish != nil {
		opts.ContinueSearch = func(snapshot func(context.Context) core.IndexerSearchResult) {
			publish(func(pollCtx context.Context) core.IndexerSearchResult {
				return x.filterControlledSearch(pollCtx, snapshot(pollCtx), true)
			})
		}
	}
	ctx, gather, owner := core.WithSearchGather(ctx)
	x.warmAccountLists(ctx, req)
	res, err := csi.SearchWithOptions(ctx, req, opts)
	if err != nil {
		return res, err
	}
	core.NotePrivate(ctx, res.Releases)
	bounded := core.CachedIndexerSearch(ctx) ||
		opts.FirstResults || opts.MinResults > 0 || opts.WaitTimeout > 0 || len(res.Pending) > 0
	var finish func([]core.Release)
	if owner && !bounded {
		finish = func(rels []core.Release) { x.FinishSearch(ctx, req, rels, gather) }
	}
	return x.filterFinishedSearch(ctx, res, bounded, finish), nil
}

func (x *Indexer) filterControlledSearch(ctx context.Context, res core.IndexerSearchResult, bounded bool) core.IndexerSearchResult {
	return x.filterFinishedSearch(ctx, res, bounded, nil)
}

// filterFinishedSearch is filterControlledSearch with finish, when set,
// asking about the kept releases before they are ranked.
func (x *Indexer) filterFinishedSearch(ctx context.Context, res core.IndexerSearchResult, bounded bool, finish func([]core.Release)) core.IndexerSearchResult {
	enabled := x.svc != nil && x.svc.Enabled()
	if enabled {
		x.svc.ApplyHints(ctx, res.Releases)
	}
	var torrents []string
	out := res.Releases[:0:0]
	for _, r := range res.Releases {
		r, ok := x.playable(r)
		if !ok {
			continue
		}
		if r.Protocol == core.ProtocolTorrent && r.InfoHash != "" {
			torrents = append(torrents, r.InfoHash)
		}
		out = append(out, r)
	}
	if len(torrents) == 0 || !enabled || bounded {
		if enabled && len(torrents) > 0 {
			sort.SliceStable(out, func(i, j int) bool {
				ci := out[i].Protocol == core.ProtocolTorrent && x.svc.KnownCached(out[i].InfoHash)
				cj := out[j].Protocol == core.ProtocolTorrent && x.svc.KnownCached(out[j].InfoHash)
				return ci && !cj
			})
		}
		res.Releases = out
		return res
	}
	cached := x.checkAvailability(ctx, torrents)
	kept := out[:0]
	dropUncached := x.svc.Config().CachedOnly
	explain := x.explainUncached(out, cached)
	for _, r := range out {
		if r.Protocol == core.ProtocolTorrent && (dropUncached || r.Private && !r.HasTorrentDownloadSource()) && x.confirmedUncached(ctx, r, cached) {
			if explain == 0 {
				continue
			}
			explain--
		}
		kept = append(kept, r)
	}
	if finish != nil {
		finish(kept)
	}
	x.rankAvailability(kept, cached)
	res.Releases = kept
	return res
}

// Start shared, bounded account reads only as a viewer searches. Matching
// inventory remains advisory and is validated at acquisition.
func (x *Indexer) warmAccountLists(ctx context.Context, req core.SearchRequest) {
	if req.UsenetOnly || x.svc == nil || ctx.Err() != nil {
		return
	}
	warm := !core.CachedIndexerSearch(ctx)
	if warm {
		purpose := core.IndexerPurpose(ctx)
		warm = purpose == core.IndexerPurposeDetail || purpose == core.IndexerPurposePlayback
	}
	if !shadowed(ctx, lane.SiteListWarm, lane.ListWarm, lane.CacheChecked, warm) {
		return
	}
	entries := x.svc.active()
	play := explicitPlay(ctx) && core.IndexerPurpose(ctx) == core.IndexerPurposePlayback
	foreground := 0
	for _, e := range entries {
		now := x.svc.now()
		if e.blocked(now) != nil {
			continue
		}
		if play && foreground < 2 {
			switch p := e.p.(type) {
			case *realDebrid:
				// The normal Find joins this account's recent page. Only
				// Find knows the hash and whether a full scan is needed.
				p.warmRecentForPlay(ctx, e)
				foreground++
				continue
			case *torBox:
				if len(entries) > 1 {
					p.list.warmForPlay(ctx, e, p.opts.Now(), p.loadList)
					foreground++
					continue
				}
			}
		}
		if finder, ok := e.p.(backgroundTorrentFinder); ok {
			finder.findBackground(ctx, "")
		}
	}
}

// SearchWith exposes arrivals from both sources while cache discovery continues.
// The resolver targets and validates speculative torrents before selecting one.
func (x *Indexer) SearchWith(ctx context.Context, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	started := time.Now()
	ctx, gather, owner := core.WithSearchGather(ctx)
	ctx, requests := core.WithSourceRequests(ctx)
	purpose, cacheOnly := core.IndexerPurpose(ctx), core.CachedIndexerSearch(ctx)
	x.warmAccountLists(ctx, req)
	var early *earlyChecks
	if !req.UsenetOnly && !cacheOnly {
		early = x.earlyCacheChecks(ctx, arrived)
	}
	if early != nil {
		defer func() { early.cancel(); early.wg.Wait() }()
	}
	var results []core.Release
	var err error
	playable := func(r core.Release) (core.Release, bool) {
		if req.UsenetOnly {
			return r, r.Protocol == core.ProtocolUsenet && (x.usenetReady == nil || x.usenetReady())
		}
		return x.playable(r)
	}
	emit := func(batch []core.Release) {
		if !req.UsenetOnly {
			x.svc.ApplyHints(ctx, batch)
		}
		var eligible []core.Release
		for _, r := range batch {
			if r, ok := playable(r); ok {
				eligible = append(eligible, r)
			}
		}
		if early != nil {
			early.add(eligible)
		}
		if arrived != nil && len(eligible) > 0 {
			arrived(eligible)
		}
	}
	if streaming, ok := x.inner.(core.StreamingIndexer); ok && (early != nil || arrived != nil) {
		results, err = streaming.SearchWith(ctx, req, emit)
	} else {
		results, err = x.inner.Search(ctx, req)
	}
	searchDuration := time.Since(started)
	var cacheDuration time.Duration
	var hashCount int
	defer func() {
		x.svc.log.Info("source search completed", "purpose", purpose, "cacheOnly", cacheOnly, "indexers", searchDuration,
			"cacheDiscovery", cacheDuration, "torrentHashes", hashCount,
			"results", len(results), "source_joined", requests.Joined(), "source_reused", requests.Reused(), "source_own", requests.Own(), "took", time.Since(started), "success", err == nil)
	}()
	if err != nil {
		return results, err
	}
	core.NotePrivate(ctx, results)
	enabled := !req.UsenetOnly && x.svc.Enabled()
	if enabled {
		x.svc.ApplyHints(ctx, results)
	}
	var torrents []string
	out := results[:0:0]
	for _, r := range results {
		r, ok := playable(r)
		if !ok {
			continue
		}
		if r.Protocol != core.ProtocolTorrent {
			out = append(out, r)
			continue
		}
		if r.InfoHash != "" {
			torrents = append(torrents, r.InfoHash)
		}
		out = append(out, r)
	}
	if len(torrents) == 0 || core.HasIndexerStatusObserver(ctx) {
		return out, nil
	}
	if cacheOnly {
		x.rankAvailability(out, nil)
		return out, nil
	}
	// One bulk availability call per provider that offers it: torrents
	// known to be uncached everywhere are dropped (they would only burn
	// health-check attempts), and known-cached torrents move ahead of
	// unknown ones of equal rank.
	cacheStart := time.Now()
	var cached map[string]bool
	var expired bool
	if early != nil {
		// Most hashes were checked while slower indexers were still
		// searching; only stragglers are checked now.
		cached, expired = early.finish(ctx, torrents)
	} else {
		cached = x.checkAvailability(ctx, torrents)
	}
	cacheDuration, hashCount = time.Since(cacheStart), len(torrents)
	kept := out[:0]
	anyCached := false
	// With cached-only off an uncached torrent is still playable later
	// (playback sends it to download), so it stays, ranked after cached ones.
	dropUncached := x.svc.Config().CachedOnly
	explain := x.explainUncached(out, cached)
	var explained []string // ids kept only to explain a not-cached failure
	var unknown []core.Release
	for _, r := range out {
		if r.Protocol == core.ProtocolTorrent {
			hit, checked := cached[r.InfoHash]
			// Late unknowns must not suppress the season query or claim a
			// release ID before it can return a confirmed match.
			if expired && r.InfoHash != "" && !checked && (dropUncached || r.Private && !r.HasTorrentDownloadSource()) {
				unknown = append(unknown, r)
				continue
			}
			if (dropUncached || r.Private && !r.HasTorrentDownloadSource()) && x.confirmedUncached(ctx, r, cached) {
				if explain == 0 {
					continue
				}
				explain--
				explained = append(explained, r.ID)
			}
			anyCached = anyCached || hit || x.svc.KnownCached(r.InfoHash)
		}
		kept = append(kept, r)
	}
	// When a foreground episode search returned only uncached single-episode
	// torrents (preventing the indexer's own empty-result fallback from querying
	// season packs), search torrent indexers for season packs (Episode = 0) and
	// keep cached packs so older shows whose episodes live only in cached season
	// packs still resolve. Speculative work keeps to the primary query.
	hasPack := false
	for _, r := range kept {
		if r.Info.FullSeason {
			hasPack = true
			break
		}
	}
	if enabled && !anyCached && !hasPack && len(torrents) > 0 && (core.CompleteDetailSearch(ctx) || shadowed(ctx, lane.SiteSeasonPack, lane.SeasonPacks, lane.CacheChecked, !core.SpeculativeIndexerWork(ctx))) && req.Type == core.TypeEpisode && req.Season > 0 && req.Episode > 0 && ctx.Err() == nil {
		packCached, packs := x.searchSeasonPacks(ctx, req)
		for h, ok := range packCached {
			if ok {
				if cached == nil {
					cached = map[string]bool{}
				}
				cached[h] = true
			}
		}
		byID := make(map[string]int, len(kept))
		for i, r := range kept {
			byID[r.ID] = i
		}
		for _, r := range packs {
			if i, seen := byID[r.ID]; seen {
				if packCached[r.InfoHash] && !cached[kept[i].InfoHash] {
					kept[i] = r
				}
				continue
			}
			byID[r.ID] = len(kept)
			kept = append(kept, r)
		}
		if len(explained) > 0 && slices.ContainsFunc(packs, func(r core.Release) bool { return packCached[r.InfoHash] }) {
			// A cached pack plays: nothing is left to explain.
			kept = slices.DeleteFunc(kept, func(r core.Release) bool {
				return !cached[r.InfoHash] && slices.Contains(explained, r.ID)
			})
		}
	}
	if len(unknown) > 0 {
		seenID := make(map[string]bool, len(kept))
		for _, r := range kept {
			seenID[r.ID] = true
		}
		for _, r := range unknown {
			if !seenID[r.ID] {
				kept = append(kept, r)
				seenID[r.ID] = true
			}
		}
	}
	if owner {
		x.FinishSearch(ctx, req, kept, gather)
	}
	x.rankAvailability(kept, cached)
	return kept, nil
}

// checkAvailability retains positive answers from partial batches. Only a
// definitive batch can establish that a torrent is absent everywhere.
func (x *Indexer) checkAvailability(ctx context.Context, hashes []string) map[string]bool {
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cached, definitive := x.svc.CheckCached(cctx, hashes)
	if !definitive {
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			core.NoteSearchIncomplete(ctx)
		}
		for h, hit := range cached {
			if !hit {
				delete(cached, h)
			}
		}
	}
	return cached
}

func (x *Indexer) confirmedUncached(ctx context.Context, r core.Release, cached map[string]bool) bool {
	hit, checked := cached[r.InfoHash]
	return checked && !hit && !x.svc.KnownCached(r.InfoHash) && !x.svc.mayBeZipOnlyCached(ctx, r)
}

func (x *Indexer) rankAvailability(releases []core.Release, cached map[string]bool) {
	rank := func(r core.Release) int {
		if r.Protocol == core.ProtocolTorrent {
			if cached[r.InfoHash] {
				return 0
			}
			if x.svc.KnownCached(r.InfoHash) {
				return 1
			}
			if _, checked := cached[r.InfoHash]; checked {
				return 3
			}
		}
		return 2
	}
	sort.SliceStable(releases, func(i, j int) bool { return rank(releases[i]) < rank(releases[j]) })
}

// keepUncached is how many torrents no provider holds a cached-only search
// keeps when none is cached (the rest are dropped so they do not use up the
// resolver's check budget). Their availability answer is remembered, so each fails as not
// cached at once without an API call, and when nothing else plays the
// player and Releases › History say "not cached" instead of "no release
// found".
const keepUncached = 3

// explainUncached is how many uncached torrents a cached-only search keeps:
// keepUncached when no torrent in it is cached (they are then the reason
// the title cannot play), else none, as before.
func (x *Indexer) explainUncached(rels []core.Release, cached map[string]bool) int {
	for _, r := range rels {
		if r.Protocol == core.ProtocolTorrent && r.InfoHash != "" && (cached[r.InfoHash] || x.svc.KnownCached(r.InfoHash)) {
			return 0
		}
	}
	return keepUncached
}

// QueueDownload sends an uncached torrent release to the owner's debrid
// service to download (cached-only off); see Service.QueueDownload.
func (x *Indexer) QueueDownload(ctx context.Context, r core.Release) ([]byte, error) {
	if r.Protocol != core.ProtocolTorrent || !x.svc.Enabled() {
		return nil, fmt.Errorf("release %q: %w", r.Name, core.ErrNotCached)
	}
	needsDescriptor := r.InfoHash == "" || r.Private && (r.NZBURL != "" || r.TorrentRef != "") && len(r.TorrentData()) == 0
	if needsDescriptor && !x.svc.Config().CachedOnly && !core.IsBackgroundCheck(ctx) {
		if tr, ok := x.inner.(TorrentResolver); ok {
			// Prefer metainfo on the explicit download path. Clear the
			// known identity on the fetch copy so the resolver uses the URL.
			fetch := r
			if r.Private {
				fetch.InfoHash, fetch.MagnetURL = "", ""
				fetch.UseTorrentSource(nil)
			}
			resolved, err := tr.ResolveTorrent(ctx, fetch)
			if hash := normalizeBareHash(r.InfoHash); err == nil && hash != "" && !strings.EqualFold(hash, resolved.InfoHash) {
				err = core.ErrReleaseRejected
			}
			if err == nil {
				if core.HasTorrentTrackers(resolved.TorrentMagnet()) || !core.HasTorrentTrackers(r.TorrentMagnet()) {
					r = resolved
				}
			} else if !core.HasTorrentTrackers(r.TorrentMagnet()) || ctx.Err() != nil {
				return nil, err
			}
		}
	}
	return x.svc.QueueDownload(ctx, r)
}

// UsenetReady reports whether a Usenet provider is set up, so a failure
// can say what Usenet contributed.
func (x *Indexer) UsenetReady() bool { return x.usenetReady == nil || x.usenetReady() }

// playable adapts a search result to what this server can stream, or
// reports false: torrents need an enabled debrid provider (or else play
// through the addon link they came with), Usenet needs a Usenet provider
// (or likewise its addon link),
// and with cached-only on an HTTP link the addon labels only as uncached
// is left out.
func (x *Indexer) playable(r core.Release) (core.Release, bool) {
	switch r.Protocol {
	case core.ProtocolTorrent:
		if x.svc.Enabled() {
			return r, true
		}
		if r.StreamURL == "" {
			return r, false
		}
		r.Protocol = core.ProtocolHTTP
		fallthrough
	case core.ProtocolHTTP:
		if r.StreamURL == "" {
			return r, false
		}
		if x.svc.Config().CachedOnly && r.AddonMarkedUncached() {
			return r, false
		}
		return r, true
	case core.ProtocolUsenet:
		if x.usenetReady == nil || x.usenetReady() {
			return r, true
		}
		// An add-on Usenet stream that also gave its own play link plays
		// through it, as a torrent does without a debrid provider.
		if r.StreamURL == "" {
			return r, false
		}
		r.Protocol = core.ProtocolHTTP
		return r, !x.svc.Config().CachedOnly || !r.AddonMarkedUncached()
	}
	return r, true
}

// searchSeasonPacks queries torrent indexers in inner for season-level
// releases (Episode = 0) and bulk-checks their debrid cache availability.
// Usenet indexers are skipped because non-torrent results are unused here.
func (x *Indexer) searchSeasonPacks(ctx context.Context, req core.SearchRequest) (map[string]bool, []core.Release) {
	ctx = core.WithTorrentOnlySearch(ctx)
	packReq := req
	packReq.Episode = 0
	early := x.earlyCacheChecks(ctx, nil)
	if early != nil {
		defer func() { early.cancel(); early.wg.Wait() }()
	}
	var results []core.Release
	var err error
	if streaming, ok := x.inner.(core.StreamingIndexer); ok && early != nil {
		results, err = streaming.SearchWith(ctx, packReq, early.add)
	} else {
		results, err = x.inner.Search(ctx, packReq)
	}
	core.NotePrivate(ctx, results)
	if err != nil || len(results) == 0 {
		return nil, nil
	}
	x.svc.ApplyHints(ctx, results)
	var hashes []string
	var packs []core.Release
	for _, r := range results {
		if r.Protocol != core.ProtocolTorrent {
			continue
		}
		if r.InfoHash != "" {
			hashes = append(hashes, r.InfoHash)
		}
		packs = append(packs, r)
	}
	if len(packs) == 0 {
		return nil, nil
	}
	var cached map[string]bool
	if len(hashes) > 0 {
		if early != nil {
			cached, _ = early.finish(ctx, hashes)
		} else {
			cached = x.checkAvailability(ctx, hashes)
		}
	}
	kept := packs[:0]
	for _, r := range packs {
		if x.confirmedUncached(ctx, r, cached) {
			continue
		}
		kept = append(kept, r)
	}
	return cached, kept
}

// SearchRescue implements second-pass rescue search through the inner
// indexer, annotating discovered torrent releases with debrid cache status.
func (x *Indexer) SearchRescue(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	rs, ok := x.inner.(core.RescueIndexer)
	if !ok {
		return nil, nil
	}
	ctx, gather, owner := core.WithSearchGather(ctx)
	early := x.earlyCacheChecks(ctx, nil)
	if early != nil {
		defer func() { early.cancel(); early.wg.Wait() }()
	}
	var results []core.Release
	var err error
	if streaming, ok := x.inner.(core.StreamingRescueIndexer); ok && early != nil {
		results, err = streaming.SearchRescueWith(ctx, req, early.add)
	} else {
		results, err = rs.SearchRescue(ctx, req)
	}
	if len(results) == 0 {
		return results, err
	}
	core.NotePrivate(ctx, results)
	enabled := x.svc.Enabled()
	if enabled {
		x.svc.ApplyHints(ctx, results)
	}
	var torrents []string
	out := results[:0:0]
	for _, r := range results {
		r, ok := x.playable(r)
		if !ok {
			continue
		}
		if r.Protocol != core.ProtocolTorrent {
			out = append(out, r)
			continue
		}
		if r.InfoHash != "" {
			torrents = append(torrents, r.InfoHash)
		}
		out = append(out, r)
	}
	if len(torrents) == 0 {
		return out, err
	}
	var cached map[string]bool
	if early != nil {
		cached, _ = early.finish(ctx, torrents)
	} else {
		cached = x.checkAvailability(ctx, torrents)
	}
	kept := out[:0]
	dropUncached := x.svc.Config().CachedOnly
	explain := x.explainUncached(out, cached)
	for _, r := range out {
		if r.Protocol == core.ProtocolTorrent && (dropUncached || r.Private && !r.HasTorrentDownloadSource()) && x.confirmedUncached(ctx, r, cached) {
			if explain == 0 {
				continue
			}
			explain--
		}
		kept = append(kept, r)
	}
	if owner {
		x.FinishSearch(ctx, req, kept, gather)
	}
	x.rankAvailability(kept, cached)
	return kept, err
}

// FinishSearch is the search-time cache-hint ask for one completed logical
// title search, made once by the search that owns gather, before its
// results are ranked; streaming arrivals and continuation polls never ask.
// A search that ran to its end asks about what it received even when an
// indexer did not answer or the cache-check window expired. A gather
// missing part of the search (an early Play start, another search's shared
// indexer answer), or a purpose that does not ask
// (searchHintsAllowed), asks nothing. It does not wait: the ask
// runs in the background (AskSearchCacheHints) and its hints are seen by
// later reads.
func (x *Indexer) FinishSearch(ctx context.Context, req core.SearchRequest, rels []core.Release, gather *core.SearchGather) {
	if req.UsenetOnly || x.svc == nil || gather.Incomplete() {
		return
	}
	if !searchHintsAllowed(ctx) {
		return
	}
	x.svc.AskSearchCacheHints(ctx, rels, searchHintKey(req))
}

// searchHintKey names the title (and episode) a search asks about.
func searchHintKey(req core.SearchRequest) string {
	key := fmt.Sprintf("%s|%v|%s|%d|%d|%d", req.Type, req.IDs, strings.ToLower(req.Title), req.Year, req.Season, req.Episode)
	if req.ManualQuery != "" {
		key += fmt.Sprintf("|manual:%q", req.ManualQuery)
	}
	return key
}

type originalUsenetCheckKey struct{}

// WithOriginalUsenetCheck adds request-scoped playback policy for the
// descriptor before any target-specific selection or article reads.
func WithOriginalUsenetCheck(ctx context.Context, check func(context.Context, core.Release, []byte) error) context.Context {
	return context.WithValue(ctx, originalUsenetCheckKey{}, check)
}

// FetchNZB implements core.Indexer. For a torrent it returns the debrid
// payload of the release's main video file (or the wanted episode of a
// season pack); for anything else, the inner indexer's NZB.
func (x *Indexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	if r.ExecutablePayload || releaseparse.HasExecutableName(r) {
		return nil, core.ErrNotMediaFile
	}
	if r.Protocol == core.ProtocolHTTP {
		return x.svc.DirectPayload(ctx, r)
	}
	if r.Protocol != core.ProtocolTorrent {
		if r.Protocol == core.ProtocolUsenet && x.usenetReady != nil && !x.usenetReady() {
			return nil, fmt.Errorf("usenet release %q: %w", r.Name, core.ErrNotAvailable)
		}
		data, err := x.inner.FetchNZB(ctx, r)
		if err != nil || r.Target == nil {
			return data, err
		}
		if x.checkUsenetDescriptor != nil && !core.IsOwnerPinnedRelease(ctx, r.ID) {
			if err := x.checkUsenetDescriptor(r, data); err != nil {
				return nil, err
			}
		}
		if check, _ := ctx.Value(originalUsenetCheckKey{}).(func(context.Context, core.Release, []byte) error); check != nil {
			if err := check(ctx, r, data); err != nil {
				return nil, err
			}
		}
		if r.UsenetEpisodePack() {
			// A Usenet season or range pack plays as its wanted episode's files only.
			return x.episodeNZB(ctx, r, data)
		}
		if r.Target.AllowNonVideo && (r.Target.FileIndex != nil || r.Target.ExactFile != "" ||
			r.Target.Member != "" || r.Target.MemberIndex != nil || nzb.IsNonVideoMIME(r.Target.MIME)) {
			// A plugin targeted a non-video file, archive member, or media MIME:
			// narrow to an explicit file when named and carry non-video metadata
			// into the stream engine.
			out, err := EpisodeNZB(data, r.Target)
			if errors.Is(err, core.ErrWrongContent) && r.Target.ExactFile != "" && x.packNamer != nil && NeedsExactFileNaming(data, r.Target) {
				named, nerr := x.packNamer.NameFiles(ctx, r.ID, data)
				if nerr != nil {
					return nil, nerr
				}
				return EpisodeNZB(named, r.Target)
			}
			return out, err
		}
		if len(r.Target.MovieTitles) > 0 || len(r.Target.WantedLanguages) > 0 {
			if out, merr := EpisodeNZB(data, r.Target); merr == nil {
				return out, nil
			}
		}
		return data, nil
	}
	if !x.svc.Enabled() {
		return nil, fmt.Errorf("torrent release %q: %w", r.Name, ErrNoProvider)
	}
	return x.fetchTorrent(ctx, r)
}

// SourceCooldown checks account admission without fetching a release.
func (x *Indexer) SourceCooldown(ctx context.Context, r core.Release) error {
	if r.Protocol == core.ProtocolTorrent {
		return allAccountsCoolingDown(ctx, x.svc.active())
	}
	if inspector, ok := x.inner.(interface {
		SourceCooldown(context.Context, core.Release) error
	}); ok {
		return inspector.SourceCooldown(ctx, r)
	}
	return nil
}

func (x *Indexer) fetchTorrentOnce(ctx context.Context, r core.Release) (data []byte, err error) {
	started := time.Now()
	var descriptor, provider time.Duration
	reused := false
	defer func() {
		if core.SourceRetryAt(err).IsZero() {
			x.svc.log.Info("debrid payload prepared", "release", r.ID, "reused", reused,
				"descriptor", descriptor, "provider", provider, "took", time.Since(started), "success", err == nil)
		}
	}()
	if err := x.svc.UnreachableRelease(r); err != nil {
		return nil, err
	}
	if p, ok := x.svc.reusablePayload(ctx, r); ok {
		reused = true
		return p.Encode(), nil
	}
	if err := allAccountsCoolingDown(ctx, x.svc.active()); err != nil {
		return nil, err
	}
	if r.InfoHash == "" {
		tr, ok := x.inner.(TorrentResolver)
		if !ok {
			return nil, fmt.Errorf("debrid: torrent %q has no info hash: %w", r.Name, core.ErrReleaseRejected)
		}
		phase := time.Now()
		descriptorCtx := ctx
		cancel := func() {}
		quick := quickTorrentDescriptors(ctx)
		if quick {
			descriptorCtx, cancel = context.WithTimeout(ctx, quickTorrentDescriptorBudget)
		}
		resolved, err := tr.ResolveTorrent(descriptorCtx, r)
		deferred := quick && err != nil && ctx.Err() == nil && descriptorCtx.Err() == context.DeadlineExceeded
		cancel()
		descriptor = time.Since(phase)
		if deferred {
			return nil, errors.Join(ErrTorrentDescriptorDeferred, err)
		}
		if err != nil {
			return nil, err
		}
		if resolved.FileCount < r.FileCount {
			resolved.FileCount = r.FileCount
		}
		r = resolved
	}
	phase := time.Now()
	data, err = x.svc.Acquire(ctx, r)
	provider = time.Since(phase)
	return data, err
}

// earlyChecks runs debrid cache checks per indexer as results arrive.
type earlyChecks struct {
	x        *Indexer
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	wg       sync.WaitGroup
	asked    map[string]bool
	cached   map[string]bool
	byHash   map[string][]core.Release
	onCached func([]core.Release)
	pending  []string
	running  bool
	expired  bool // the deadline interrupted an availability batch
}

func (x *Indexer) earlyCacheChecks(ctx context.Context, onCached func([]core.Release)) *earlyChecks {
	if !x.svc.Enabled() {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	return &earlyChecks{
		x:        x,
		ctx:      cctx,
		cancel:   cancel,
		asked:    map[string]bool{},
		cached:   map[string]bool{},
		byHash:   map[string][]core.Release{},
		onCached: onCached,
	}
}

// add starts a cache check for the torrent hashes in one indexer's results.
func (e *earlyChecks) add(rs []core.Release) {
	e.mu.Lock()
	for _, r := range rs {
		if r.Protocol == core.ProtocolTorrent && r.InfoHash != "" {
			if r.ID != "" {
				e.byHash[r.InfoHash] = append(e.byHash[r.InfoHash], r)
			}
			if !e.asked[r.InfoHash] {
				e.asked[r.InfoHash] = true
				e.pending = append(e.pending, r.InfoHash)
			}
		}
	}
	if len(e.pending) == 0 || e.running || e.ctx.Err() != nil {
		e.mu.Unlock()
		return
	}
	e.running = true
	e.wg.Add(1)
	e.mu.Unlock()
	go func() {
		defer e.wg.Done()
		for {
			// Streaming feeds emit individual items. Coalesce those into bulk
			// provider calls, with one bounded consumer rather than one HTTP
			// request goroutine for every torrent in a large feed.
			timer := time.NewTimer(20 * time.Millisecond)
			select {
			case <-e.ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
			e.mu.Lock()
			if e.ctx.Err() != nil || len(e.pending) == 0 {
				e.running = false
				e.mu.Unlock()
				return
			}
			hashes := e.pending
			e.pending = nil
			e.mu.Unlock()
			cached, definitive := e.checkProviders(hashes)
			e.mu.Lock()
			for h, ok := range cached {
				if ok || definitive {
					e.cached[h] = ok
				}
			}
			e.expired = e.expired || (!definitive && errors.Is(e.ctx.Err(), context.DeadlineExceeded))
			done := len(e.pending) == 0
			if done {
				e.running = false
			}
			e.mu.Unlock()
			if done {
				return
			}
		}
	}()
}

// Report each provider's positive answers as it returns. Only the final
// aggregate can confirm a miss. A slow provider must not serialize the
// other providers' bulk checks or hold up an already cached candidate.
func (e *earlyChecks) checkProviders(hashes []string) (map[string]bool, bool) {
	providers := e.x.svc.active()
	type answer struct {
		cached     map[string]bool
		definitive bool
	}
	answers := make([]answer, len(providers))
	workers := min(providerParallel, len(providers))
	var wg sync.WaitGroup
	var publish sync.Mutex
	for worker := range workers {
		wg.Go(func() {
			for i := worker; i < len(providers) && e.ctx.Err() == nil; i += workers {
				hits, _, definitive := e.x.svc.checkCachedProviders(e.ctx, hashes, false, providers[i:i+1])
				answers[i] = answer{hits, definitive}
				publish.Lock()
				e.publishCached(hits)
				publish.Unlock()
			}
		})
	}
	wg.Wait()
	cached := make(map[string]bool, len(hashes))
	definitive := len(providers) > 0
	for _, answer := range answers {
		definitive = definitive && answer.definitive
		for hash, hit := range answer.cached {
			cached[hash] = cached[hash] || hit
		}
	}
	return cached, definitive
}

func (e *earlyChecks) publishCached(hits map[string]bool) {
	if e.onCached == nil {
		return
	}
	e.mu.Lock()
	var releases []core.Release
	for hash, hit := range hits {
		if hit && !e.cached[hash] {
			e.cached[hash] = true
			releases = append(releases, e.byHash[hash]...)
		}
	}
	e.mu.Unlock()
	if len(releases) > 0 {
		e.onCached(releases)
	}
}

// finish returns verdicts for completed checks. Hashes without a verdict
// stay unknown, including hashes that arrived after the discovery window.
func (e *earlyChecks) finish(ctx context.Context, hashes []string) (map[string]bool, bool) {
	defer e.cancel()
	e.add(hashOnly(hashes))
	e.wg.Wait()
	e.mu.Lock()
	defer e.mu.Unlock()
	expired := e.expired || (len(e.pending) > 0 && errors.Is(e.ctx.Err(), context.DeadlineExceeded))
	if expired {
		core.NoteSearchIncomplete(ctx)
	}
	return e.cached, expired
}

func hashOnly(hashes []string) []core.Release {
	out := make([]core.Release, len(hashes))
	for i, h := range hashes {
		out[i] = core.Release{Protocol: core.ProtocolTorrent, InfoHash: h}
	}
	return out
}

// RecentSourceThroughput returns the best eligible account's configured or
// observed rate in bytes per second for ranking. An unknown account rate
// leaves the estimate unknown.
func (x *Indexer) RecentSourceThroughput(r core.Release) float64 {
	if x.svc == nil || r.Protocol != core.ProtocolTorrent {
		return 0
	}
	var best float64
	now := x.svc.now()
	for _, e := range x.svc.active() {
		cfg := e.config()
		if len(r.DebridCached) > 0 && !slices.Contains(r.DebridCached, cfg.Kind) {
			continue
		}
		if cfg.ThroughputMbps > 0 {
			best = max(best, float64(cfg.ThroughputMbps)*1e6/8)
			continue
		}
		e.mu.Lock()
		rate := e.stats.Latency.recentThroughput(now)
		e.mu.Unlock()
		if rate <= 0 {
			return 0
		}
		best = max(best, rate)
	}
	return best
}
