package resolver

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/dlclark/regexp2"
)

// errFormatTimeout reports a custom format regex that exceeded its time
// budget on one release name.
var errFormatTimeout = errors.New("regex timed out")

type FormatMatch struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Score int    `json:"score"`
	// revision marks a scored match that depends on this release's revision
	// tag. The ranking then skips Ether's built-in revision bonus.
	revision bool
}

type compiledSpec struct {
	implementation string
	required       bool
	negate         bool
	re             *regexp2.Regexp
	value          int
	minGiB         float64
	maxGiB         float64
	language       string
	exceptLanguage bool
	// sonarr reads SourceSpecification values in Sonarr's enum.
	sonarr bool
}
type compiledFormat struct {
	def      core.CustomFormat
	specs    []compiledSpec
	revision bool
}
type FormatScorer struct {
	formats []compiledFormat
	// The compiled formats are immutable. Config reload replaces the scorer
	// and its memo together.
	memo formatMemo
}

// maxFormatSpecs bounds one format's specifications.
const maxFormatSpecs = 500

// NewFormatScorer validates every rule before publishing an immutable scorer.
// .NET lookarounds used by TRaSH are supported; regex execution is time bounded.
func NewFormatScorer(defs []core.CustomFormat) (*FormatScorer, error) {
	if len(defs) > 1000 {
		return nil, fmt.Errorf("custom formats: maximum 1000 definitions")
	}
	s := &FormatScorer{}
	seen := map[string]bool{}
	for _, d := range defs {
		if d.ID == "" {
			d.ID = d.Name
		}
		switch {
		case strings.HasPrefix(d.ID, core.BuiltinFormatPrefix), strings.HasPrefix(d.ID, core.RuleFormatPrefix), core.IsPluginRankingStep(d.ID):
			return nil, fmt.Errorf("custom format %q: id %q is reserved", d.Name, d.ID)
		case d.Name == "":
			return nil, fmt.Errorf("custom format %q: missing name", d.ID)
		case seen[d.ID]:
			return nil, fmt.Errorf("custom format %q: duplicate id %q", d.Name, d.ID)
		case len(d.Specifications) == 0:
			return nil, fmt.Errorf("custom format %q: no specifications", d.Name)
		case len(d.Specifications) > maxFormatSpecs:
			// TRaSH's largest (Anime LQ Groups) has 137.
			return nil, fmt.Errorf("custom format %q: more than %d specifications", d.Name, maxFormatSpecs)
		}
		seen[d.ID] = true
		if d.App != "" && d.App != AppRadarr && d.App != AppSonarr {
			return nil, fmt.Errorf("custom format %q: app must be radarr or sonarr", d.Name)
		}
		maxSource := 9 // Radarr's BLURAY
		if d.App == AppSonarr {
			maxSource = 7 // Sonarr's BlurayRaw
		}
		f := compiledFormat{def: d}
		for _, spec := range d.Specifications {
			c := compiledSpec{
				implementation: spec.Implementation,
				required:       spec.Required,
				negate:         spec.Negate,
				sonarr:         d.App == AppSonarr,
			}
			switch spec.Implementation {
			case "ReleaseTitleSpecification", "ReleaseGroupSpecification", "EditionSpecification":
				var pattern string
				if json.Unmarshal(spec.Fields["value"], &pattern) != nil || pattern == "" || len(pattern) > 16384 {
					return nil, fmt.Errorf("custom format %q: invalid regex", d.Name)
				}
				var err error
				c.re, err = regexp2.Compile(pattern, regexp2.IgnoreCase)
				if err != nil {
					return nil, fmt.Errorf("custom format %q: %w", d.Name, err)
				}
				c.re.MatchTimeout = 25 * time.Millisecond
			case "SizeSpecification":
				if len(spec.Fields) == 0 {
					return nil, fmt.Errorf("custom format %q: a minimum or maximum size is required", d.Name)
				}
				for key, raw := range spec.Fields {
					if key != "min" && key != "max" {
						return nil, fmt.Errorf("custom format %q: size accepts minimum and maximum bounds", d.Name)
					}
					var bound *float64
					if json.Unmarshal(raw, &bound) != nil || bound == nil || *bound < 0 {
						return nil, fmt.Errorf("custom format %q: invalid size bound", d.Name)
					}
					if key == "min" {
						c.minGiB = *bound
					} else {
						c.maxGiB = *bound
					}
				}
				if c.maxGiB != 0 && c.minGiB > c.maxGiB {
					return nil, fmt.Errorf("custom format %q: minimum size exceeds maximum size", d.Name)
				}
			case "ResolutionSpecification", "SourceSpecification", "QualityModifierSpecification", "LanguageSpecification":
				var value *int
				if json.Unmarshal(spec.Fields["value"], &value) != nil || value == nil {
					return nil, fmt.Errorf("custom format %q: a numeric value is required", d.Name)
				}
				c.value = *value
				switch spec.Implementation {
				case "ResolutionSpecification":
					switch c.value {
					case 360, 480, 576, 720, 1080, 2160:
					default:
						return nil, fmt.Errorf("custom format %q: unsupported resolution %d", d.Name, c.value)
					}
				case "SourceSpecification":
					if c.value < 0 || c.value > maxSource {
						return nil, fmt.Errorf("custom format %q: unsupported source value %d", d.Name, c.value)
					}
				case "QualityModifierSpecification":
					if c.value < 0 || c.value > 5 {
						return nil, fmt.Errorf("custom format %q: unsupported quality modifier %d", d.Name, c.value)
					}
				case "LanguageSpecification":
					if !knownLanguageValue(c.value) {
						return nil, fmt.Errorf("custom format %q: unsupported language value %d", d.Name, c.value)
					}
					c.language = formatLanguageName(starrLanguages[c.value])
					if raw, ok := spec.Fields["exceptLanguage"]; ok {
						var except *bool
						if json.Unmarshal(raw, &except) != nil || except == nil {
							return nil, fmt.Errorf("custom format %q: language exception must be true or false", d.Name)
						}
						c.exceptLanguage = *except
					}
				}
			default:
				return nil, fmt.Errorf("custom format %q: unsupported specification %q", d.Name, spec.Implementation)
			}
			f.specs = append(f.specs, c)
		}
		f.revision = recognisesRevision(f.specs)
		s.formats = append(s.formats, f)
	}
	return s, nil
}

// assumedLanguage names a title's original language (ISO 639-1) the way
// release language tags are named; English when unknown.
func assumedLanguage(t *core.Title) string {
	if name := originalLanguage(t); name != "" {
		return name
	}
	return "english"
}

// originalLanguage names a title's known original language the way release
// language tags are named, or "" when unknown.
func originalLanguage(t *core.Title) string {
	if t == nil || t.Language == "" {
		return ""
	}
	return releaseparse.LanguageName(t.Language)
}

var sonarrSourceValues = map[core.Source]int{
	core.SourceHDTV: 1, core.SourceWEBDL: 3, core.SourceWEBRip: 4,
	core.SourceDVD: 5, core.SourceBluRay: 6, core.SourceRemux: 7,
}

var radarrSourceValues = map[core.Source]int{
	core.SourceCam: 1, core.SourceScreener: 5, core.SourceDVD: 5,
	core.SourceHDTV: 6, core.SourceWEBDL: 7, core.SourceWEBRip: 8,
	core.SourceBluRay: 9, core.SourceRemux: 9,
}

func nativeSourceValue(info core.ReleaseInfo, sonarr bool) int {
	if sonarr {
		if info.NativeSource == core.NativeSourceRawTV {
			return 2
		}
		return sonarrSourceValues[info.Source]
	}
	switch info.NativeSource {
	case core.NativeSourceTelesync:
		return 2
	case core.NativeSourceTelecine:
		return 3
	case core.NativeSourceWorkprint:
		return 4
	default:
		return radarrSourceValues[info.Source]
	}
}

func specMatch(s compiledSpec, r core.Release, original string) (bool, error) {
	switch s.implementation {
	case "ReleaseTitleSpecification":
		return s.re.MatchString(r.Name)
	case "ReleaseGroupSpecification":
		return s.re.MatchString(r.Info.Group)
	case "EditionSpecification":
		return s.re.MatchString(r.Info.Edition)
	case "ResolutionSpecification":
		return r.Info.MatchesResolution(s.value), nil
	case "SourceSpecification":
		return nativeSourceValue(r.Info, s.sonarr) == s.value, nil
	case "QualityModifierSpecification":
		// Radarr's modifier enum: NONE=0, REGIONAL=1, SCREENER=2, RAWHD=3,
		// BRDISK=4, REMUX=5 (TRaSH's remux formats use 5).
		modifier := 0
		switch r.Info.Source {
		case core.SourceRemux:
			modifier = 5
		case core.SourceScreener:
			modifier = 2
		}
		return modifier == s.value, nil
	case "SizeSpecification":
		if r.Size <= 0 {
			return false, nil
		}
		gib := float64(r.Size) / (1 << 30)
		return gib >= s.minGiB && (s.maxGiB == 0 || gib <= s.maxGiB), nil
	case "LanguageSpecification":
		name := s.language
		if s.value == languageOriginal {
			name = formatLanguageName(original)
		}
		for _, l := range r.Info.Languages {
			same := name != "" && strings.EqualFold(formatLanguageName(l), name)
			if same != s.exceptLanguage {
				return true, nil
			}
		}
	}
	return false, nil
}

// Starr uses a single French enum, and groups European Spanish and Portuguese
// with their unspecified forms. Map these regions to the imported format's
// vocabulary while retaining regional audio preferences in resolver profiles.
func formatLanguageName(name string) string {
	name = releaseparse.LanguageName(name)
	switch name {
	case releaseparse.LanguageFrenchFrance, releaseparse.LanguageFrenchCanada:
		return "french"
	case releaseparse.LanguageSpanishSpain:
		return "spanish"
	case releaseparse.LanguagePortuguesePortugal:
		return "portuguese"
	}
	return name
}

// Radarr's language enum (NzbDrone.Core.Languages.Language), named as the
// release parser names languages. Like Radarr, Portuguese (Brazil) and
// Spanish (Latino) are languages of their own, distinct from Portuguese and
// Spanish. Unknown (0) and Any (-1) are valid values that name no language.
const (
	languageAny      = -1
	languageOriginal = -2
)

var starrLanguages = map[int]string{
	1: "english", 2: "french", 3: "spanish", 4: "german", 5: "italian", 6: "danish", 7: "dutch", 8: "japanese",
	9: "icelandic", 10: "chinese", 11: "russian", 12: "polish", 13: "vietnamese", 14: "swedish", 15: "norwegian",
	16: "finnish", 17: "turkish", 18: "portuguese", 19: "flemish", 20: "greek", 21: "korean", 22: "hungarian",
	23: "hebrew", 24: "lithuanian", 25: "czech", 26: "hindi", 27: "romanian", 28: "thai", 29: "bulgarian",
	30: releaseparse.LanguagePortugueseBrazil, 31: "arabic", 32: "ukrainian", 33: "persian", 34: "bengali", 35: "slovak", 36: "latvian",
	37: releaseparse.LanguageSpanishLatino, 38: "catalan", 39: "croatian", 40: "serbian", 41: "bosnian", 42: "estonian", 43: "tamil",
	44: "indonesian", 45: "telugu", 46: "macedonian", 47: "slovenian", 48: "malayalam", 49: "kannada",
	50: "albanian", 51: "afrikaans", 52: "marathi", 53: "tagalog", 54: "urdu", 55: "romansh", 56: "mongolian",
	57: "georgian", 58: "irish",
}

func knownLanguageValue(v int) bool {
	_, ok := starrLanguages[v]
	return ok || v == 0 || v == languageAny || v == languageOriginal
}

// ScoreForProfile scores r with a profile's scores for title t, as Radarr
// and Sonarr do: a format matches when every specification type matches
// (within a type all required rules and at least one rule), its score is
// the profile's (a format the profile does not list scores 0), the
// release's languages are built like Radarr's AggregateLanguages, and each
// app's formats see that app's form of the release title.
func (s *FormatScorer) ScoreForProfile(r core.Release, scores map[string]int, t *core.Title) (int, []FormatMatch, error) {
	if s == nil {
		return 0, nil, nil
	}
	r.Info.Languages = formatLanguages(r, t)
	return s.scoreFormats(r, scores, originalLanguage(t))
}

// scoreFormats memoizes matching formats and their revision candidates for r,
// then applies the current profile's scores.
func (s *FormatScorer) scoreFormats(r core.Release, scores map[string]int, original string) (int, []FormatMatch, error) {
	if len(s.formats) == 0 {
		return 0, nil, nil
	}
	key := formatMemoKey(r, original)
	matched, ok := s.memo.get(key)
	if !ok {
		var cacheable bool
		var err error
		matched, cacheable, err = s.matchFormats(r, original)
		if err != nil {
			return 0, nil, err
		}
		if cacheable {
			s.memo.put(key, matched)
		}
	}
	total, matches := s.applyScores(matched, scores)
	return total, matches, nil
}

func (s *FormatScorer) applyScores(matched []formatMemoMatch, scores map[string]int) (int, []FormatMatch) {
	if len(matched) == 0 {
		return 0, nil
	}
	total := 0
	matches := make([]FormatMatch, len(matched))
	for i, m := range matched {
		f := s.formats[m.index]
		score := scores[f.def.ID]
		total += score
		matches[i] = FormatMatch{
			ID:       f.def.ID,
			Name:     f.def.Name,
			Score:    score,
			revision: score != 0 && m.revisionCandidate,
		}
	}
	return total, matches
}

// matchFormats returns the matches and whether every regex completed.
func (s *FormatScorer) matchFormats(r core.Release, original string) ([]formatMemoMatch, bool, error) {
	var matched []formatMemoMatch
	cacheable := true
	// Each app's release-title form, built once per app.
	byApp := map[string]*core.Release{}
	withoutRevision := map[string]string{}
	for fi, f := range s.formats {
		in := byApp[f.def.App]
		if in == nil {
			rel := titleInput(f.def.App, r)
			in = &rel
			byApp[f.def.App] = in
		}
		type group struct {
			requiredOK bool
			anyOK      bool
		}
		groups := map[string]*group{}
		m := formatMemoMatch{index: fi}
		for _, spec := range f.specs {
			g := groups[spec.implementation]
			if g == nil {
				g = &group{requiredOK: true}
				groups[spec.implementation] = g
			}
			match, err := specMatch(spec, *in, original)
			if err != nil {
				return nil, false, fmt.Errorf("custom format %q: %w", f.def.Name, errFormatTimeout)
			}
			if spec.negate {
				match = !match
			}
			g.anyOK = g.anyOK || match
			if spec.required {
				g.requiredOK = g.requiredOK && match
			}
		}
		ok := true
		for _, g := range groups {
			if !g.requiredOK || !g.anyOK {
				ok = false
			}
		}
		if !ok {
			continue
		}
		if (in.Info.Proper || in.Info.Repack) && groups["ReleaseTitleSpecification"] != nil {
			plain, cached := withoutRevision[f.def.App]
			if !cached {
				plain = stripRevisionTags(in.Name)
				withoutRevision[f.def.App] = plain
			}
			if plain != in.Name {
				match, err := matchTitleSpecs(f.specs, plain)
				// A failed revision check leaves the format match intact.
				// Skip memoizing it so the next score can retry the check.
				m.revisionCandidate = err == nil && !match
				cacheable = cacheable && err == nil
			}
		}
		matched = append(matched, m)
	}
	return matched, cacheable, nil
}

// scoresRevision reports whether a profile scores a format that recognises
// Repack/Proper titles (TRaSH's "Repack/Proper", Ether's built-in one). Such
// a profile ranks revisions by that score alone, Radarr/Sonarr's "Do not
// prefer"; any other ranks a revision above the original of its quality
// ("Prefer and upgrade").
func (s *FormatScorer) scoresRevision(scores map[string]int) bool {
	if scores[core.FormatRepackProper] != 0 {
		return true
	}
	if s == nil {
		return false
	}
	for _, f := range s.formats {
		if f.revision && scores[f.def.ID] != 0 {
			return true
		}
	}
	return false
}

// recognisesRevision detects title rules that distinguish revision releases
// from otherwise identical originals. Imported custom formats have no
// revision flag, so compare representative titles at compilation.
func recognisesRevision(specs []compiledSpec) bool {
	hasTitleRule := false
	for _, c := range specs {
		hasTitleRule = hasTitleRule || (c.implementation == "ReleaseTitleSpecification" && !c.negate)
	}
	if !hasTitleRule {
		return false
	}
	for _, suffix := range []string{"1080p", "1080p.BluRay.x264-GRP", "2160p.WEB-DL.x265-GRP", "720p.HDTV.x264-GRP"} {
		prefix := "Movie.2020."
		control, err := matchTitleSpecs(specs, prefix+suffix)
		if err != nil || control {
			continue
		}
		for _, tag := range []string{"REPACK", "PROPER", "RERIP", "REPACK2", "REPACK3", "REAL.PROPER"} {
			if ok, err := matchTitleSpecs(specs, prefix+tag+"."+suffix); err == nil && ok {
				return true
			}
		}
	}
	return false
}

// matchTitleSpecs applies the same required/any semantics as the scoring
// loop to the release-title group alone. Other specification inputs are
// unchanged when comparing a release with its revision-free title.
func matchTitleSpecs(specs []compiledSpec, title string) (bool, error) {
	any := false
	for _, c := range specs {
		if c.implementation != "ReleaseTitleSpecification" {
			continue
		}
		match, err := c.re.MatchString(title)
		if err != nil {
			return false, err
		}
		match = match != c.negate
		if c.required && !match {
			return false, nil
		}
		any = any || match
	}
	return any, nil
}

var revisionTitleTag = regexp.MustCompile(`(?i)\b(?:real[ ._-]+)*(?:proper|rerip|repack[0-9]*)\b[ .-]?`)

func stripRevisionTags(title string) string {
	// Underscore is a scene separator. Keep offsets and preserve the
	// original title's separators outside the removed tags.
	locs := revisionTitleTag.FindAllStringIndex(strings.ReplaceAll(title, "_", "."), -1)
	if len(locs) == 0 {
		return title
	}
	var plain strings.Builder
	end := 0
	for _, loc := range locs {
		start := loc[0]
		if loc[1] == len(title) && start > end && strings.ContainsRune(" ._-", rune(title[start-1])) {
			start--
		}
		plain.WriteString(title[end:start])
		end = loc[1]
	}
	plain.WriteString(title[end:])
	return plain.String()
}
