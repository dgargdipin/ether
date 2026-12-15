package plugins

import (
	"encoding/base64"
	"net/url"
	"regexp"
	"strings"
)

var (
	seasonKeyframesNameRe = regexp.MustCompile(`^[a-zA-Z_-][a-zA-Z0-9_-]{0,63}$`)
	seasonKeyframeStopRe  = regexp.MustCompile(`^(?:from|to|(?:\d+(?:\.\d+)?|\.\d+)%)$`)
	seasonMediaPreludeRe  = regexp.MustCompile(`^[a-zA-Z0-9\s,():._/-]{1,200}$`)
	seasonPropNameRe      = regexp.MustCompile(`^(?:--[a-zA-Z0-9_-]{1,63}|-(?:webkit|moz)-[a-z][a-z0-9-]{0,48}|[a-z][a-z0-9-]{0,48})$`)
	seasonImportantRe     = regexp.MustCompile(`(?i)\s*!\s*important\s*$`)
	seasonBase64Re        = regexp.MustCompile(`^[A-Za-z0-9+/=\s]+$`)
	seasonSVGEventAttrRe  = regexp.MustCompile(`(?i)(?:^|[\s/"'=])on[a-z]+\s*=`)
	seasonSVGXMLNSRe      = regexp.MustCompile(`(?i)\bxmlns(?::[a-z0-9_-]+)?\s*=\s*(?:"http://www\.w3\.org/2000/svg"|'http://www\.w3\.org/2000/svg'|"http://www\.w3\.org/1999/xlink"|'http://www\.w3\.org/1999/xlink')`)
)

// sanitizeSeasonCSS parses and filters plugin-supplied seasonal CSS so it can
// only decorate .ether-season::before and .ether-season::after (plus its own
// @keyframes and @media wrappers). Arbitrary selectors, @import/@font-face,
// external URLs, HTML tags, CSS escapes, and !important overrides are dropped.
func sanitizeSeasonCSS(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	clean := stripCSSComments(raw)
	return sanitizeSeasonRules(clean, 0)
}

// stripCSSComments removes /* ... */ comments while preserving quoted strings.
func stripCSSComments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		ch := s[i]
		if ch == '"' || ch == '\'' {
			end := scanCSSString(s, i)
			b.WriteString(s[i:end])
			i = end
			continue
		}
		if ch == '/' && i+1 < len(s) && s[i+1] == '*' {
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				break
			}
			b.WriteByte(' ')
			i += 2 + end + 2
			continue
		}
		b.WriteByte(ch)
		i++
	}
	return b.String()
}

// scanCSSString returns the index just past the string literal starting at i.
func scanCSSString(s string, i int) int {
	quote := s[i]
	i++
	for i < len(s) {
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == quote {
			return i + 1
		}
		i++
	}
	return len(s)
}

// scanCSSBlock reads a balanced { ... } block starting at '{' at index i.
// Returns the inner slice (excluding braces) and the index after '}'.
func scanCSSBlock(s string, i int) (string, int, bool) {
	if i >= len(s) || s[i] != '{' {
		return "", i, false
	}
	depth := 1
	start := i + 1
	i++
	for i < len(s) {
		ch := s[i]
		if ch == '"' || ch == '\'' {
			i = scanCSSString(s, i)
			continue
		}
		if ch == '{' {
			depth++
		} else if ch == '}' {
			depth--
			if depth == 0 {
				return s[start:i], i + 1, true
			}
		}
		i++
	}
	return "", len(s), false
}

func sanitizeSeasonRules(s string, depth int) string {
	if depth > 2 {
		return ""
	}
	var out strings.Builder
	i := 0
	for i < len(s) {
		for i < len(s) && isCSSSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			break
		}
		// Read prelude up to '{' or ';' (respecting strings and parens).
		start := i
		paren := 0
		var term byte
		for i < len(s) {
			ch := s[i]
			if ch == '"' || ch == '\'' {
				i = scanCSSString(s, i)
				continue
			}
			if ch == '(' {
				paren++
			} else if ch == ')' && paren > 0 {
				paren--
			} else if paren == 0 && (ch == '{' || ch == ';') {
				term = ch
				break
			}
			i++
		}
		prelude := strings.TrimSpace(s[start:i])
		if term == ';' {
			i++
			continue // drop statement at-rules such as @import, @charset, @namespace
		}
		if term != '{' {
			break
		}
		body, next, ok := scanCSSBlock(s, i)
		i = next
		if !ok || prelude == "" {
			continue
		}
		if strings.HasPrefix(prelude, "@") {
			if rule := sanitizeSeasonAtRule(prelude, body, depth); rule != "" {
				if out.Len() > 0 {
					out.WriteByte('\n')
				}
				out.WriteString(rule)
			}
			continue
		}
		sels, ok := allowedSeasonSelectors(prelude)
		if !ok {
			continue
		}
		decls := sanitizeSeasonDecls(body)
		if decls == "" {
			continue
		}
		if out.Len() > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(strings.Join(sels, ", "))
		out.WriteString(" { ")
		out.WriteString(decls)
		out.WriteString(" }")
	}
	return out.String()
}

func sanitizeSeasonAtRule(prelude, body string, depth int) string {
	rest := prelude[1:]
	sp := strings.IndexAny(rest, " \t\r\n(")
	if sp <= 0 {
		return ""
	}
	name := strings.ToLower(rest[:sp])
	arg := strings.TrimSpace(rest[sp:])
	switch name {
	case "keyframes":
		if !seasonKeyframesNameRe.MatchString(arg) {
			return ""
		}
		frames := sanitizeSeasonKeyframes(body)
		if frames == "" {
			return ""
		}
		return "@keyframes " + arg + " { " + frames + " }"
	case "media":
		if !seasonMediaPreludeRe.MatchString(arg) {
			return ""
		}
		inner := sanitizeSeasonRules(body, depth+1)
		if inner == "" {
			return ""
		}
		return "@media " + arg + " {\n" + inner + "\n}"
	default:
		return ""
	}
}

func sanitizeSeasonKeyframes(s string) string {
	var out strings.Builder
	i := 0
	for i < len(s) {
		for i < len(s) && isCSSSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			break
		}
		start := i
		for i < len(s) && s[i] != '{' && s[i] != ';' {
			if s[i] == '"' || s[i] == '\'' {
				i = scanCSSString(s, i)
				continue
			}
			i++
		}
		if i >= len(s) || s[i] != '{' {
			if i < len(s) {
				i++
			}
			continue
		}
		sel := strings.TrimSpace(s[start:i])
		body, next, ok := scanCSSBlock(s, i)
		i = next
		if !ok || sel == "" {
			continue
		}
		stops := strings.Split(sel, ",")
		cleanStops := make([]string, 0, len(stops))
		valid := true
		for _, st := range stops {
			st = strings.ToLower(strings.TrimSpace(st))
			if !seasonKeyframeStopRe.MatchString(st) {
				valid = false
				break
			}
			cleanStops = append(cleanStops, st)
		}
		if !valid || len(cleanStops) == 0 {
			continue
		}
		decls := sanitizeSeasonDecls(body)
		if decls == "" {
			continue
		}
		if out.Len() > 0 {
			out.WriteByte(' ')
		}
		out.WriteString(strings.Join(cleanStops, ", "))
		out.WriteString(" { ")
		out.WriteString(decls)
		out.WriteString(" }")
	}
	return out.String()
}

// allowedSeasonSelectors accepts only .ether-season::before and ::after
// (and their single-colon forms). Bare .ether-season and every other
// selector are rejected so decorations cannot touch page elements or
// Jellyfin Web's <body> element.
func allowedSeasonSelectors(prelude string) ([]string, bool) {
	parts := strings.Split(prelude, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		sel := strings.TrimSpace(p)
		switch sel {
		case ".ether-season::before", ".ether-season:before":
			out = append(out, ".ether-season::before")
		case ".ether-season::after", ".ether-season:after":
			out = append(out, ".ether-season::after")
		default:
			return nil, false
		}
	}
	return out, len(out) > 0
}

func sanitizeSeasonDecls(body string) string {
	var out []string
	i := 0
	for i < len(body) {
		start := i
		paren := 0
		for i < len(body) {
			ch := body[i]
			if ch == '"' || ch == '\'' {
				i = scanCSSString(body, i)
				continue
			}
			if ch == '(' {
				paren++
			} else if ch == ')' && paren > 0 {
				paren--
			} else if paren == 0 && ch == ';' {
				break
			}
			i++
		}
		rawDecl := strings.TrimSpace(body[start:i])
		if i < len(body) && body[i] == ';' {
			i++
		}
		if rawDecl == "" {
			continue
		}
		prop, val, ok := strings.Cut(rawDecl, ":")
		if !ok {
			continue
		}
		prop = strings.ToLower(strings.TrimSpace(prop))
		val = strings.TrimSpace(val)
		if !seasonPropNameRe.MatchString(prop) {
			continue
		}
		if prop == "behavior" || prop == "-moz-binding" {
			continue
		}
		// Strip !important so Ether's safety overrides always win.
		val = strings.TrimSpace(seasonImportantRe.ReplaceAllString(val, ""))
		if val == "" {
			continue
		}
		if prop == "pointer-events" && !strings.EqualFold(val, "none") {
			continue
		}
		if !safeSeasonCSSValue(val) {
			continue
		}
		out = append(out, prop+": "+val+";")
	}
	return strings.Join(out, " ")
}

func safeSeasonCSSValue(val string) bool {
	// Reject raw HTML tags, braces, NUL bytes, and CSS backslash escapes
	// (which can obfuscate url(), expression(), etc.).
	if strings.ContainsAny(val, "<\\{}\x00") {
		return false
	}
	lower := strings.ToLower(val)
	for _, bad := range []string{
		"expression(", "javascript:", "vbscript:", "attr(",
		"image-set(", "-webkit-image-set(", "cross-fade(", "-webkit-cross-fade(",
		"src(", "@import",
	} {
		if strings.Contains(lower, bad) {
			return false
		}
	}
	// Check every url(...) call: only safe inline data:image/ URIs are allowed.
	i := 0
	for i < len(val) {
		if val[i] == '"' || val[i] == '\'' {
			i = scanCSSString(val, i)
			continue
		}
		if i+4 <= len(val) && strings.EqualFold(val[i:i+3], "url") {
			if i == 0 || !isIdentChar(val[i-1]) {
				j := i + 3
				for j < len(val) && isCSSSpace(val[j]) {
					j++
				}
				if j < len(val) && val[j] == '(' {
					argStart := j + 1
					end := scanCSSParen(val, j)
					if end < 0 {
						return false
					}
					if !safeSeasonDataURL(val[argStart : end-1]) {
						return false
					}
					i = end
					continue
				}
			}
		}
		i++
	}
	return true
}

func scanCSSParen(s string, openIdx int) int {
	depth := 1
	i := openIdx + 1
	for i < len(s) {
		ch := s[i]
		if ch == '"' || ch == '\'' {
			i = scanCSSString(s, i)
			continue
		}
		if ch == '(' {
			depth++
		} else if ch == ')' {
			depth--
			if depth == 0 {
				return i + 1
			}
		}
		i++
	}
	return -1
}

func safeSeasonDataURL(rawArg string) bool {
	u := strings.TrimSpace(rawArg)
	if len(u) >= 2 && ((u[0] == '"' && u[len(u)-1] == '"') || (u[0] == '\'' && u[len(u)-1] == '\'')) {
		u = strings.TrimSpace(u[1 : len(u)-1])
	}
	meta, payload, ok := strings.Cut(u, ",")
	if !ok || payload == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(meta)) {
	case "data:image/svg+xml", "data:image/svg+xml;utf8", "data:image/svg+xml;charset=utf-8":
		decoded, err := url.PathUnescape(payload)
		if err != nil {
			return false
		}
		return safeSeasonSVG(decoded)
	case "data:image/svg+xml;base64", "data:image/svg+xml;charset=utf-8;base64":
		decoded, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(payload), ""))
		if err != nil {
			return false
		}
		return safeSeasonSVG(string(decoded))
	case "data:image/png;base64", "data:image/jpeg;base64", "data:image/gif;base64", "data:image/webp;base64":
		return seasonBase64Re.MatchString(payload)
	default:
		return false
	}
}

func safeSeasonSVG(svg string) bool {
	// Strip standard SVG/XLink xmlns declarations before checking for external URLs.
	stripped := seasonSVGXMLNSRe.ReplaceAllString(svg, "")
	lower := strings.ToLower(stripped)
	for _, bad := range []string{
		"<script", "<foreignobject", "<iframe", "<object", "<embed",
		"<link", "<meta", "<base", "<style", "<image", "<feimage",
		"javascript:", "vbscript:", "http://", "https://", "//", "@import",
	} {
		if strings.Contains(lower, bad) {
			return false
		}
	}
	return !seasonSVGEventAttrRe.MatchString(stripped)
}

func isCSSSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}
