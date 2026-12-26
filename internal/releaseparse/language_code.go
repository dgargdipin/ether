package releaseparse

import "strings"

// iso6391To2 maps ISO 639-1 codes to the ISO 639-2/B codes version
// names show ("en" -> "eng"), matching what probes report.
var iso6391To2 = map[string]string{
	"ar": "ara", "bg": "bul", "ca": "cat", "cs": "cze", "da": "dan", "de": "ger", "el": "gre", "en": "eng",
	"es": "spa", "et": "est", "fa": "per", "fi": "fin", "fr": "fre", "he": "heb", "hi": "hin", "hr": "hrv",
	"hu": "hun", "id": "ind", "is": "ice", "it": "ita", "ja": "jpn", "ko": "kor", "lt": "lit", "lv": "lav",
	"ms": "may", "nb": "nob", "nl": "dut", "nn": "nno", "no": "nor", "pl": "pol", "pt": "por", "ro": "rum",
	"ru": "rus", "sk": "slo", "sl": "slv", "sr": "srp", "sv": "swe", "ta": "tam", "te": "tel", "th": "tha",
	"tr": "tur", "uk": "ukr", "vi": "vie", "zh": "chi",
	"af": "afr", "bn": "ben", "bs": "bos", "ga": "gle", "ka": "geo", "kn": "kan", "mk": "mac", "ml": "mal",
	"mn": "mon", "mr": "mar", "rm": "roh", "sq": "alb", "tl": "tgl", "ur": "urd",
}

// LanguageCode is the short upper-case code a version name shows for a
// language: "english" -> "ENG", "pt-BR" -> "PT-BR". It returns "" for
// values that name no single known language ("multi", "dual", unknown),
// so a label never invents a language.
func LanguageCode(v string) string {
	name := LanguageName(v)
	switch name {
	case "", LanguageMulti, LanguageDual:
		return ""
	case LanguageFrenchFrance:
		return "FR-FR"
	case LanguageFrenchCanada:
		return "FR-CA"
	case LanguagePortugueseBrazil:
		return "PT-BR"
	case LanguagePortuguesePortugal:
		return "PT-PT"
	case LanguageSpanishLatino:
		return "ES-419"
	case LanguageSpanishSpain:
		return "ES-ES"
	}
	for code1, n := range isoLanguages {
		if n == name {
			if code2, ok := iso6391To2[code1]; ok {
				return strings.ToUpper(code2)
			}
		}
	}
	for _, tag := range languages {
		if tag.name == name && len(tag.token) == 3 && isASCIILetters(tag.token) {
			return strings.ToUpper(tag.token)
		}
	}
	return ""
}

func isASCIILetters(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return len(s) > 0
}

// LanguageCodesLabel joins the codes for langs in order ("ENG/JPN"),
// skipping duplicates and anything LanguageCode does not know.
func LanguageCodesLabel(langs []string) string {
	var out []string
	seen := map[string]bool{}
	for _, l := range langs {
		code := LanguageCode(l)
		if code == "" || seen[code] {
			continue
		}
		seen[code] = true
		out = append(out, code)
	}
	return strings.Join(out, "/")
}
