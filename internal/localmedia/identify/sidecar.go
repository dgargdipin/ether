package identify

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

var subtitleExts = map[string]bool{
	"srt": true, "ass": true, "ssa": true, "vtt": true, "sub": true,
	"sup": true, "smi": true, "ttml": true, "sbv": true,
}

func isSubtitleFile(rel string, kind Kind) bool {
	return kind == KindSubtitle || subtitleExts[extOf(baseOf(rel))]
}

// trimPrefixFold trims base from name case-insensitively without slicing by
// byte length on mismatched Unicode foldings (such as Turkish İ).
func trimPrefixFold(name, base string) (string, bool) {
	if base == "" {
		return name, false
	}
	nr := []rune(name)
	br := []rune(base)
	if len(nr) < len(br) {
		return name, false
	}
	if strings.EqualFold(string(nr[:len(br)]), base) {
		return string(nr[len(br):]), true
	}
	return name, false
}

// parseSubtitleName extracts the language and flags from a subtitle
// file name of the form <videostem>[.<lang>][.forced|.sdh|.default].srt
// or scene-Subs style "2_English.srt". base is the owning video stem
// the caller matched it to ("" when unknown).
func parseSubtitleName(rel, base string) Sidecar {
	sc := Sidecar{RelPath: rel}
	name := stemOf(baseOf(rel)) // drop .srt etc.
	rest := name
	if trimmed, ok := trimPrefixFold(name, base); ok {
		rest = trimmed
	}
	// Tokens are dot/underscore separated; a leading track number
	// ("2_English") is skipped by the language scan below.
	tokens := strings.FieldsFunc(rest, func(r rune) bool {
		return r == '.' || r == '_' || r == '-' || r == ' '
	})
	sawHI := false
	for _, tok := range tokens {
		switch strings.ToLower(tok) {
		case "forced":
			sc.Forced = true
		case "sdh", "cc":
			sc.SDH = true
		case "hi":
			sawHI = true
		case "default":
			sc.Default = true
		}
	}
	// Language: try each dot/underscore/space part first so "pt-BR" and
	// "zh-Hant" survive tokenisation ("-" kept here). Skip flag tokens
	// (including "hi") so ".hi.en.srt" picks "en" + SDH instead of Hindi.
	parts := strings.FieldsFunc(rest, func(r rune) bool {
		return r == '.' || r == '_' || r == ' '
	})
	for _, part := range parts {
		if isSubtitleFlag(part) {
			continue
		}
		if lang := subtitleLanguage(part); lang != "" {
			sc.Language = lang
			break
		}
	}
	if sc.Language == "" {
		// Scene Subs files: "2_English.srt", "3_English_forced.srt".
		for _, tok := range tokens {
			if isSubtitleFlag(tok) {
				continue
			}
			if lang := subtitleLanguage(tok); lang != "" {
				sc.Language = lang
				break
			}
		}
	}
	if sawHI {
		if sc.Language != "" {
			// ".en.hi.srt" or ".hi.en.srt": "hi" is the hearing-impaired flag.
			sc.SDH = true
		} else {
			// Standalone ".hi.srt" with no other language is ISO 639-1 Hindi.
			sc.Language = "hi"
		}
	}
	return sc
}

func isSubtitleFlag(tok string) bool {
	switch strings.ToLower(tok) {
	case "forced", "sdh", "cc", "hi", "default":
		return true
	}
	return false
}

// subtitleLanguage maps one name token ("en", "eng", "English",
// "pt-BR", "zh-Hant") to a canonical BCP 47 tag, or "".
func subtitleLanguage(tok string) string {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return ""
	}
	if tag, ok := langtag.ParseBCP47(strings.ToLower(tok)); ok && looksLikeLanguage(tag.Primary) {
		out := tag.Primary
		if tag.Script != "" {
			out += "-" + titleCase(tag.Script)
		}
		if tag.Region != "" {
			out += "-" + strings.ToUpper(tag.Region)
		}
		return out
	}
	if langtag.Normalize(strings.ToLower(tok)) != "" {
		if tag, ok := langtag.ParseCompatible(strings.ToLower(tok)); ok && looksLikeLanguage(tag.Primary) {
			return tag.Primary
		}
	}
	// Full names: "English", "French", …
	if code := releaseparse.LanguageCode(tok); code != "" {
		return langtag.Normalize(strings.ToLower(code))
	}
	return ""
}

// looksLikeLanguage rejects tokens langtag parses structurally but
// that name no real language ("hi" is Hindi *and* the hearing-
// impaired flag; a 2-letter title word must not become a language).
// We accept only primaries releaseparse knows as a language name.
func looksLikeLanguage(primary string) bool {
	return releaseparse.KnownLanguage(primary)
}

func titleCase(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + strings.ToLower(s[1:])
}

// subtitleBase strips language and flag tokens from a subtitle stem
// so it can be matched against a video stem. When videoStems is provided,
// peeling stops as soon as the current stem matches an actual video in the
// directory (so dotted titles ending in ".No" or ".It" keep their sidecars).
func subtitleBase(rel string, videoStems map[string]bool) string {
	name := stemOf(baseOf(rel))
	if extOf(baseOf(rel)) == "idx" {
		// .idx itself is never emitted as a sidecar; its .sub is.
		return name
	}
	// Peel trailing .lang / .forced / .sdh / .default tokens.
	for {
		if videoStems[strings.ToLower(name)] {
			return name
		}
		i := strings.LastIndexAny(name, ".")
		if i < 0 {
			return name
		}
		tok := name[i+1:]
		if isSubtitleFlag(tok) || subtitleLanguage(tok) != "" {
			name = name[:i]
			continue
		}
		// "pt-BR" style tails arrive as one dot token; handled above
		// by subtitleLanguage. Anything else ends the peel.
		return name
	}
}
