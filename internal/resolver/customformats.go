package resolver

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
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
	// revision marks a format that recognises Repack/Proper release titles;
	// the ranking then skips Ether's own built-in revision bonus.
	revision bool
}

type compiledSpec struct {
	def core.FormatSpecification
	re  *regexp2.Regexp
	// sonarr reads SourceSpecification values in Sonarr's enum.
	sonarr bool
}
type compiledFormat struct {
	def      core.CustomFormat
	groups   []compiledSpecGroup
	revision bool
}

type compiledSpecGroup struct {
	required []compiledSpec
	optional []compiledSpec
	regex    bool
}
type FormatScorer struct {
	formats []compiledFormat
	matchMu sync.Mutex
	matches *lru.Cache[formatMatchKey, []FormatMatch]
}

// Matches depend on release facts and original language. Profile points are
// applied to a copy, so the same matches can serve different client profiles.
type formatMatchKey struct {
	name, title, group, edition, original, languages string
	height                                           int
	source                                           core.Source
	size                                             int64
}

// maxFormatSpecs bounds one format's specifications.
const maxFormatSpecs = 500

// NewFormatScorer validates every rule before publishing an immutable scorer.
// .NET lookarounds used by TRaSH are supported; regex execution is time bounded.
func NewFormatScorer(defs []core.CustomFormat) (*FormatScorer, error) {
	if len(defs) > 1000 {
		return nil, fmt.Errorf("custom formats: maximum 1000 definitions")
	}
	s := &FormatScorer{matches: lru.New(lru.Options[formatMatchKey, []FormatMatch]{
		MaxEntries: 2048,
		MaxCost:    2 << 20,
		Cost: func(key formatMatchKey, matches []FormatMatch) int64 {
			return int64(len(key.name) + len(key.title) + len(key.group) + len(key.edition) +
				len(key.original) + len(key.languages) + 48*cap(matches) + 192)
		},
	})}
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
		groupIndex := make(map[string]int)
		var specs []compiledSpec
		for _, spec := range d.Specifications {
			c := compiledSpec{def: spec, sonarr: d.App == AppSonarr}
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
			case "ResolutionSpecification", "SourceSpecification", "QualityModifierSpecification", "SizeSpecification", "LanguageSpecification":
				if spec.Implementation == "SizeSpecification" {
					for _, key := range []string{"min", "max"} {
						if raw, ok := spec.Fields[key]; ok {
							var value float64
							if json.Unmarshal(raw, &value) != nil || value < 0 {
								return nil, fmt.Errorf("custom format %q: invalid size bound", d.Name)
							}
						}
					}
				} else {
					var value int
					if json.Unmarshal(spec.Fields["value"], &value) != nil {
						return nil, fmt.Errorf("custom format %q: numeric native specification value required", d.Name)
					}
					if (spec.Implementation == "LanguageSpecification" && !knownLanguageValue(value)) || (spec.Implementation == "SourceSpecification" && (value < 0 || value > maxSource)) || (spec.Implementation == "QualityModifierSpecification" && (value < 0 || value > 5)) {
						return nil, fmt.Errorf("custom format %q: unsupported native enum value %d", d.Name, value)
					}
				}
			default:
				return nil, fmt.Errorf("custom format %q: unsupported specification %q", d.Name, spec.Implementation)
			}
			specs = append(specs, c)
			index, ok := groupIndex[spec.Implementation]
			if !ok {
				index = len(f.groups)
				groupIndex[spec.Implementation] = index
				f.groups = append(f.groups, compiledSpecGroup{regex: c.re != nil})
			}
			g := &f.groups[index]
			if spec.Required {
				g.required = append(g.required, c)
			} else {
				g.optional = append(g.optional, c)
			}
		}
		// Native facts can disqualify a format before it needs any regex.
		sort.SliceStable(f.groups, func(i, j int) bool {
			return !f.groups[i].regex && f.groups[j].regex
		})
		f.revision = recognisesRevision(specs)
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

func fieldNumber(s core.FormatSpecification, k string) float64 {
	var v float64
	_ = json.Unmarshal(s.Fields[k], &v)
	return v
}
func specMatch(s compiledSpec, r core.Release, original string) (bool, error) {
	switch s.def.Implementation {
	case "ReleaseTitleSpecification":
		return s.re.MatchString(r.Name)
	case "ReleaseGroupSpecification":
		return s.re.MatchString(r.Info.Group)
	case "EditionSpecification":
		return s.re.MatchString(r.Info.Edition)
	}
	value := fieldNumber(s.def, "value")
	switch s.def.Implementation {
	case "ResolutionSpecification":
		return r.Info.Height == int(value), nil
	case "SourceSpecification":
		if s.sonarr {
			// Sonarr's source enum: Unknown=0, Television=1, TelevisionRaw=2,
			// Web=3, WebRip=4, DVD=5, Bluray=6, BlurayRaw=7 (remuxes).
			source := map[core.Source]int{core.SourceHDTV: 1, core.SourceWEBDL: 3, core.SourceWEBRip: 4, core.SourceDVD: 5, core.SourceBluRay: 6, core.SourceRemux: 7}[r.Info.Source]
			return source == int(value), nil
		}
		// Radarr's source enum: Unknown=0, CAM=1, TS=2, TC=3, WORKPRINT=4, DVD=5,
		// TV=6, WEB-DL=7, WEBRip=8, BluRay=9.
		source := map[core.Source]int{core.SourceCam: 1, core.SourceScreener: 5, core.SourceDVD: 5, core.SourceHDTV: 6, core.SourceWEBDL: 7, core.SourceWEBRip: 8, core.SourceBluRay: 9, core.SourceRemux: 9}[r.Info.Source]
		return source == int(value), nil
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
		return modifier == int(value), nil
	case "SizeSpecification":
		if r.Size <= 0 {
			return false, nil
		}
		gib := float64(r.Size) / (1 << 30)
		min, max := fieldNumber(s.def, "min"), fieldNumber(s.def, "max")
		return gib >= min && (max == 0 || gib <= max), nil
	case "LanguageSpecification":
		var name string
		_ = json.Unmarshal(s.def.Fields["value"], &name)
		if name == "" {
			name = starrLanguages[int(value)]
			if int(value) == languageOriginal {
				// Like Radarr, Original compares against the title's original
				// language when known; otherwise it matches no language.
				name = original
			}
		}
		var except bool
		_ = json.Unmarshal(s.def.Fields["exceptLanguage"], &except)
		name = formatLanguageName(name)
		for _, l := range r.Info.Languages {
			same := name != "" && strings.EqualFold(formatLanguageName(l), name)
			if same != except {
				return true, nil
			}
		}
		return false, nil
	}
	return false, nil
}

// Starr uses Spanish/Portuguese for both an unspecified region and the
// European variant, with separate enums for Latino/Brazilian. Keep those
// imported rules compatible while quality-profile preferences distinguish
// explicit es-ES and pt-PT from their region-neutral es and pt counterparts.
func formatLanguageName(name string) string {
	name = releaseparse.LanguageName(name)
	switch name {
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

func (s *FormatScorer) scoreFormats(r core.Release, scores map[string]int, original string) (int, []FormatMatch, error) {
	if len(s.formats) == 0 {
		return 0, nil, nil
	}
	var languages []byte
	for _, language := range r.Info.Languages {
		languages = strconv.AppendQuote(languages, language)
	}
	key := formatMatchKey{
		name: r.Name, title: r.Info.Title, group: r.Info.Group, edition: r.Info.Edition,
		original: original, languages: string(languages),
		height: r.Info.Height, source: r.Info.Source, size: r.Size,
	}
	s.matchMu.Lock()
	matches, ok := s.matches.Get(key)
	s.matchMu.Unlock()
	if !ok {
		var err error
		matches, err = s.matchFormats(r, original)
		if err != nil {
			return 0, nil, err
		}
		s.matchMu.Lock()
		s.matches.Add(key, matches)
		s.matchMu.Unlock()
	}

	total := 0
	scored := slices.Clone(matches)
	for i := range scored {
		scored[i].Score = scores[scored[i].ID]
		total += scored[i].Score
	}
	return total, scored, nil
}

func (s *FormatScorer) matchFormats(r core.Release, original string) ([]FormatMatch, error) {
	var matches []FormatMatch
	// Each app's release-title form, built once per app.
	byApp := map[string]*core.Release{}
formats:
	for _, f := range s.formats {
		in := byApp[f.def.App]
		if in == nil {
			rel := titleInput(f.def.App, r)
			in = &rel
			byApp[f.def.App] = in
		}
		for _, group := range f.groups {
			match, err := group.matches(*in, original)
			if err != nil {
				return nil, fmt.Errorf("custom format %q: %w", f.def.Name, errFormatTimeout)
			}
			if !match {
				continue formats
			}
		}
		matches = append(matches, FormatMatch{ID: f.def.ID, Name: f.def.Name, revision: f.revision})
	}
	return matches, nil
}

func (g compiledSpecGroup) matches(r core.Release, original string) (bool, error) {
	// All required specs must match. When there are no required specs, one
	// optional match is enough for the group.
	if len(g.required) > 0 {
		for _, spec := range g.required {
			match, err := specMatch(spec, r, original)
			if err != nil || match == spec.def.Negate {
				return false, err
			}
		}
		return true, nil
	}
	for _, spec := range g.optional {
		match, err := specMatch(spec, r, original)
		if err != nil || match != spec.def.Negate {
			return err == nil, err
		}
	}
	return false, nil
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

// recognisesRevision reports whether a format has a non-negated release-title
// rule that matches a Repack or Proper tag (TRaSH's "Repack/Proper",
// "Repack2", "Repack3").
func recognisesRevision(specs []compiledSpec) bool {
	for _, c := range specs {
		if c.def.Implementation != "ReleaseTitleSpecification" || c.def.Negate || c.re == nil {
			continue
		}
		for _, probe := range []string{"Movie.2020.REPACK.1080p", "Movie.2020.PROPER.1080p", "Movie.2020.REPACK2.1080p", "Movie.2020.REPACK3.1080p"} {
			if ok, _ := c.re.MatchString(probe); ok {
				return true
			}
		}
	}
	return false
}
