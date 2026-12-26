package rowtext

import (
	"slices"
	"strconv"
	"strings"
)

// ContinueShelfLocale normalizes a language preference for plugin continuation rows.
func ContinueShelfLocale(header string) string {
	header = strings.TrimSpace(header)
	if header == "" {
		return "en"
	}
	bestLocale := ""
	bestQ := -1.0
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		tag := part
		q := 1.0
		if semi := strings.IndexByte(part, ';'); semi >= 0 {
			tag = strings.TrimSpace(part[:semi])
			for _, param := range strings.Split(part[semi+1:], ";") {
				param = strings.TrimSpace(param)
				if strings.HasPrefix(strings.ToLower(param), "q=") {
					if parsed, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64); err == nil {
						q = parsed
					}
				}
			}
		}
		if q <= 0 || q <= bestQ {
			continue
		}
		if loc := canonicalContinueLocale(tag); loc != "" {
			bestLocale = loc
			bestQ = q
		}
	}
	if bestLocale == "" {
		return "en"
	}
	return bestLocale
}

func canonicalContinueLocale(tag string) string {
	tag = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(tag), "_", "-"))
	if tag == "" || tag == "*" {
		return ""
	}
	parts := strings.Split(tag, "-")
	base := parts[0]
	switch base {
	case "zh":
		for _, sub := range parts[1:] {
			if sub == "tw" || sub == "hk" || sub == "mo" || sub == "hant" {
				return "zh-TW"
			}
		}
		return "zh-CN"
	case "pt":
		return "pt-BR"
	case "no", "nb", "nn":
		return "nb"
	}
	if slices.Contains(supported, base) {
		return base
	}
	return ""
}
