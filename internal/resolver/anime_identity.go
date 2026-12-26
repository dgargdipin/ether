package resolver

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func animeTitleKey(name string) string {
	return releaseparse.NormalizeTitle(animeWidth.Replace(name))
}

type animeNameOwner struct {
	name   string
	target bool
	other  bool
	shared bool
}

// Index whole names by owner. A name used by both the target and a sibling
// proves the show, but cannot distinguish which entry supplied the numbering.
func animeTitleSpan(entries, targets []animemap.Entry, base, opening []string) func(string) (int, bool, string) {
	owners := map[string]animeNameOwner{}
	for _, e := range entries {
		isTarget := slices.ContainsFunc(targets, func(t animemap.Entry) bool {
			return e.Season == t.Season && e.Offset == t.Offset && e.Kind == t.Kind && sharedID(e.IDs, t.IDs)
		})
		for _, name := range e.Names {
			key := animeTitleKey(name)
			if key == "" || releaseparse.TitleTooGeneric(name) || isGenericSeasonLabel("season "+identityWords(name)) {
				continue
			}
			owner := owners[key]
			owner.name = name
			owner.target = owner.target || isTarget
			owner.other = owner.other || !isTarget
			// An unmapped season or offset cannot establish a TV span.
			owner.shared = owner.shared || episodic(e) && (e.Season < 0 || e.Offset < 0)
			owners[key] = owner
		}
	}
	for _, name := range slices.Concat(base, opening) {
		key := animeTitleKey(name)
		owner := owners[key]
		owner.shared = true
		owners[key] = owner
	}
	return func(name string) (int, bool, string) {
		owner := owners[animeTitleKey(name)]
		if owner.other && !owner.target && !owner.shared {
			return 0, false, owner.name
		}
		return targets[0].Offset, owner.target && !owner.other && !owner.shared, ""
	}
}

func (s *Service) animeHashMatcher(entries, targets []animemap.Entry) func(context.Context, string) (bool, bool) {
	ids := make(map[int64]bool)
	for _, e := range entries {
		if id := e.IDs[animemap.AniList]; id > 0 {
			ids[id] = false
		}
	}
	for _, e := range targets {
		if id := e.IDs[animemap.AniList]; id > 0 {
			ids[id] = true
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var mu sync.Mutex
	var hashes map[string]bool
	return func(ctx context.Context, hash string) (bool, bool) {
		mu.Lock()
		defer mu.Unlock()
		if hashes == nil {
			loaded := make(map[string]bool)
			now := s.now()
			for id, target := range ids {
				entry := s.cachedSeaDexEntry(ctx, id, now)
				if entry == nil {
					if core.KeepWork(ctx) {
						core.NoteKeepEvidenceGap(ctx)
						if !core.LocalResponse(ctx) {
							s.enqueueSeaDexJob(true, seaDexJob{dedupKey: "a:" + strconv.FormatInt(id, 10), alID: id})
						}
					}
					continue
				}
				for h := range entry.bestHashes {
					loaded[h] = loaded[h] || target
				}
				for h := range entry.altHashes {
					loaded[h] = loaded[h] || target
				}
			}
			if ctx.Err() != nil {
				return false, false
			}
			hashes = loaded
		}
		target, found := hashes[hash]
		return target, found && !target
	}
}

type animeReleaseIdentity struct {
	info        core.ReleaseInfo
	title       string
	match       bool
	sibling     string
	extra       bool
	hash        bool
	fileEpisode int
}

func identifyAnimeRelease(ctx context.Context, rel core.Release, req core.SearchRequest) animeReleaseIdentity {
	names := req.AnimeNames()
	hashMatch := false
	if names != nil && names.Hash != nil {
		if hash := releaseHashForSeaDex(rel); hash != "" {
			var foreign bool
			hashMatch, foreign = names.Hash(ctx, hash)
			if foreign {
				return animeReleaseIdentity{info: rel.Info, hash: hashMatch, sibling: "SeaDex"}
			}
		}
	}
	return identifyAnimeReleaseName(rel, req, hashMatch)
}

// identifyAnimeReleaseName checks the release names and numbering without a lookup.
func identifyAnimeReleaseName(rel core.Release, req core.SearchRequest, hashMatch bool) animeReleaseIdentity {
	out := animeReleaseIdentity{info: rel.Info, hash: hashMatch}
	names := req.AnimeNames()
	if names == nil {
		return out
	}
	out.match, out.sibling = names.Match(rel.Info, req)
	stem := rel.Info.Title
	check := func(info core.ReleaseInfo) {
		if _, foreign := names.Match(info, req); foreign != "" {
			out.sibling = foreign
		}
	}
	// The shared parser may have chosen the file name over the torrent
	// title, or consumed a title suffix such as "Part 2" as numbering.
	for _, raw := range []string{rel.Name, rel.TorrentName, rel.FileName} {
		if raw == "" {
			continue
		}
		if raw != rel.Name || rel.FileName != "" || rel.TorrentName != "" {
			check(releaseparse.Parse(raw))
		}
		info, found, extra := readAnimeEpisode(raw, names.Known)
		if extra {
			out.extra = true
		}
		if !found {
			continue
		}
		check(info)
		_, target, _ := names.Span(info.Title)
		if target {
			stem = info.Title
		}
		if raw == rel.Name && (!out.match || !animeHasNumber(out.info)) {
			if match, _ := names.Match(info, req); match {
				out.match, out.info.Title = true, info.Title
				if !animeHasNumber(out.info) {
					out.info.Seasons, out.info.Episodes = info.Seasons, info.Episodes
					out.info.AbsoluteEpisodes, out.info.FullSeason = info.AbsoluteEpisodes, info.FullSeason
				}
				stem = info.Title
			}
		}
	}
	if out.match && out.sibling == "" {
		out.title = stem
	}
	if out.hash {
		out.match, out.sibling = true, ""
	}
	_, target, _ := names.Span(stem)
	if out.match && (target || out.hash) {
		out.applyAnimeOffset(req, names.Offset)
	}
	if out.match && out.info.FullSeason && len(out.info.Seasons) == 0 && len(out.info.Episodes) > 0 {
		// A bare batch range may count across the whole show. Let a
		// verified absolute coordinate select its file.
		if out.fileEpisode == 0 && !slices.Contains(out.info.Episodes, req.Episode) &&
			req.AbsoluteEpisode > 0 && slices.Contains(out.info.Episodes, req.AbsoluteEpisode) {
			out.fileEpisode = req.AbsoluteEpisode
		}
	}
	return out
}

func animeHasNumber(info core.ReleaseInfo) bool {
	return len(info.Episodes)+len(info.AbsoluteEpisodes) > 0 || info.FullSeason || info.AirDate != ""
}

// A distinctive entry name permits local numbering when the release gives
// no explicit season. Keep canonical or verified absolute numbering when it
// already covers the episode. Explicit S/E labels use the normal matcher.
func (a *animeReleaseIdentity) applyAnimeOffset(req core.SearchRequest, offset int) {
	i := &a.info
	if len(i.Seasons) != 0 || i.Cour > 0 {
		return
	}
	local := req.Episode - offset
	if i.FullSeason {
		if local > 0 && len(i.Episodes) > 0 && slices.Max(i.Episodes) <= offset &&
			(req.AbsoluteEpisode <= 0 || !slices.Contains(i.Episodes, req.AbsoluteEpisode)) && slices.Contains(i.Episodes, local) {
			a.fileEpisode = local
		}
		return
	}
	if episodeMatchesRequest(*i, req) {
		return
	}
	// The shared parser calls dash-number releases absolute. A distinctive
	// later-season name also permits season numbering below that season's
	// known absolute start, or when there is no absolute count to contradict it.
	if slices.Contains(i.AbsoluteEpisodes, req.Episode) &&
		(req.AbsoluteEpisode <= 0 || req.Episode <= req.AbsoluteEpisode-req.Episode) {
		a.fileEpisode = req.Episode
		return
	}
	// A bare number below the entry's start cannot be its season count.
	if local > 0 && local <= offset &&
		(slices.Contains(i.Episodes, local) || slices.Contains(i.AbsoluteEpisodes, local)) {
		a.fileEpisode = local
	}
}

func animeTitleStem(raw string) string {
	raw = strings.TrimSpace(raw)
	for strings.HasPrefix(raw, "[") {
		end := strings.IndexByte(raw, ']')
		if end < 0 {
			break
		}
		raw = strings.TrimSpace(raw[end+1:])
	}
	return raw
}

func (a animeReleaseIdentity) targetRelease(rel core.Release, req core.SearchRequest) core.Release {
	if a.fileEpisode == 0 || req.EpisodeCrosswalk != nil {
		return withSeasonShowTitle(withTarget(rel, req), req, a.title)
	}
	if rel.Info.FullSeason {
		// The standard target builder checks a pack's range in season
		// coordinates. Supply that coordinate while deriving its target.
		rel.Info.Seasons, rel.Info.Episodes = []int{req.Season}, []int{req.Episode}
	}
	rel = withTarget(rel, req)
	rel.Info = a.info
	if rel.Target != nil {
		target := *rel.Target
		target.Season, target.Episode = req.Season, a.fileEpisode
		target.CanonicalSeason, target.CanonicalEpisode = req.Season, req.Episode
		target.Cour, target.CourEpisode, target.AbsoluteEpisode = 0, 0, a.fileEpisode
		target.Aliases = nil
		rel.Target = &target
		if target.PackID != "" {
			rel.ID = core.TargetReleaseID(target.PackID, target)
		}
	}
	return withSeasonShowTitle(rel, req, a.title)
}
