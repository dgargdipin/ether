package mediabrowser

import (
	"errors"
	"strings"
)

var errBadSubtitle = errors.New("bad subtitle preference")

// Jellyfin and Emby share UserConfiguration.SubtitleMode. Smart is the
// foreign-audio setting Silo calls "auto".
func jellyfinSubtitleMode(mode string) (string, bool) {
	switch mode {
	case "off":
		return "None", true
	case "forced-only":
		return "OnlyForced", true
	case "always":
		return "Always", true
	case "foreign-only":
		return "Smart", true
	default:
		return "", false
	}
}

func etherSubtitleMode(mode string) (string, bool) {
	switch mode {
	case "None", "Default":
		return "off", true
	case "OnlyForced":
		return "forced-only", true
	case "Always":
		return "always", true
	case "Smart":
		return "foreign-only", true
	default:
		return "", false
	}
}

// Commas carry more than one language when a client sends them.
func parseSubtitleLanguages(posted string) ([]string, error) {
	posted = strings.TrimSpace(posted)
	if posted == "" {
		return []string{}, nil
	}
	if len(posted) > 200 {
		return nil, errBadSubtitle
	}
	parts := strings.Split(posted, ",")
	out := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || len(part) < 2 || len(part) > 15 || strings.ContainsAny(part, " /\\\t\r\n") {
			return nil, errBadSubtitle
		}
		key := strings.ToLower(part)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, part)
	}
	return out, nil
}
