// Package rowtext renders built-in row titles in the requesting client's language.
package rowtext

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"unicode/utf16"

	"github.com/braedonsaunders/ether/web/src/i18n/locales"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

var supported = []string{
	"en", "cs", "da", "de", "es", "fi", "fr", "it", "ja", "ko", "nb", "nl",
	"pl", "pt-BR", "ru", "sv", "tr", "uk", "zh-CN", "zh-TW",
}

var catalogues sync.Map

// Locale selects the first supported language in preference order. Regional
// variants use the available catalogue for their language.
func Locale(preferences ...string) string {
	for _, preference := range preferences {
		tags, _, err := language.ParseAcceptLanguage(strings.ReplaceAll(preference, "_", "-"))
		if err != nil {
			continue
		}
		for _, tag := range tags {
			base, _ := tag.Base()
			switch base.String() {
			case "pt":
				return "pt-BR"
			case "no", "nn":
				return "nb"
			case "zh":
				script, _ := tag.Script()
				if script.String() == "Hant" {
					return "zh-TW"
				}
				return "zh-CN"
			default:
				for _, code := range supported {
					if code == base.String() {
						return code
					}
				}
			}
		}
	}
	return "en"
}

// Message is attached only to titles owned by Ether. English and custom text
// travel in the row's Title field. A nil message preserves that title verbatim.
type Message struct {
	Source string            `json:"source"`
	Args   map[string]string `json:"args,omitempty"`
}

func Label(source string) *Message {
	if !declared[source] {
		return nil
	}
	return &Message{Source: source}
}

func Template(source string, args ...string) *Message {
	m := &Message{Source: source, Args: make(map[string]string, len(args)/2)}
	for i := 0; i < len(args); i += 2 {
		m.Args[args[i]] = args[i+1]
	}
	return m
}

func (m *Message) Render(locale, fallback string) string {
	if m == nil || locale == "en" || locale == "" {
		return fallback
	}
	translation := lookup(locale, m.Source)
	if translation == "" {
		return fallback
	}
	replacements := make([]string, 0, 2*len(m.Args))
	for key, value := range m.Args {
		switch key {
		case "genre", "row", "theme":
			if translated := lookup(locale, value); translated != "" {
				value = translated
			}
		case "language":
			if name := display.Languages(language.Make(locale)).Name(language.Make(value)); name != "" {
				value = name
			}
		}
		replacements = append(replacements, "{"+key+"}", value)
	}
	return strings.NewReplacer(replacements...).Replace(translation)
}

func lookup(locale, source string) string {
	if cached, ok := catalogues.Load(locale); ok {
		return cached.(map[string]string)[messageKey(source)]
	}
	data, err := fs.ReadFile(locales.Files, locale+".json")
	if err != nil {
		return ""
	}
	// The catalogue also contains plural forms. Only plain strings are used
	// for row titles, so skip the plural objects.
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return ""
	}
	messages := make(map[string]string, len(raw))
	for key, value := range raw {
		var message string
		if json.Unmarshal(value, &message) == nil {
			messages[key] = message
		}
	}
	cached, _ := catalogues.LoadOrStore(locale, messages)
	return cached.(map[string]string)[messageKey(source)]
}

// Mirrors appkit-i18n's systemMessageKey, including its UTF-16 input.
func messageKey(source string) string {
	high, low := uint32(0xdeadbeef), uint32(0x41c6ce57)
	for _, unit := range utf16.Encode([]rune(source)) {
		high = (high ^ uint32(unit)) * 2654435761
		low = (low ^ uint32(unit)) * 1597334677
	}
	high = ((high ^ high>>16) * 2246822507) ^ ((low ^ low>>13) * 3266489909)
	low = ((low ^ low>>16) * 2246822507) ^ ((high ^ high>>13) * 3266489909)
	return fmt.Sprintf("m_%014x", uint64(low&2097151)<<32|uint64(high))
}
