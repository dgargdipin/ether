package identify

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// index holds one Identify call's view of a root.
type index struct {
	opts        Options
	entries     []Entry // normalised
	byDir       map[string][]Entry
	videoStems  map[string]map[string]bool // dir -> lowercased video stems in dir
	nfoByDir    map[string][]Entry
	nfoCache    map[string]nfoData
	searchCache map[searchKey][]Candidate
	subsByKey   map[string][]Sidecar // dir + "\x00" + lower video stem -> sidecars
	subsFolder  map[string][]subFile // dir of a Subs folder's parent -> files inside
}

type subFile struct {
	rel      string
	subDir   string // "" for Subs/file, else the Subs/<episode>/ component
	nameStem string
}

func newIndex(entries []Entry, opts Options) *index {
	ix := &index{
		opts:        opts,
		byDir:       map[string][]Entry{},
		videoStems:  map[string]map[string]bool{},
		nfoByDir:    map[string][]Entry{},
		nfoCache:    map[string]nfoData{},
		searchCache: map[searchKey][]Candidate{},
		subsByKey:   map[string][]Sidecar{},
		subsFolder:  map[string][]subFile{},
	}
	if ix.opts.Arr == nil {
		ix.opts.Arr = map[string]ArrInfo{}
	} else {
		// Normalise Arr keys the same way as paths.
		norm := make(map[string]ArrInfo, len(ix.opts.Arr))
		for k, v := range ix.opts.Arr {
			norm[normalizePath(k)] = v
		}
		ix.opts.Arr = norm
	}
	for _, e := range entries {
		e.RelPath = normalizePath(e.RelPath)
		dir := dirOf(e.RelPath)
		ix.entries = append(ix.entries, e)
		ix.byDir[dir] = append(ix.byDir[dir], e)
		if e.Kind == KindVideo || e.Kind == KindStrm || e.Kind == KindDisc {
			if ix.videoStems[dir] == nil {
				ix.videoStems[dir] = map[string]bool{}
			}
			ix.videoStems[dir][strings.ToLower(stemOf(baseOf(e.RelPath)))] = true
		}
		if e.Kind == KindNFO || extOf(baseOf(e.RelPath)) == "nfo" {
			ix.nfoByDir[dir] = append(ix.nfoByDir[dir], e)
		}
	}
	ix.indexSubtitles()
	return ix
}

func (ix *index) indexSubtitles() {
	for _, e := range ix.entries {
		if !isSubtitleFile(e.RelPath, e.Kind) || extOf(baseOf(e.RelPath)) == "idx" {
			continue
		}
		dir := dirOf(e.RelPath)
		comps := splitPath(dir)
		// Subs/, Subtitles/, Sub/ folders: the videos live one level up;
		// scene packs add one more level named after the episode stem.
		if len(comps) > 0 && IsSubtitleFolder(comps[len(comps)-1]) {
			parent := strings.Join(comps[:len(comps)-1], "/")
			ix.subsFolder[parent] = append(ix.subsFolder[parent], subFile{rel: e.RelPath, nameStem: stemOf(baseOf(e.RelPath))})
			continue
		}
		if len(comps) > 1 && IsSubtitleFolder(comps[len(comps)-2]) {
			parent := strings.Join(comps[:len(comps)-2], "/")
			ix.subsFolder[parent] = append(ix.subsFolder[parent], subFile{
				rel: e.RelPath, subDir: comps[len(comps)-1], nameStem: stemOf(baseOf(e.RelPath)),
			})
			continue
		}
		base := subtitleBase(e.RelPath, ix.videoStems[dir])
		key := dir + "\x00" + strings.ToLower(base)
		ix.subsByKey[key] = append(ix.subsByKey[key], parseSubtitleName(e.RelPath, base))
	}
}

// IsSubtitleFolder reports whether a directory name is used for sidecar subtitles.
func IsSubtitleFolder(c string) bool {
	switch strings.ToLower(c) {
	case "subs", "sub", "subtitles", "subtitle":
		return true
	}
	return false
}

// sidecarsFor returns the subtitles belonging to one video entry.
func (ix *index) sidecarsFor(rel string) []Sidecar {
	dir := dirOf(rel)
	stem := stemOf(baseOf(rel))
	var out []Sidecar
	out = append(out, ix.subsByKey[dir+"\x00"+strings.ToLower(stem)]...)
	for _, sf := range ix.subsFolder[dir] {
		if sf.subDir != "" {
			// Subs/<episode name>/2_English.srt
			if strings.EqualFold(stemOf(sf.subDir), stem) || strings.EqualFold(sf.subDir, baseOf(rel)) {
				out = append(out, parseSubtitleName(sf.rel, ""))
			}
			continue
		}
		if strings.EqualFold(subtitleBase(sf.rel, ix.videoStems[dir]), stem) {
			out = append(out, parseSubtitleName(sf.rel, stem))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RelPath < out[j].RelPath })
	return out
}

// item is one unit to identify: a single video/disc, or a stacked set.
type item struct {
	rel     string // representative (first part)
	parts   []string
	disc    bool
	modTime time.Time // representative entry's change time, when known
}

func idsConflict(a, b IDs) bool {
	if a.TMDB != 0 && b.TMDB != 0 && a.TMDB != b.TMDB {
		return true
	}
	if a.IMDB != "" && b.IMDB != "" && a.IMDB != b.IMDB {
		return true
	}
	if a.TVDB != 0 && b.TVDB != 0 && a.TVDB != b.TVDB {
		return true
	}
	if a.AniDB != 0 && b.AniDB != 0 && a.AniDB != b.AniDB {
		return true
	}
	return false
}

func (ix *index) explicitIDsForFile(rel string) IDs {
	if arr, ok := ix.opts.Arr[rel]; ok && !arr.IDs.empty() {
		return arr.IDs
	}
	return parseIDTags(baseOf(rel))
}

func (ix *index) collectItems() []item {
	type partEntry struct {
		rel string
		num int
		mt  time.Time
	}
	type group struct {
		parts  []partEntry
		disc   bool
		isPart bool
	}
	groups := map[string]*group{}
	var order []string
	add := func(key string, e Entry, num int, disc, isPart bool) {
		g, ok := groups[key]
		if !ok {
			g = &group{disc: disc, isPart: isPart}
			groups[key] = g
			order = append(order, key)
		}
		g.parts = append(g.parts, partEntry{rel: e.RelPath, num: num, mt: e.ModTime})
	}
	for _, e := range ix.entries {
		switch e.Kind {
		case KindDisc:
			add("disc\x00"+e.RelPath, e, 0, true, false)
		case KindVideo, KindStrm:
			if key, num, ok := StackPart(e.RelPath); ok && !ix.opts.PersonalOnly {
				add("part\x00"+key, e, num, false, true)
			} else {
				add("one\x00"+e.RelPath, e, 0, false, false)
			}
		}
	}
	// Keep candidate groups with gaps or mixed kinds together so playback can
	// withhold them until all parts are available.
	canGroup := func(parts []partEntry) bool {
		if len(parts) < 2 || parts[0].num != 1 {
			return false
		}
		var groupIDs IDs
		for i, p := range parts {
			if i > 0 && p.num == parts[i-1].num {
				return false
			}
			ids := ix.explicitIDsForFile(p.rel)
			if !ids.empty() {
				if idsConflict(groupIDs, ids) {
					return false
				}
				groupIDs.merge(ids)
			}
		}
		return true
	}
	var items []item
	for _, key := range order {
		g := groups[key]
		sort.Slice(g.parts, func(i, j int) bool {
			if g.parts[i].num != g.parts[j].num {
				return g.parts[i].num < g.parts[j].num
			}
			return g.parts[i].rel < g.parts[j].rel
		})
		if g.isPart && len(g.parts) > 1 {
			if !canGroup(g.parts) {
				for _, p := range g.parts {
					items = append(items, item{rel: p.rel, disc: g.disc, modTime: p.mt})
				}
				continue
			}
			it := item{rel: g.parts[0].rel, disc: g.disc, modTime: g.parts[0].mt}
			for _, p := range g.parts {
				it.parts = append(it.parts, p.rel)
			}
			items = append(items, it)
			continue
		}
		// A "part" group with a single file is just that file (a film
		// genuinely named "… Part 1" with no Part 2 next to it).
		items = append(items, item{rel: g.parts[0].rel, disc: g.disc, modTime: g.parts[0].mt})
	}
	return items
}

// folderContext describes the folders above an item.
type folderContext struct {
	dirComps     []string // components of the item's directory
	season       int      // -1 when no season folder
	seasonAt     int      // index of the season component, -1
	seasonBare   bool     // true when season came from a bare 1-2 digit folder ("01")
	titleFolder  string   // relpath of the title folder ("" = root)
	titleName    string   // parsed title text of that folder
	titleYear    int
	extraType    string // set when inside an extras folder
	extraOwnerAt int    // index of the extras component, -1
}

func (fc *folderContext) computeTitleFolder() {
	comps := fc.dirComps
	titleAt := len(comps) - 1
	if fc.extraOwnerAt >= 0 {
		titleAt = fc.extraOwnerAt - 1
	} else if fc.seasonAt >= 0 {
		titleAt = fc.seasonAt - 1
	}
	if titleAt >= 0 {
		fc.titleFolder = strings.Join(comps[:titleAt+1], "/")
		fc.titleName, fc.titleYear = titleYearFromName(comps[titleAt])
	} else {
		fc.titleFolder = ""
		fc.titleName, fc.titleYear = "", 0
	}
}

func contextFor(rel string, disc bool) folderContext {
	fc := folderContext{season: -1, seasonAt: -1, extraOwnerAt: -1}
	comps := splitPath(dirOf(rel))
	if disc {
		// A disc entry's relpath is the disc folder itself; its own
		// name joins the context unless it is just BDMV/VIDEO_TS.
		name := baseOf(rel)
		upper := strings.ToUpper(name)
		if upper != "BDMV" && upper != "VIDEO_TS" && !strings.HasSuffix(strings.ToLower(name), ".iso") {
			comps = append(comps, name)
		}
		// .iso files are files: the relpath's dir alone is the context.
	}
	fc.dirComps = comps
	for i, c := range comps {
		if et, ok := extrasFolders[strings.ToLower(c)]; ok && i == len(comps)-1 {
			fc.extraType = et
			fc.extraOwnerAt = i
		}
		if s, ok, bare := seasonFolderOf(c, i); ok {
			fc.season, fc.seasonAt, fc.seasonBare = s, i, bare
		}
	}
	// Title folder: above the season folder when there is one, above
	// the extras folder for extras, else the item's own folder.
	fc.computeTitleFolder()
	return fc
}

func (ix *index) hasTVShowNFO(dir string) bool {
	for _, e := range ix.nfoByDir[dir] {
		if strings.EqualFold(baseOf(e.RelPath), "tvshow.nfo") {
			return true
		}
	}
	return false
}

// ParseEpisodeCoordinates reads numbered episodes using the same path rules
// as Identify. Dates and absolute numbers need a catalogue mapping first.
func ParseEpisodeCoordinates(rel string, disc, stacked bool) (season int, episodes []int, recognized bool) {
	parsed, _, _ := parseItemName(normalizePath(rel), disc, stacked, nil)
	if parsed.Season < 0 || len(parsed.Episodes) == 0 {
		return -1, nil, false
	}
	for _, episode := range parsed.Episodes {
		if episode <= 0 {
			return -1, nil, false
		}
	}
	return parsed.Season, parsed.Episodes, true
}

func parseItemName(rel string, disc, stacked bool, hasTVShowNFO func(string) bool) (parsedName, folderContext, string) {
	fc := contextFor(rel, disc)

	nameForParse := stemOf(baseOf(rel))
	if disc {
		nameForParse = baseOf(rel)
		if up := strings.ToUpper(nameForParse); up == "BDMV" || up == "VIDEO_TS" {
			nameForParse = baseOf(dirOf(rel))
		}
		nameForParse = stemOf(nameForParse) // drop .iso
	}
	// For a stacked set parse the shared base, not "… cd1".
	if stacked {
		if base, _, ok := splitPart(nameForParse); ok {
			nameForParse = base
		}
	}

	// A bare 1-2 digit folder ("01", "42", "07") only counts as a season
	// folder if the file carries its own episode signal or the parent folder
	// has a tvshow.nfo. Otherwise "Movies/42/42 (2013).mkv" or
	// "Family/2023/07/Beach.mp4" stays a movie or personal clip.
	if fc.seasonBare && (hasTVShowNFO == nil || !hasTVShowNFO(fc.titleFolder)) {
		probe := parseStem(nameForParse, fc.titleName, fc.titleYear, -1)
		if !probe.IsTV {
			fc.season = -1
			fc.seasonAt = -1
			fc.seasonBare = false
			fc.computeTitleFolder()
		}
	}

	parsed := parseStem(nameForParse, fc.titleName, fc.titleYear, fc.season)
	if len(parsed.Episodes) == 0 && parsed.AirDate == "" && len(parsed.Absolute) == 0 &&
		fc.extraType == "" && extraFromSuffix(nameForParse) == "" && !reSE.MatchString(nameForParse) {
		// A single episode marker in the directory chain can name the
		// episode when the file has none. A contradictory folder chain
		// cannot supply coordinates.
		season, episodes := folderEpisodeCoordinates(fc)
		if len(episodes) > 0 {
			parsed.IsTV, parsed.Season, parsed.Episodes = true, season, episodes
		}
	}
	return parsed, fc, nameForParse
}

func folderEpisodeCoordinates(fc folderContext) (int, []int) {
	season := -1
	var episodes []int
	for _, dir := range fc.dirComps {
		if !reSE.MatchString(dir) {
			continue
		}
		dirSeason, dirEpisodes, _, _, _ := parseEpisodeMarker(dir, -1)
		if len(dirEpisodes) == 0 || (fc.season >= 0 && fc.season != dirSeason) ||
			(season >= 0 && (season != dirSeason || !slices.Equal(episodes, dirEpisodes))) {
			return -1, nil
		}
		season, episodes = dirSeason, dirEpisodes
	}
	return season, episodes
}

// identifyItem produces the Proposal for one item.
func (ix *index) identifyItem(ctx context.Context, it item) (Proposal, error) {
	rel := it.rel
	p := Proposal{RelPath: rel, Season: -1, Source: "none", Parts: it.parts, Sidecars: ix.sidecarsFor(rel)}
	if ix.opts.PersonalOnly {
		p.Kind = KindPersonal
		p.Title = stemOf(baseOf(rel))
		p.PersonalPath = splitPath(dirOf(rel))
		return p, nil
	}
	parsed, fc, nameForParse := parseItemName(rel, it.disc, len(it.parts) > 0, ix.hasTVShowNFO)
	if !it.modTime.IsZero() {
		parsed.FileYear = it.modTime.Year()
	}
	p.Title, p.Year = parsed.Title, parsed.Year
	p.Season, p.Episodes, p.Absolute, p.AirDate = parsed.Season, parsed.Episodes, parsed.Absolute, parsed.AirDate
	p.Edition = parsed.Edition

	refresh := func(ids IDs, nfo nfoData, role string) bool {
		if ix.opts.RefreshMatch == nil {
			return true
		}
		data, _ := json.Marshal(struct {
			Name        parsedName
			IDs         IDs
			NFO         nfoData
			Role, Owner string
		}{parsed, ids, nfo, role, p.ExtraOf})
		p.MatchEvidence = fmt.Sprintf("%x", sha256.Sum256(data))
		p.CompanionsOnly = !ix.opts.RefreshMatch(rel, p.MatchEvidence, p.ArrEvidence)
		return !p.CompanionsOnly
	}
	arrMatch := func(arr ArrInfo) Proposal {
		p.ArrEvidence = arr.Evidence()
		if !refresh(IDs{}, nfoData{}, "") {
			return p
		}
		return ix.arrProposal(p, arr, parsed, fc)
	}

	// 1. Arr: authoritative. Checked before extras and name-based rules so
	// an Arr-managed film (e.g. "The Interview") is never misclassified.
	if arr, ok := ix.opts.Arr[rel]; ok {
		return arrMatch(arr), nil
	}
	for _, part := range it.parts {
		if arr, ok := ix.opts.Arr[part]; ok {
			return arrMatch(arr), nil
		}
	}

	// Extras are never matched as their own movie.
	extraType := fc.extraType
	if extraType == "" && len(parsed.Episodes) == 0 && parsed.AirDate == "" {
		extraType = extraFromSuffix(stemOf(baseOf(rel)))
	}
	if extraType != "" {
		p.Kind = KindExtra
		p.ExtraType = extraType
		// Owner is the title folder: the folder above the extras
		// folder, so extras are shared across editions of the title.
		p.ExtraOf = fc.titleFolder
		p.Confidence = 1
		refresh(IDs{}, nfoData{}, extraType)
		return p, nil
	}

	p.NeedsLook = parsed.InvalidEpisodeRange

	// Kind from signals gathered so far.
	if parsed.IsTV {
		p.Kind = KindEpisode
	} else {
		p.Kind = KindMovie
	}

	// 2. ID tags, nearest name first: file, then title folder, then
	// the remaining folder chain inside-out.
	var ids IDs
	ids.merge(parseIDTags(baseOf(rel)))
	for i := len(fc.dirComps) - 1; i >= 0; i-- {
		ids.merge(parseIDTags(fc.dirComps[i]))
	}
	if !ids.empty() {
		if !refresh(ids, nfoData{}, "") {
			return p, nil
		}
		p.Candidates = []Candidate{{IDs: ids, Title: parsed.Title, Year: parsed.Year, Kind: searchKind(parsed), Score: 1}}
		p.Confidence, p.Source = 1, "tag"
		ix.finishEpisodeNumbers(&p, parsed, ids)
		ix.setVersionGroup(&p, parsed, fc)
		return p, nil
	}

	// 3. NFO.
	nd, foundNFO, nfoErr := ix.nfoFor(it, fc, parsed)
	if nfoErr != nil && ix.opts.OnMatchError != nil {
		ix.opts.OnMatchError(rel, nfoErr)
		p.CompanionsOnly, p.RetryMatch = true, true
		return p, nil
	}
	if !refresh(IDs{}, nd, "") {
		return p, nil
	}
	if foundNFO && nd.HasIDs {
		if nd.Season >= 0 {
			p.Season = nd.Season
		}
		if nd.Episode >= 0 && len(p.Episodes) == 0 && !parsed.InvalidEpisodeRange {
			p.Episodes = []int{nd.Episode}
			p.Kind = KindEpisode
		}
		if nd.Aired != "" && p.AirDate == "" {
			p.AirDate = nd.Aired
		}
		ck := "movie"
		if p.Kind == KindEpisode {
			ck = "tv"
		}
		p.Candidates = []Candidate{{IDs: nd.IDs, Title: parsed.Title, Year: parsed.Year, Kind: ck, Score: 1}}
		p.Confidence, p.Source = 1, "nfo"
		ix.finishEpisodeNumbers(&p, parsed, nd.IDs)
		ix.setVersionGroup(&p, parsed, fc)
		return p, nil
	}

	// 4. Parse + scored search.
	cands, err := ix.search(ctx, parsed)
	if err != nil {
		if ix.opts.OnMatchError == nil || ctx.Err() != nil {
			return Proposal{}, err
		}
		ix.opts.OnMatchError(rel, err)
		p.CompanionsOnly, p.RetryMatch = true, true
		return p, nil
	}
	p.Candidates = cands
	p.Source = "parse+search"
	if len(cands) > 0 {
		p.Confidence = cands[0].Score
	}
	accepted := len(cands) > 0 && p.Confidence >= ConfidenceBar &&
		(len(cands) == 1 || cands[0].Score-cands[1].Score > 0.05 || sameIDs(cands[0].IDs, cands[1].IDs))

	looksLikeTitle := parsed.IsTV || parsed.MovieSignals
	if !accepted {
		if looksLikeTitle {
			p.NeedsLook = true
		} else {
			// No movie or TV signals and no confident match: a
			// personal item, keeping its folder chain.
			p.Kind = KindPersonal
			p.Title = cleanTitleText(nameForParse)
			p.PersonalPath = fc.dirComps
			p.Candidates = nil
			p.Confidence = 0
			p.Source = "none"
			return p, nil
		}
	}
	if accepted && len(cands) > 0 {
		ix.finishEpisodeNumbers(&p, parsed, cands[0].IDs)
	}
	ix.setVersionGroup(&p, parsed, fc)
	return p, nil
}

func searchKind(p parsedName) string {
	if p.IsTV {
		return "tv"
	}
	return "movie"
}

func sameIDs(a, b IDs) bool {
	return a == b && !a.empty()
}

func (ix *index) arrProposal(p Proposal, info ArrInfo, parsed parsedName, fc folderContext) Proposal {
	arr := info.assignment()
	p.ArrEvidence = arr.evidence()
	p.Source = "arr"
	p.Confidence = 1
	p.NeedsLook = false
	kind := arr.Kind
	if kind == "" {
		if arr.Season > 0 || len(arr.Coordinates) > 0 || len(arr.Absolute) > 0 || arr.AirDate != "" || parsed.IsTV {
			kind = KindEpisode
		} else {
			kind = KindMovie
		}
	}
	p.Kind = kind
	if kind == KindMovie {
		p.Season = -1
		p.Episodes = nil
		p.Absolute = nil
		p.AirDate = ""
	} else if len(arr.Coordinates) > 0 {
		p.Season = arr.Coordinates[0].Season
		p.Episodes, p.Absolute, p.AirDate = nil, nil, ""
		if arr.Coordinates[len(arr.Coordinates)-1].Season != p.Season {
			// A local file match can only publish episodes in one season.
			p.NeedsLook = true
			p.Season = -1
		} else {
			for _, ep := range arr.Coordinates {
				p.Episodes = append(p.Episodes, ep.Episode)
			}
		}
	} else {
		if arr.Season > 0 || (arr.Season == 0 && p.Season < 0) {
			p.Season = arr.Season
		}
		if len(arr.Absolute) > 0 {
			p.Absolute = arr.Absolute
		}
		if arr.AirDate != "" {
			p.AirDate = arr.AirDate
		}
		ix.finishEpisodeNumbers(&p, parsed, arr.IDs)
		if parsed.InvalidEpisodeRange && len(p.Episodes) == 0 && len(arr.Absolute) == 0 && arr.AirDate == "" {
			p.NeedsLook = true
		}
	}
	if !arr.IDs.empty() {
		ck := "movie"
		if p.Kind == KindEpisode {
			ck = "tv"
		}
		p.Candidates = []Candidate{{IDs: arr.IDs, Title: parsed.Title, Year: parsed.Year, Kind: ck, Score: 1}}
	}
	ix.setVersionGroup(&p, parsed, fc)
	return p
}

// finishEpisodeNumbers maps anime absolute numbers through the
// injected mapper. Without a mapper, absolute numbers stay absolute:
// they are never guessed into seasons.
func (ix *index) finishEpisodeNumbers(p *Proposal, parsed parsedName, ids IDs) {
	if len(p.Absolute) == 0 || ix.opts.AbsoluteMapper == nil {
		return
	}
	var eps []int
	season := -1
	for _, abs := range p.Absolute {
		s, e, ok := ix.opts.AbsoluteMapper(ids, abs)
		if !ok {
			return
		}
		if season == -1 {
			season = s
		} else if s != season {
			return // spans seasons; leave absolute untouched
		}
		eps = append(eps, e)
	}
	p.Season = season
	p.Episodes = eps
}

// setVersionGroup groups the files of one movie in one folder (4K and
// 1080p, Plex " - label" suffixes) under one key. Episodes and
// personal items get no group.
func (ix *index) setVersionGroup(p *Proposal, parsed parsedName, fc folderContext) {
	if p.Kind != KindMovie {
		return
	}
	// The accepted candidate's TMDB id is the stablest grouping when
	// two folders hold the same film under different name spellings.
	if len(p.Candidates) > 0 && p.Candidates[0].IDs.TMDB > 0 && !p.NeedsLook {
		p.VersionGroup = "tmdb:" + strconv.FormatInt(p.Candidates[0].IDs.TMDB, 10)
		return
	}
	key := releaseparse.NormalizeTitle(parsed.Title)
	if key == "" {
		return
	}
	p.VersionGroup = dirOf(p.RelPath) + "\x1f" + key + "\x1f" + strconv.Itoa(parsed.Year)
}

// nfoFor finds and parses the NFO that identifies an item: movie.nfo
// or <stem>.nfo beside a movie, tvshow.nfo in the show folder for an
// episode (plus the episode's own nfo for numbers). IDs from an
// episodedetails file are episode-level and are not used as show IDs.
func (ix *index) nfoFor(it item, fc folderContext, parsed parsedName) (nfoData, bool, error) {
	if ix.opts.ReadNFO == nil {
		return nfoData{}, false, nil
	}
	var readErr error
	read := func(rel string) (nfoData, bool) {
		if d, ok := ix.nfoCache[rel]; ok {
			return d, true
		}
		data, err := ix.opts.ReadNFO(rel)
		if err != nil {
			readErr = err
			return nfoData{}, false
		}
		d := parseNFO(data)
		d.Revision = fmt.Sprintf("%x", sha256.Sum256(data))
		ix.nfoCache[rel] = d
		return d, true
	}
	find := func(dir, name string) (string, bool) {
		for _, e := range ix.nfoByDir[dir] {
			if strings.EqualFold(baseOf(e.RelPath), name) {
				return e.RelPath, true
			}
		}
		return "", false
	}

	dir := dirOf(it.rel)
	out := nfoData{Season: -1, Episode: -1}
	found := false
	if parsed.IsTV {
		// Episode nfo first for season/episode/aired numbers.
		if rel, ok := find(dir, stemOf(baseOf(it.rel))+".nfo"); ok {
			if d, ok := read(rel); ok && d.Root == "episodedetails" {
				out.Season, out.Episode, out.Aired = d.Season, d.Episode, d.Aired
				out.Revision = d.Revision
				found = true
			}
		}
		// tvshow.nfo in the title folder (or the file's own folder for
		// flat layouts) carries the show IDs.
		for _, d := range []string{fc.titleFolder, dir} {
			if rel, ok := find(d, "tvshow.nfo"); ok {
				if nd, ok := read(rel); ok {
					out.IDs.merge(nd.IDs)
					out.Revision += nd.Revision
					out.HasIDs = !out.IDs.empty()
					found = true
					break
				}
			}
		}
		return out, found, readErr
	}
	// Movies and discs: <stem>.nfo, then movie.nfo, in the item's
	// folder (for a disc folder, inside it and beside it).
	dirs := []string{dir}
	if it.disc {
		dirs = []string{it.rel, dir}
	}
	names := []string{stemOf(baseOf(it.rel)) + ".nfo", "movie.nfo"}
	for _, d := range dirs {
		for _, n := range names {
			if rel, ok := find(d, n); ok {
				if nd, ok := read(rel); ok && nd.HasIDs {
					return nd, true, nil
				}
			}
		}
	}
	return nfoData{}, false, readErr
}

// TitleFolder returns the relative title folder according to the scanner's
// season and extras directory conventions. A flat file returns an empty path.
func TitleFolder(rel string) string {
	return contextFor(rel, false).titleFolder
}
