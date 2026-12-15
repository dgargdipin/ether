package nzb

import (
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

type parsedTrack struct {
	idx      int
	disc     int
	weakDisc bool
	number   int
	altDisc  int
	altNum   int
	stem     string
}

var (
	reDirDisc        = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(cd|dis[ck]|disque|vol(?:ume)?|part)\s*[-_.]?\s*0*([1-9][0-9]?)(?:$|[^a-z0-9]|of\s*[0-9])`)
	reFileDiscNum    = regexp.MustCompile(`(?i)^(?:(?:cd|dis[ck]|d)\s*0*([1-9][0-9]?)\s*[-_.t ]+|([0-9]{1,2})\s*[-_.]\s*)(?:t(?:rack)?\s*)?([0-9]{1,3})(?:$|[^0-9])`)
	reFileMidDiscNum = regexp.MustCompile(`(?i)(?:\s+-\s+|\s*[-_]\s*)(?:(?:cd|dis[ck]|d)\s*0*([1-9][0-9]?)\s*[-_.t ]+|([0-9]{1,2})\s*[-_.]\s*)(?:t(?:rack)?\s*)?([0-9]{2,3})(?:$|[^0-9])`)
	reFileLeadNum    = regexp.MustCompile(`(?i)^(?:(?:track|tr|t)\s*[-_.]?\s*)?0*([1-9][0-9]{0,2})(?:$|[^0-9])`)
	reFileMidNum     = regexp.MustCompile(`(?i)(?:\s+-\s+|\s*[-_]\s*)0*([0-9]{2,3})(?:\s+-\s+|\s*[-_.]\s+)`)

	reFeaturing       = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:feat\.?|ft\.?|featuring)(?:[^\pL\pN]|$).*$`)
	reTitleSeparator  = regexp.MustCompile(`\s+[-–—]\s+`)
	reParenOrBracket  = regexp.MustCompile(`\s*[\(\[][^\)\]]*[\)\]]`)
	reTrailingEdition = regexp.MustCompile(`(?i)\s+-\s+(?:\d{4}\s+)?(?:remaster(?:ed)?|deluxe|live|demo|bonus|radio\s+edit|single\s+version|album\s+version|acoustic|instrumental|explicit|clean|version|edit|mix|mono|stereo)\b.*$`)
)

// ParseDirDisc extracts a disc number (1..50) from directory or archive-set
// names, preferring explicit disc/CD markers over title-embedded "Vol N" or
// "Part N" tokens.
func ParseDirDisc(p string) int {
	norm := CleanArchivePath(p)
	if norm == "" {
		return 0
	}
	var bestDisc int
	bestWeak := true
	for _, seg := range strings.Split(norm, "/") {
		if d, w := parseDirDiscSegment(seg); d > 0 {
			if bestDisc == 0 || !w || bestWeak {
				bestDisc = d
				bestWeak = w
			}
		}
	}
	return bestDisc
}

func parseDirDiscSegment(seg string) (disc int, weak bool) {
	matches := reDirDisc.FindAllStringSubmatchIndex(seg, -1)
	for _, idx := range matches {
		if len(idx) < 6 {
			continue
		}
		kw := strings.ToLower(seg[idx[2]:idx[3]])
		d, err := strconv.Atoi(seg[idx[4]:idx[5]])
		if err != nil || d <= 0 || d > 50 {
			continue
		}
		isWeak := false
		if strings.HasPrefix(kw, "vol") || strings.HasPrefix(kw, "part") {
			for _, r := range seg[:idx[2]] {
				if unicode.IsLetter(r) || unicode.IsDigit(r) {
					isWeak = true
					break
				}
			}
		}
		if disc == 0 || !isWeak || weak {
			disc = d
			weak = isWeak
		}
	}
	return disc, weak
}

// MatchTrackIndex uses disc and number when consistent with the filename,
// then looks for a unique title when the release uses a different track order.
func MatchTrackIndex(names []string, want TrackHint, mimeFilter string) (idx int, found bool, ambiguous bool) {
	if !want.NonEmpty() {
		return -1, false, false
	}
	wantMIME := NormalizeMIME(mimeFilter)
	if wantMIME == "" {
		wantMIME = "audio/*"
	}
	var cands []parsedTrack
	for i, raw := range names {
		if !isTrackCandidateFile(raw, wantMIME) {
			continue
		}
		cands = append(cands, parseTrackCandidate(i, raw))
	}
	// If a specific audio MIME (e.g. audio/flac) found no files (e.g. release
	// holds mp3/m4a instead), retry across all audio files.
	if len(cands) == 0 && wantMIME != "audio/*" {
		for i, raw := range names {
			if !isTrackCandidateFile(raw, "audio/*") {
				continue
			}
			cands = append(cands, parseTrackCandidate(i, raw))
		}
	}
	if len(cands) == 0 {
		return -1, false, false
	}

	dropSingleWeakDisc(cands)
	promoteAltDiscNumbers(cands)

	hasDisc1 := false
	for _, c := range cands {
		if c.disc == 1 {
			hasDisc1 = true
			break
		}
	}
	wantTitle := trackTitleKey(want.Title)
	strippedTitle := trackTitleKey(stripTitleEdition(want.Title))
	var byNum, byDisc []parsedTrack
	for _, c := range cands {
		if want.Disc <= 0 || c.disc == 0 || c.disc == want.Disc {
			byDisc = append(byDisc, c)
		}
		if want.Number <= 0 {
			continue
		}
		// Support 3-digit disc+track numbering (e.g. CD2/205 or 205.flac).
		if c.number == want.Number {
			if trackDiscMatches(c.disc, want.Disc, hasDisc1) {
				byNum = append(byNum, c)
			}
		} else if want.Number < 100 {
			disc := want.Disc
			if disc <= 0 {
				disc = c.disc
			}
			if disc > 0 && (c.disc == 0 || c.disc == disc) && c.number == disc*100+want.Number {
				byNum = append(byNum, c)
			}
		}
	}
	if wantTitle != "" {
		// Prefer the requested slot and disc within each title rank. Search
		// the other slots for the exact edition before relaxing the title.
		for _, relaxed := range []bool{false, true} {
			for _, group := range [][]parsedTrack{byNum, byDisc, cands} {
				if i, ok, ambig := matchTrackByTitle(group, wantTitle, strippedTitle, relaxed); ok || ambig {
					return i, ok, ambig
				}
			}
		}
	}
	if len(byNum) == 0 && want.Disc <= 1 && want.Number > 0 {
		byNum = continuousTrackMatches(cands, want.Number)
	}
	if len(byNum) == 1 {
		// Some releases name files only by their track number.
		if wantTitle == "" || trackTitleKey(trackNameWithoutNumber(byNum[0].stem)) == "" {
			return byNum[0].idx, true, false
		}
	}
	return -1, false, len(byNum) > 1
}

// Derive a continuous number only from consecutive numbered tracks on
// consecutive discs. A gap leaves the offset unknown.
func continuousTrackMatches(cands []parsedTrack, number int) []parsedTrack {
	slots := make(map[int]map[int][]parsedTrack)
	for _, c := range cands {
		disc := c.disc
		if disc == 0 {
			disc = 1
		}
		n := c.number
		if c.disc > 0 && n/100 == c.disc && n%100 > 0 {
			n %= 100
		}
		if n <= 0 {
			return nil
		}
		if slots[disc] == nil {
			slots[disc] = make(map[int][]parsedTrack)
		}
		slots[disc][n] = append(slots[disc][n], c)
	}
	for disc := 1; disc <= len(slots); disc++ {
		tracks := slots[disc]
		if len(tracks) == 0 {
			return nil
		}
		for n := 1; n <= len(tracks); n++ {
			match := tracks[n]
			if len(match) == 0 {
				return nil
			}
			number--
			if number == 0 {
				return match
			}
		}
	}
	return nil
}

func trackDiscMatches(candDisc, wantDisc int, releaseHasDisc1 bool) bool {
	if wantDisc <= 0 {
		return true
	}
	if candDisc == wantDisc {
		return true
	}
	// Single-disc releases and mixed releases where only bonus discs carry a
	// disc folder (e.g. root/01.flac + Bonus Disc 2/01.flac) leave disc 1
	// untagged: allow candDisc == 0 when wantDisc == 1 and nothing declares disc 1.
	return wantDisc == 1 && candDisc == 0 && !releaseHasDisc1
}

// dropSingleWeakDisc clears disc tags when every disc-tagged candidate in the
// release came from a weak title-embedded marker (e.g. "Oral Fixation Vol 2/")
// and all of them agree on the same single disc number.
func dropSingleWeakDisc(cands []parsedTrack) {
	onlyDisc := 0
	for _, c := range cands {
		if c.disc == 0 {
			continue
		}
		if !c.weakDisc {
			return
		}
		if onlyDisc == 0 {
			onlyDisc = c.disc
		} else if c.disc != onlyDisc {
			return
		}
	}
	if onlyDisc == 0 {
		return
	}
	for i := range cands {
		if cands[i].weakDisc {
			cands[i].disc = 0
			cands[i].weakDisc = false
		}
	}
}

// promoteAltDiscNumbers promotes zero-padded DD-NN or compact 1-digit D-N
// prefixes when the release exhibits a consistent multi-track disc-track pattern.
func promoteAltDiscNumbers(cands []parsedTrack) {
	altCount := 0
	byDisc := make(map[int]map[int]struct{})
	addNum := func(d, n int) {
		nums := byDisc[d]
		if nums == nil {
			nums = make(map[int]struct{})
			byDisc[d] = nums
		}
		nums[n] = struct{}{}
	}
	for _, c := range cands {
		if c.disc > 0 && !c.weakDisc && c.number > 0 {
			addNum(c.disc, c.number)
		}
		if c.altDisc <= 0 || c.altNum <= 0 {
			continue
		}
		if c.disc != 0 && c.disc != c.altDisc {
			continue
		}
		altCount++
		addNum(c.altDisc, c.altNum)
	}
	if altCount == 0 {
		return
	}
	promote := altCount >= 2 && altCount*2 >= len(cands)
	if !promote {
		for _, nums := range byDisc {
			if len(nums) >= 2 {
				promote = true
				break
			}
		}
	}
	if !promote {
		return
	}
	for i := range cands {
		c := &cands[i]
		if c.altDisc > 0 && c.altNum > 0 && (c.disc == 0 || c.disc == c.altDisc) {
			c.disc = c.altDisc
			c.weakDisc = false
			c.number = c.altNum
		}
	}
}

func isTrackCandidateFile(raw, wantMIME string) bool {
	norm := CleanArchivePath(raw)
	if norm == "" {
		return false
	}
	ext := strings.ToLower(path.Ext(norm))
	switch ext {
	case "", ".nfo", ".sfv", ".m3u", ".m3u8", ".cue", ".log", ".txt", ".url",
		".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp",
		".par2", ".nzb", ".rar", ".zip", ".7z", ".epub", ".pdf", ".cbz", ".cbr":
		return false
	}
	if IsNonVideoMIME(wantMIME) {
		return NonVideoMatchRank(norm, wantMIME) > 0
	}
	return NonVideoMatchRank(norm, "audio/*") > 0
}

func parseTrackCandidate(idx int, raw string) parsedTrack {
	norm := CleanArchivePath(raw)
	dir := path.Dir(norm)
	base := path.Base(norm)
	stem := strings.TrimSuffix(base, path.Ext(base))

	var disc, num, altDisc, altNum int
	weakDisc := false
	if dir != "" && dir != "." {
		for _, seg := range strings.Split(dir, "/") {
			if d, w := parseDirDiscSegment(seg); d > 0 {
				if disc == 0 || !w || weakDisc {
					disc = d
					weakDisc = w
				}
			}
		}
	}

	applyDiscNumMatch := func(explicitPrefix bool, dRaw, nRaw string, numEnd int, allowMidSingle bool) {
		d, derr := strconv.Atoi(dRaw)
		n, nerr := strconv.Atoi(nRaw)
		if derr != nil || nerr != nil || d < 1 || d > 20 || n < 1 || n > 199 {
			return
		}
		if explicitPrefix {
			disc = d
			weakDisc = false
			num = n
			return
		}
		if isFollowedByDatePart(stem, numEnd) {
			return
		}
		if len(strings.TrimLeft(dRaw, "0")) > 2 || (disc != 0 && disc != d) {
			return
		}
		if len(dRaw) == 1 && len(nRaw) >= 2 && len(nRaw) <= 3 {
			disc = d
			weakDisc = false
			num = n
			return
		}
		if len(nRaw) >= 2 && len(nRaw) <= 3 {
			altDisc = d
			altNum = n
			return
		}
		if allowMidSingle && len(dRaw) == 1 && len(nRaw) == 1 && d <= 9 && n <= 9 {
			altDisc = d
			altNum = n
		}
	}

	if idx := reFileDiscNum.FindStringSubmatchIndex(stem); len(idx) == 8 {
		explicitPrefix := idx[2] >= 0
		dStart, dEnd := idx[2], idx[3]
		if !explicitPrefix {
			dStart, dEnd = idx[4], idx[5]
		}
		applyDiscNumMatch(explicitPrefix, stem[dStart:dEnd], stem[idx[6]:idx[7]], idx[7], true)
	}
	if num == 0 && altNum == 0 {
		if idx := reFileMidDiscNum.FindStringSubmatchIndex(stem); len(idx) == 8 {
			// Skip bare chained date-like segments (e.g. "2023-05-12").
			if idx[0] == 0 || stem[idx[0]] == ' ' || stem[idx[0]-1] < '0' || stem[idx[0]-1] > '9' {
				explicitPrefix := idx[2] >= 0
				dStart, dEnd := idx[2], idx[3]
				if !explicitPrefix {
					dStart, dEnd = idx[4], idx[5]
				}
				applyDiscNumMatch(explicitPrefix, stem[dStart:dEnd], stem[idx[6]:idx[7]], idx[7], false)
			}
		}
	}
	if num == 0 {
		if m := reFileLeadNum.FindStringSubmatch(stem); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 && n <= 999 {
				num = n
			}
		}
	}
	if num == 0 {
		if m := reFileMidNum.FindStringSubmatch(stem); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 && n <= 999 {
				num = n
			}
		}
	}

	return parsedTrack{
		idx:      idx,
		disc:     disc,
		weakDisc: weakDisc,
		number:   num,
		altDisc:  altDisc,
		altNum:   altNum,
		stem:     stem,
	}
}

func isFollowedByDatePart(stem string, numEnd int) bool {
	if numEnd >= len(stem) {
		return false
	}
	switch stem[numEnd] {
	case '-', '_', '.':
	default:
		return false
	}
	rest := stem[numEnd+1:]
	digits := 0
	for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	return digits >= 2 && digits <= 4 && (digits == len(rest) || rest[digits] < '0' || rest[digits] > '9')
}

func stripTitleEdition(title string) string {
	s := reParenOrBracket.ReplaceAllString(title, " ")
	s = reTrailingEdition.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func trackNameWithoutNumber(stem string) string {
	if m := reFileDiscNum.FindStringSubmatchIndex(stem); m != nil && !isFollowedByDatePart(stem, m[7]) {
		return stem[m[7]:]
	}
	if m := reFileLeadNum.FindStringSubmatchIndex(stem); m != nil {
		return stem[m[3]:]
	}
	return stem
}

func trackTitleKey(title string) string {
	title = reFeaturing.ReplaceAllString(title, "")
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, title)
}

func trackTitleKeys(stem string, relaxed bool) []string {
	title := strings.TrimLeftFunc(trackNameWithoutNumber(stem), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	editionKey := trackTitleKey
	if relaxed {
		editionKey = func(s string) string { return trackTitleKey(stripTitleEdition(s)) }
	}
	keys := []string{editionKey(stem), editionKey(title)}
	// A spaced separator after a standalone track number may introduce a
	// title that starts with digits (e.g. "02 - 02 Degrees").
	if sep := reTitleSeparator.FindStringIndex(stem); sep != nil {
		prefix := stem[:sep[0]]
		if m := reFileLeadNum.FindStringIndex(prefix); m != nil && m[1] == len(prefix) {
			keys = append(keys, editionKey(stem[sep[1]:]))
		}
	}
	// Artist - Title and Artist - Track Number - Title both occur in
	// compilations. Scene filenames also use bare dashes between fields
	// with underscores between words.
	if relaxed {
		title = stripTitleEdition(title)
	}
	if fields := reTitleSeparator.Split(title, -1); len(fields) > 1 {
		keys = append(keys, editionKey(fields[len(fields)-1]))
	} else if !strings.ContainsAny(title, " \t") {
		fields := strings.Split(title, "-")
		// Numbered scene filenames may omit the release group after the title.
		lead := reFileLeadNum.FindStringSubmatchIndex(stem)
		numbered := lead != nil && strings.HasPrefix(stem[lead[3]:], "-")
		if len(fields) == 3 || len(fields) == 2 && numbered {
			keys = append(keys, editionKey(fields[1]))
		}
	}
	return keys
}

func matchTrackByTitle(cands []parsedTrack, title, stripped string, relaxed bool) (int, bool, bool) {
	wants := []string{title}
	if relaxed && stripped != title {
		wants = append(wants, stripped)
	}
	for _, want := range wants {
		if want == "" {
			continue
		}
		match := -1
		for _, cand := range cands {
			if !slices.Contains(trackTitleKeys(cand.stem, relaxed), want) {
				continue
			}
			if match >= 0 {
				return -1, false, true
			}
			match = cand.idx
		}
		if match >= 0 {
			return match, true, false
		}
	}
	return -1, false, false
}
