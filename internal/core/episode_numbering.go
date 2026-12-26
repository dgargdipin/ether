package core

// EpisodeNumber is a season/episode pair in one numbering system.
type EpisodeNumber struct {
	Season  int `json:"season"`
	Episode int `json:"episode"`
}

// CourMapping describes how an anime season entry in anime-lists maps an
// offset TMDB season episode to its cour (part) and TVDB season/episode.
type CourMapping struct {
	Cour        int
	Episode     int
	TVDBSeason  int
	TVDBEpisode int
}

// EpisodeLayout contains bounded, local canonical facts. A missing episode in
// an incompletely mirrored season is unknown, rather than evidence of absence.
type EpisodeLayout struct {
	Numbers  map[EpisodeNumber]int
	Seasons  map[int]bool
	Complete map[int]bool
}

// EpisodeCrosswalkMatch holds the evidence for one episode in two orders.
type EpisodeCrosswalkMatch struct {
	Safe, Possible               []EpisodeNumber
	Title, AirDate, ExpectedDate string
	Absolute                     int
}

type ReleaseNumbering struct {
	Crosswalk   *EpisodeCrosswalkMatch
	Aliases     []EpisodeNumber
	PackTargets []EpisodeNumber
	// PackTargetsKnown preserves a scene conflict even when no alias survives.
	PackTargetsKnown bool
	// Explicit reports an owner-chosen episode ordering ("group" mode) that
	// should be queried alongside canonical numbering on the initial pass.
	Explicit bool
	// CanonicalOnly is the owner's explicit choice of canonical numbering.
	CanonicalOnly bool
}

// EpisodeAliases returns distinct additional forms, never the canonical form.
func EpisodeAliases(req SearchRequest) []EpisodeNumber {
	var out []EpisodeNumber
	add := func(n EpisodeNumber) {
		if n.Season < 0 || (n.Season == 0 && req.EpisodeCrosswalk == nil) || n.Episode <= 0 || (n.Season == req.Season && n.Episode == req.Episode) {
			return
		}
		for _, prev := range out {
			if prev == n {
				return
			}
		}
		out = append(out, n)
	}
	if req.AltSeason > 0 || req.EpisodeCrosswalk != nil {
		add(EpisodeNumber{req.AltSeason, req.AltEpisode})
	}
	for _, n := range req.ReleaseAliases {
		add(n)
	}
	return out
}

// AliasSearchRequest changes the query's numbers while retaining series IDs.
func AliasSearchRequest(req SearchRequest, n EpisodeNumber) SearchRequest {
	req.Season, req.Episode = n.Season, n.Episode
	req.Daily = false
	req.AltSeason, req.AltEpisode = 0, 0
	req.ReleaseAliases, req.ReleasePackTargets = nil, nil
	req.EpisodeCrosswalk = nil
	req.ReleaseAliasesOnly, req.ReleaseNumberingKnown = false, false
	req.Cour, req.CourEpisode, req.CourTVDBSeason, req.CourTVDBEpisode, req.Anime = 0, 0, 0, 0, false
	return req
}

// EpisodeSearchNumbers lists queries in preference order, with scene first
// when a metadata crosswalk supplied one.
func EpisodeSearchNumbers(req SearchRequest) []EpisodeNumber {
	canonical := EpisodeNumber{req.Season, req.Episode}
	aliases := EpisodeAliases(req)
	if req.ReleaseAliasesOnly {
		return aliases
	}
	if req.EpisodeCrosswalk != nil {
		return append(aliases, canonical)
	}
	return append([]EpisodeNumber{canonical}, aliases...)
}
