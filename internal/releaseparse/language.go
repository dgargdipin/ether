package releaseparse

import (
	"regexp"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
)

// Language names are the release parser's lower-case English names
// ("french", "japanese"). A regional variant that release groups label
// separately carries its region after a hyphen ("spanish-latino",
// "portuguese-brazil"); its base is the part before the hyphen.
const (
	LanguageMulti              = "multi"
	LanguageDual               = "dual"
	LanguageFrenchFrance       = "french-france"
	LanguageFrenchCanada       = "french-canada"
	LanguageSpanishLatino      = "spanish-latino"
	LanguageSpanishSpain       = "spanish-spain"
	LanguagePortugueseBrazil   = "portuguese-brazil"
	LanguagePortuguesePortugal = "portuguese-portugal"
)

// subtitleTags declare subtitles in a language without claiming its audio
// ("VOSTFR" is the original audio with French subtitles).
var subtitleTags = []struct{ token, name string }{
	{"VOSTFR", "french"}, {"VOST", "french"}, {"SUBFRENCH", "french"}, {"STFR", "french"},
	{"VOSE", "spanish"}, {"SUBESP", "spanish"},
	{"LEGENDADO", LanguagePortugueseBrazil}, {"LEGENDADA", LanguagePortugueseBrazil}, {"LEGENDADOS", LanguagePortugueseBrazil}, {"LEGENDADAS", LanguagePortugueseBrazil},
	{"SUBITA", "italian"},
	{"ENGSUB", "english"}, {"ENGSUBS", "english"},
}

// isoLanguages names ISO 639-1 primaries the way release language tags
// are named.
var isoLanguages = map[string]string{"en": "english", "fr": "french", "es": "spanish", "de": "german", "it": "italian",
	"da": "danish", "nl": "dutch", "ja": "japanese", "is": "icelandic", "zh": "chinese", "ru": "russian", "uk": "ukrainian", "pl": "polish",
	"vi": "vietnamese", "sv": "swedish", "no": "norwegian", "nb": "norwegian", "nn": "norwegian", "fi": "finnish",
	"tr": "turkish", "pt": "portuguese", "ko": "korean", "hi": "hindi", "te": "telugu", "ta": "tamil", "ar": "arabic",
	"cs": "czech", "hu": "hungarian", "el": "greek", "th": "thai", "id": "indonesian", "cn": "chinese",
	"he": "hebrew", "lt": "lithuanian", "ro": "romanian", "bg": "bulgarian", "fa": "persian", "bn": "bengali",
	"sk": "slovak", "lv": "latvian", "ca": "catalan", "hr": "croatian", "sr": "serbian", "bs": "bosnian",
	"et": "estonian", "mk": "macedonian", "sl": "slovenian", "ml": "malayalam", "kn": "kannada", "sq": "albanian",
	"af": "afrikaans", "mr": "marathi", "tl": "tagalog", "ur": "urdu", "rm": "romansh", "mn": "mongolian",
	"ka": "georgian", "ga": "irish", "ms": "malay"}

var (
	reShortLanguageCode  = regexp.MustCompile(`(?i)\b[a-z]{2}(?:-(?:[a-z]{2}|\d{3}))?\b`)
	reAudioAfterLanguage = regexp.MustCompile(`(?i)^\s+(?:DDP?|AC3|EAC3|AAC|DTS(?:-HD)?|FLAC|TRUEHD|OPUS)(?:\+)?(?:[257] [01])?\b`)
	reJoinedLanguageTags = regexp.MustCompile(`(?i)\b[a-z]{3}(?:-[a-z]{3})+\b`)
)

// Scene names join explicit three-letter audio codes, as in ITA-SWE.
// Keep regional and subtitle syntax intact and preserve all byte offsets.
func splitJoinedLanguageTags(spaced string, floor int) string {
	if !strings.Contains(spaced, "-") {
		return spaced
	}
	var out []byte
	for _, loc := range reJoinedLanguageTags.FindAllStringIndex(spaced, -1) {
		start, end := loc[0], loc[1]
		if start <= floor || start > 0 && !isLangSep(spaced[start-1]) {
			continue
		}
		known := true
		for i := start; i < end; i += 4 {
			found := false
			for _, tag := range languages {
				if strings.EqualFold(tag.token, spaced[i:i+3]) {
					found = true
					break
				}
			}
			if !found {
				known = false
				break
			}
		}
		if known {
			if out == nil {
				out = []byte(spaced)
			}
			for i := start + 3; i < end; i += 4 {
				out[i] = ' '
			}
		}
	}
	if out != nil {
		return string(out)
	}
	return spaced
}

func shortLanguageName(code string) string {
	if reShortLanguageCode.FindString(code) != code {
		return ""
	}
	base, _, _ := strings.Cut(strings.ToLower(code), "-")
	if _, known := isoLanguages[base]; !known {
		return ""
	}
	return LanguageName(code)
}

// shortLanguageTags uses the shared ISO language vocabulary. A short code
// alone is ambiguous ("IT", "NO", country labels), so it declares audio
// only beside a codec. Explicit subtitle positions never declare audio.
func shortLanguageTags(spaced string, floor int, subs map[int]bool) (audio, subtitles []string) {
	for _, loc := range reShortLanguageCode.FindAllStringIndex(spaced, -1) {
		at := loc[0]
		if at <= floor || at > 0 && spaced[at-1] != ' ' {
			continue
		}
		code := spaced[at:loc[1]]
		name := shortLanguageName(code)
		if name == "" {
			continue
		}
		// Existing scene tags retain their own handling and language order.
		legacy := false
		for _, tag := range languages {
			if strings.EqualFold(code, tag.token) {
				legacy = true
				break
			}
			if strings.ContainsRune(tag.token, ' ') && at+len(tag.token) <= len(spaced) &&
				strings.EqualFold(spaced[at:at+len(tag.token)], tag.token) &&
				(at+len(tag.token) == len(spaced) || isLangSep(spaced[at+len(tag.token)]) || spaced[at+len(tag.token)] == '-') {
				legacy = true
				break
			}
		}
		if legacy {
			continue
		}
		if subs[at] {
			subtitles = append(subtitles, name)
		} else if reAudioAfterLanguage.MatchString(spaced[loc[1]:]) {
			audio = append(audio, name)
		}
	}
	return audio, subtitles
}

// latinAmerica lists the regions whose Spanish releases are labelled
// Latino (UN M.49 419 is Latin America and the Caribbean).
var latinAmerica = map[string]bool{"419": true, "mx": true, "ar": true, "co": true, "cl": true, "pe": true,
	"ve": true, "uy": true, "ec": true, "bo": true, "py": true, "cr": true, "pa": true, "gt": true,
	"hn": true, "sv": true, "ni": true, "do": true, "cu": true, "pr": true, "us": true}

// LanguageName names a language preference or code the way the parser
// names release languages: ISO 639 codes and BCP 47 tags ("fr", "fra",
// "es-419", "pt-BR"), parser names ("french", "Spanish-Latino") and the
// scene words for regional variants ("latino", "castellano", "brazilian").
// Unknown values are returned lower-cased.
func LanguageName(v string) string {
	s := strings.ToLower(strings.TrimSpace(v))
	switch s {
	case "":
		return ""
	case "french (france)":
		return LanguageFrenchFrance
	case "french (canada)", "canadian french":
		return LanguageFrenchCanada
	case "latino", "latam", "spanish (latino)", "spanish latino", "spanish (latin america)":
		return LanguageSpanishLatino
	case "castellano", "castilian", "spanish (spain)":
		return LanguageSpanishSpain
	case "brazilian", "brazilian portuguese", "portuguese (brazil)":
		return LanguagePortugueseBrazil
	case "portuguese (portugal)":
		return LanguagePortuguesePortugal
	}
	for _, tag := range languages {
		if strings.EqualFold(s, tag.token) {
			return tag.name
		}
	}
	if base, _, ok := strings.Cut(s, "-"); ok {
		if _, known := isoLanguages[base]; !known && len(base) > 3 {
			return s // already a parser name with a variant
		}
	}
	if len(s) > 3 && !strings.ContainsAny(s, "-_") {
		return s // a parser name ("french")
	}
	tag, ok := langtag.ParseBCP47(s)
	if !ok {
		return s
	}
	name, ok := isoLanguages[tag.Primary]
	if !ok {
		return tag.Primary
	}
	switch {
	case name == "french" && tag.Region == "fr":
		return LanguageFrenchFrance
	case name == "french" && tag.Region == "ca":
		return LanguageFrenchCanada
	case name == "spanish" && latinAmerica[tag.Region]:
		return LanguageSpanishLatino
	case name == "spanish" && tag.Region == "es":
		return LanguageSpanishSpain
	case name == "portuguese" && tag.Region == "br":
		return LanguagePortugueseBrazil
	case name == "portuguese" && tag.Region == "pt":
		return LanguagePortuguesePortugal
	}
	return name
}

// LanguageDisplayName formats a language code or canonical parser name for
// user-facing text (e.g. "en" -> "English", "spanish-latino" -> "Spanish (Latino)").
func LanguageDisplayName(v string) string {
	name := LanguageName(v)
	switch name {
	case "":
		return ""
	case LanguageFrenchFrance:
		return "French (France)"
	case LanguageFrenchCanada:
		return "French (Canada)"
	case LanguageSpanishLatino:
		return "Spanish (Latino)"
	case LanguageSpanishSpain:
		return "Spanish (Spain)"
	case LanguagePortugueseBrazil:
		return "Portuguese (Brazil)"
	case LanguagePortuguesePortugal:
		return "Portuguese (Portugal)"
	}
	parts := strings.Split(name, "-")
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, "-")
}

// MergeStatedAudio returns info's audio languages with the audio languages
// a source states outside the release name (an indexer's language
// attributes) added as canonical names. A stated language the name already
// carries, in any regional variant, is not added again; MULTI and DUAL are
// never stated this way. A language the name declares only for subtitles
// (VOSTFR, SUBFRENCH) is not audio, so the name's declaration wins. The
// name's languages keep their order first.
func MergeStatedAudio(info core.ReleaseInfo, stated []string) []string {
	if len(stated) == 0 {
		return info.Languages
	}
	out := slices.Clone(info.Languages)
	for _, l := range stated {
		if !KnownLanguage(l) {
			continue
		}
		name := LanguageName(l)
		same := func(have string) bool { return LanguageMatch(have, name) != LanguageNoMatch }
		if !slices.ContainsFunc(out, same) && !slices.ContainsFunc(info.SubtitleLanguages, same) {
			out = append(out, name)
		}
	}
	return out
}

// KnownLanguage reports whether v names a language the parser knows, in
// any form LanguageName accepts.
func KnownLanguage(v string) bool {
	name := LanguageName(v)
	if name == "" || name == LanguageMulti || name == LanguageDual {
		return false
	}
	for _, n := range isoLanguages {
		if n == name {
			return true
		}
	}
	for _, l := range languages {
		if l.name == name {
			return true
		}
	}
	for _, n := range flagLanguages {
		if n == name {
			return true
		}
	}
	switch name {
	case LanguageSpanishLatino, LanguageSpanishSpain, LanguagePortugueseBrazil, LanguagePortuguesePortugal:
		return true
	}
	return false
}

// LanguageBase is a language name without its regional variant.
func LanguageBase(name string) string {
	base, _, _ := strings.Cut(strings.ToLower(name), "-")
	return base
}

// Language match strengths (LanguageMatch).
const (
	LanguageNoMatch = iota
	// LanguageBaseMatch is the right language in another (or an unstated)
	// regional variant: Castilian or unlabelled Spanish for a Latino
	// preference.
	LanguageBaseMatch
	// LanguageExactMatch is the wanted language; a preference without a
	// variant accepts every variant of its language.
	LanguageExactMatch
)

// LanguageMatch reports how well a release language satisfies a wanted
// language. Both may be any form LanguageName accepts.
func LanguageMatch(release, want string) int {
	r, w := LanguageName(release), LanguageName(want)
	if r == "" || w == "" || LanguageBase(r) != LanguageBase(w) {
		return LanguageNoMatch
	}
	if r == w || !strings.Contains(w, "-") {
		return LanguageExactMatch
	}
	return LanguageBaseMatch
}

// flagLanguages maps the regional-indicator flags addons such as
// Torrentio print for a release's audio languages to language names.
// The Mexican flag is how those addons label Latino Spanish.
var flagLanguages = map[string]string{
	"GB": "english", "US": "english", "JP": "japanese", "RU": "russian", "IT": "italian", "PT": LanguagePortuguesePortugal,
	"BR": LanguagePortugueseBrazil, "ES": LanguageSpanishSpain, "MX": LanguageSpanishLatino, "KR": "korean", "CN": "chinese",
	"TW": "chinese", "HK": "chinese", "FR": "french", "DE": "german", "NL": "dutch", "IN": "hindi", "PL": "polish",
	"LT": "lithuanian", "LV": "latvian", "EE": "estonian", "CZ": "czech", "SK": "slovak", "SI": "slovenian",
	"HU": "hungarian", "RO": "romanian", "BG": "bulgarian", "RS": "serbian", "HR": "croatian", "UA": "ukrainian",
	"GR": "greek", "DK": "danish", "FI": "finnish", "SE": "swedish", "NO": "norwegian", "TR": "turkish",
	"SA": "arabic", "AE": "arabic", "IR": "persian", "IL": "hebrew", "VN": "vietnamese", "ID": "indonesian",
	"MY": "malay", "TH": "thai", "PH": "tagalog", "BA": "bosnian", "MK": "macedonian", "AL": "albanian", "GE": "georgian",
}

// FlagLanguages returns the languages named by flag emoji in text, in
// order of appearance. Unknown flags are ignored.
func FlagLanguages(text string) []string {
	var out []string
	seen := map[string]bool{}
	rs := []rune(text)
	for i := 0; i+1 < len(rs); i++ {
		a, b := rs[i], rs[i+1]
		if !isRegionalIndicator(a) || !isRegionalIndicator(b) {
			continue
		}
		code := string([]rune{'A' + (a - 0x1F1E6), 'A' + (b - 0x1F1E6)})
		i++ // a flag is two indicators; never pair across flags
		if name, ok := flagLanguages[code]; ok && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func isRegionalIndicator(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }

// parseSubtitleLanguages reads subtitle-only language declarations after
// floor (release metadata, not the title).
func parseSubtitleLanguages(spaced string, floor int) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range subtitleTags {
		if languageTagAfter(spaced, l.token, floor) && !seen[l.name] {
			seen[l.name] = true
			out = append(out, l.name)
		}
	}
	return out
}

// multiAudioAfter reports a MULTI audio tag after floor. "Multi-Subs" and
// "MULTi SUB" declare subtitles, not audio.
func multiAudioAfter(spaced string, floor int) bool {
	upper := upperASCII(spaced)
	for from := max(floor+1, 0); ; {
		i := tokenIndex(upper[from:], "MULTI")
		if i < 0 {
			return false
		}
		i += from
		if i > floor {
			rest := strings.TrimLeft(upper[i+len("MULTI"):], " -")
			if !strings.HasPrefix(rest, "SUB") {
				return true
			}
		}
		from = i + len("MULTI")
	}
}

// dualAudioKindAfter inspects DUAL tags after floor. In anime and English P2P
// releases, "Dual Audio" / "Dual-Audio" means original + English audio
// (LanguageMulti). In Latin American, Brazilian, and European scene/P2P
// releases (e.g. "DUAL-BiOMA"), a bare ".DUAL." tag without "Audio" means
// local dub + original language (LanguageDual) and does not imply English on
// a non-English film.
func dualAudioKindAfter(spaced string, floor int) string {
	upper := upperASCII(spaced)
	hasBareDual := false
	for from := max(floor+1, 0); ; {
		i := tokenIndex(upper[from:], "DUAL")
		if i < 0 {
			break
		}
		i += from
		if i > floor {
			rest := strings.TrimLeft(upper[i+len("DUAL"):], " -")
			if strings.HasPrefix(rest, "SUB") {
				from = i + len("DUAL")
				continue
			}
			if strings.HasPrefix(rest, "AUDIO") {
				return LanguageMulti
			}
			hasBareDual = true
		}
		from = i + len("DUAL")
	}
	if hasBareDual {
		return LanguageDual
	}
	return ""
}

// upperASCII upper-cases ASCII letters only, so byte offsets computed on the
// original string (floor) stay valid. strings.ToUpper can change the byte
// length of non-ASCII names (e.g. "ı" → "I"), which made slicing by the
// original offsets panic on some IPTV/VOD titles.
func upperASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'a' <= c && c <= 'z' {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}

// StripTrailingLanguage removes one scene language token from a parsed title.
// It is a fallback for identity gates handling previously parsed releases; it
// deliberately uses the scene vocabulary rather than arbitrary language names.
func StripTrailingLanguage(title string) (string, bool) {
	title = strings.TrimSpace(title)
	for _, tag := range languages {
		at := len(title) - len(tag.token)
		if at > 0 && title[at-1] == ' ' && strings.EqualFold(title[at:], tag.token) {
			stripped := strings.TrimSpace(title[:at])
			if stripped != "" {
				return stripped, true
			}
		}
	}
	return title, false
}
