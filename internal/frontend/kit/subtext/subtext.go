package subtext

import (
	"fmt"
	"html"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Cue is one subtitle cue.
type Cue struct {
	Start, End time.Duration
	Text       string
	// Settings carries WebVTT cue settings (placement such as
	// "line:0%,start align:center") derived from ASS alignment/position
	// overrides; empty means no authored placement.
	Settings string
	SourceID string `json:",omitempty"` // Optional identity of the authored event.
	ASSStyle string `json:",omitempty"` // ASS styling that is not represented in Text.
}

var (
	srtTimeRe = regexp.MustCompile(`^[ \t]*(\d+):(\d{2}):(\d{2})[,.](\d{1,3})\s*-->\s*(\d+):(\d{2}):(\d{2})[,.](\d{1,3})(?:[ \t]|$)`)
	// Speech providers can omit the hours and fraction. Bound the numeric
	// fields before converting them to durations.
	vttStamp  = `(?:(\d{1,6}):)?(\d{1,6}):(\d{1,2})(?:[,.](\d+))?`
	vttTimeRe = regexp.MustCompile(`^[ \t]*` + vttStamp + `[ \t]*-->[ \t]*` + vttStamp + `(?:[ \t].*)?$`)
	tagRe     = regexp.MustCompile(`\{\\[^}]*\}`)
	// blankLineRe matches the horizontal whitespace of a whitespace-only line.
	blankLineRe = regexp.MustCompile(`(?m)^[ \t\x{00a0}\x{feff}]+$`)
	htmlTagRe   = regexp.MustCompile(`</?([a-zA-Z]+)[^>]*>`)
	entityRe    = regexp.MustCompile(`^&(#\d+|#x[0-9a-fA-F]+|[a-zA-Z]+);`)
	// cueTimestampRe matches a WebVTT timestamp tag inside cue text
	// (<00:00:01.000>), used for karaoke-style progressive reveal.
	cueTimestampRe = regexp.MustCompile(`<(?:\d+:)?\d{2}:\d{2}[.,]\d{1,3}>`)
	// rubyNoteRe matches a ruby annotation (<rt>…</rt>) or its parenthesis
	// fallback (<rp>…</rp>), contents included: the annotation is a reading
	// aid for the base text, not dialogue.
	rubyNoteRe  = regexp.MustCompile(`(?is)<r[tp]\b[^>]*>.*?</r[tp]\s*>`)
	fontColorRe = regexp.MustCompile(`(?i)\bcolor\s*=\s*["']?([^"'\s>]+)`)
	fontColorOK = regexp.MustCompile(`^(?:#[0-9a-fA-F]{3,8}|[a-zA-Z]+)$`)
)

// CleanCueText folds cue text to the markup the cue model carries: <i>,
// <b>, <u> and <font color="…">. WebVTT class (<c.white>), voice (<v …>)
// and language (<lang …>) spans, ruby markup, in-cue timestamp tags, ASS
// override blocks and every other tag are dropped, keeping the text they
// wrapped (a ruby annotation's own text goes with its tags). Without
// this, an SRT converted from WebVTT captions — Netflix-derived
// OpenSubtitles files are the common case — serves its <c.…> tags
// literally to SRT players that know nothing of WebVTT classes (#616).
func CleanCueText(s string) string {
	if !strings.ContainsAny(s, "<{") {
		return s
	}
	s = tagRe.ReplaceAllString(s, "")
	s = rubyNoteRe.ReplaceAllString(s, "")
	s = cueTimestampRe.ReplaceAllString(s, "")
	fontDepth := 0
	return htmlTagRe.ReplaceAllStringFunc(s, func(tag string) string {
		m := htmlTagRe.FindStringSubmatch(tag)
		name := strings.ToLower(m[1])
		closing := strings.HasPrefix(tag, "</")
		switch name {
		case "i", "b", "u":
			if closing {
				return "</" + name + ">"
			}
			return "<" + name + ">"
		case "font":
			if closing {
				// Only close a font span that was actually kept open;
				// a dropped <font> (no usable colour) must not leave a
				// stray </font> behind.
				if fontDepth > 0 {
					fontDepth--
					return "</font>"
				}
				return ""
			}
			if cm := fontColorRe.FindStringSubmatch(tag); cm != nil && fontColorOK.MatchString(cm[1]) {
				fontDepth++
				return `<font color="` + cm[1] + `">`
			}
		case "br":
			if !closing {
				return "\n"
			}
		}
		return ""
	})
}

// HasForeignTags reports whether stored subtitle text carries markup the
// named format ("srt" or "vtt") must not be served with: any tag outside
// that format's set, or an in-cue WebVTT timestamp tag. Cached files
// written before cue text was cleaned at parse time are caught by this
// on read and re-rendered, so no migration pass is needed (#616).
func HasForeignTags(text, format string) bool {
	if cueTimestampRe.MatchString(text) {
		return true
	}
	for _, tag := range htmlTagRe.FindAllString(text, -1) {
		m := htmlTagRe.FindStringSubmatch(tag)
		switch strings.ToLower(m[1]) {
		case "i", "b", "u":
		case "font":
			if format != "srt" {
				return true
			}
			if !strings.HasPrefix(tag, "</") {
				cm := fontColorRe.FindStringSubmatch(tag)
				if cm == nil || !fontColorOK.MatchString(cm[1]) {
					return true
				}
			}
		default:
			return true
		}
	}
	return false
}

func durationAt(hours int64, remainder time.Duration) time.Duration {
	if hours < 0 || hours > (math.MaxInt64-int64(remainder))/int64(time.Hour) {
		return -1
	}
	return time.Duration(hours)*time.Hour + remainder
}

func ts(h, m, s, ms string) time.Duration {
	var hours int64
	if h != "" {
		var err error
		hours, err = strconv.ParseInt(h, 10, 64)
		if err != nil {
			return -1
		}
	}
	minutes, _ := strconv.Atoi(m)
	seconds, _ := strconv.Atoi(s)
	ms = ms[:min(len(ms), 3)]
	millis, _ := strconv.Atoi((ms + "000")[:3])
	return durationAt(hours, time.Duration(minutes)*time.Minute+time.Duration(seconds)*time.Second+time.Duration(millis)*time.Millisecond)
}

func firstWord(line string) string {
	word, _, _ := strings.Cut(strings.ReplaceAll(line, "\t", " "), " ")
	return word
}

func hasVTTHeader(text string) bool {
	line, _, _ := strings.Cut(text, "\n")
	return firstWord(line) == "WEBVTT"
}

// ParseCues parses SRT or WebVTT text (already UTF-8) into cues.
func ParseCues(text string) ([]Cue, error) {
	return requireCues(ParseCueDocument(text))
}

// ParseCueDocument parses SRT or WebVTT. A WebVTT document with a valid
// header and no cue blocks returns no cues and no error.
func ParseCueDocument(text string) ([]Cue, error) {
	text = normalizeText(text)
	if hasVTTHeader(text) {
		return parseTimedBlocks(text, vttTimeRe, true)
	}
	return parseSRT(text)
}

func requireCues(cues []Cue, err error) ([]Cue, error) {
	if err == nil && len(cues) == 0 {
		return nil, errNoCues
	}
	return cues, err
}

func parseVTT(text string) ([]Cue, error) {
	return requireCues(parseTimedBlocks(text, vttTimeRe, true))
}

func parseSRT(text string) ([]Cue, error) { return parseTimedBlocks(text, srtTimeRe, false) }

func parseTimedBlocks(text string, timing *regexp.Regexp, isVTT bool) ([]Cue, error) {
	// Whitespace-only separators still end a cue.
	text = blankLineRe.ReplaceAllString(text, "")
	emptyVTT := false
	if isVTT {
		header, rest, _ := strings.Cut(text, "\n\n")
		if firstWord(header) == "WEBVTT" && !strings.Contains(header, "\n") && !strings.Contains(header, "-->") {
			emptyVTT = true
			text = rest
		}
	}
	var cues []Cue
	for block := range strings.SplitSeq(text, "\n\n") {
		line, rest, _ := strings.Cut(strings.Trim(block, "\n"), "\n")
		if line == "" {
			continue
		}
		if isVTT {
			switch firstWord(line) {
			case "WEBVTT":
				emptyVTT = false
				continue
			case "NOTE", "STYLE", "REGION":
				continue
			}
			emptyVTT = false
		}
		// A cue may have an identifier before its timing line.
		if !strings.Contains(line, "-->") {
			line, rest, _ = strings.Cut(rest, "\n")
		}
		m := timing.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		start, end := ts(m[1], m[2], m[3], m[4]), ts(m[5], m[6], m[7], m[8])
		rawBody := rest
		body := strings.TrimSpace(CleanCueText(rawBody))
		if body == "" || start < 0 || end <= start {
			continue
		}
		settings := ""
		if isVTT {
			settings = vttTimingSettings(line)
		} else {
			// SRT bodies ripped from ASS sources carry literal override
			// blocks; placement survives cleaning as cue settings.
			settings = PlacementSettings(rawBody, 0, 0)
		}
		// A cue left holding only markup (e.g. an empty <c.…> span) has
		// nothing to show; dropping it keeps players from flashing a
		// blank caption.
		if strings.TrimSpace(htmlTagRe.ReplaceAllString(body, "")) == "" {
			continue
		}
		cues = append(cues, Cue{Start: start, End: end, Text: body, Settings: settings})
	}
	if len(cues) == 0 && !emptyVTT {
		return nil, errNoCues
	}
	return cues, nil
}

func formatTS(d time.Duration, sep byte) string {
	if d < 0 {
		d = 0
	}
	h := d / time.Hour
	m := (d % time.Hour) / time.Minute
	s := (d % time.Minute) / time.Second
	ms := (d % time.Second) / time.Millisecond
	return fmt.Sprintf("%02d:%02d:%02d%c%03d", h, m, s, sep, ms)
}

// framedCueText removes blank lines, which end a cue in both SRT and WebVTT.
func framedCueText(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	var body strings.Builder
	for line := range strings.SplitSeq(s, "\n") {
		if strings.TrimFunc(line, func(r rune) bool { return unicode.IsSpace(r) || r == '\ufeff' }) == "" {
			continue
		}
		if body.Len() > 0 {
			body.WriteByte('\n')
		}
		body.WriteString(line)
	}
	return body.String()
}

// RenderSRT renders cues as SubRip. Cue text is cleaned here as well as
// at parse time, so cues built by other paths (extracted embedded
// tracks, cached cue windows) cannot leak WebVTT spans into SRT either.
func RenderSRT(cues []Cue) string {
	var sb strings.Builder
	for i, c := range cues {
		fmt.Fprintf(&sb, "%d\n%s --> %s\n%s\n\n", i+1, formatTS(c.Start, ','), formatTS(c.End, ','), framedCueText(CleanCueText(c.Text)))
	}
	return sb.String()
}

// vttText makes SRT cue text valid WebVTT: only <i>, <b> and <u> survive
// (SRT's <font color> is not VTT), bare "&" and "<" are escaped, and "-->"
// (forbidden in VTT cue text) is replaced.
func vttText(s string) string {
	s = CleanCueText(s)
	var b strings.Builder
	start := 0
	for _, loc := range htmlTagRe.FindAllStringIndex(s, -1) {
		writeVTTText(&b, s[start:loc[0]])
		switch tag := s[loc[0]:loc[1]]; tag {
		case "<i>", "</i>", "<b>", "</b>", "<u>", "</u>":
			b.WriteString(tag)
		}
		start = loc[1]
	}
	writeVTTText(&b, s[start:])
	return strings.ReplaceAll(b.String(), "--&gt;", "→")
}

func writeVTTText(b *strings.Builder, s string) {
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '&':
			if entityRe.MatchString(s[i:]) {
				b.WriteByte('&')
			} else {
				b.WriteString("&amp;")
			}
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '\x01', '\x02':
			// Drop control bytes from malformed source cues.
		default:
			b.WriteByte(c)
		}
	}
}

// RenderVTT renders cues as WebVTT.
func RenderVTT(cues []Cue) string {
	vtt, _ := RenderVTTBounded(cues, math.MaxInt)
	return vtt
}

// RenderVTTBounded renders a complete WebVTT track within maxBytes.
func RenderVTTBounded(cues []Cue, maxBytes int) (string, bool) {
	const header = "WEBVTT\n\n"
	if maxBytes < len(header) {
		return "", false
	}
	var sb strings.Builder
	sb.WriteString(header)
	for _, c := range cues {
		start, end := formatTS(c.Start, '.'), formatTS(c.End, '.')
		text := framedCueText(vttText(strings.ToValidUTF8(c.Text, "\uFFFD")))
		settings := ""
		if c.Settings != "" {
			settings = " " + c.Settings
		}
		if len(start)+len(end)+len(settings)+len(text)+len(" --> \n\n\n") > maxBytes-sb.Len() {
			return "", false
		}
		sb.WriteString(start)
		sb.WriteString(" --> ")
		sb.WriteString(end)
		sb.WriteString(settings)
		sb.WriteByte('\n')
		sb.WriteString(text)
		sb.WriteString("\n\n")
	}
	return sb.String(), true
}

var (
	overrideBlockRe = regexp.MustCompile(`\{([^}]*)\}`)
	assAlignRe      = regexp.MustCompile(`(?i)^an([1-9])$`)
	assAlignShortRe = regexp.MustCompile(`(?i)^a([1-9])$`)
	assPosRe        = regexp.MustCompile(`(?i)^pos\(([\d.]+),([\d.]+)\)`)
	assMoveRe       = regexp.MustCompile(`(?i)^move\(([\d.]+),([\d.]+),`)
	vttSettingRe    = regexp.MustCompile(`^(line|position|align|size):[^\s]+$`)
)

// PlacementSettings converts the ASS alignment/position overrides in text
// ({\an8}, {\pos(x,y)} — matched case-insensitively, as ripped sources
// write \AN8/\POS) to WebVTT cue settings with spec syntax
// ("line:0%,start"). playResX/playResY default to the ASS spec 384x288
// when unusable. Returns "" when the text carries no placement override.
func PlacementSettings(text string, playResX, playResY int) string {
	if playResX <= 0 {
		playResX = 384
	}
	if playResY <= 0 {
		playResY = 288
	}
	alignment := 0
	var posX, posY float64
	hasPos := false
	for _, block := range overrideBlockRe.FindAllStringSubmatch(text, -1) {
		for _, token := range strings.Split(block[1], "\\") {
			tag := strings.TrimSpace(token)
			switch {
			case assAlignRe.MatchString(tag):
				alignment, _ = strconv.Atoi(assAlignRe.FindStringSubmatch(tag)[1])
			case assAlignShortRe.MatchString(tag):
				alignment, _ = strconv.Atoi(assAlignShortRe.FindStringSubmatch(tag)[1])
			case assPosRe.MatchString(tag):
				m := assPosRe.FindStringSubmatch(tag)
				if x, err1 := strconv.ParseFloat(m[1], 64); err1 == nil {
					if y, err2 := strconv.ParseFloat(m[2], 64); err2 == nil {
						posX, posY, hasPos = x, y, true
					}
				}
			case assMoveRe.MatchString(tag):
				m := assMoveRe.FindStringSubmatch(tag)
				if x, err1 := strconv.ParseFloat(m[1], 64); err1 == nil {
					if y, err2 := strconv.ParseFloat(m[2], 64); err2 == nil {
						posX, posY, hasPos = x, y, true
					}
				}
			}
		}
	}
	alignWord := "center"
	switch alignment {
	case 1, 4, 7:
		alignWord = "start"
	case 3, 6, 9:
		alignWord = "end"
	}
	pct := func(v float64, of int) int {
		p := int(math.Round(v / float64(of) * 100))
		if p < 0 {
			return 0
		}
		if p > 100 {
			return 100
		}
		return p
	}
	var settings []string
	if hasPos {
		lineAlign := "center"
		switch {
		case alignment >= 7:
			lineAlign = "start"
		case alignment >= 1 && alignment <= 3:
			lineAlign = "end"
		}
		settings = append(settings,
			fmt.Sprintf("line:%d%%,%s", pct(posY, playResY), lineAlign),
			fmt.Sprintf("position:%d%%", pct(posX, playResX)),
			"align:"+alignWord)
	} else if alignment >= 7 {
		settings = append(settings, "line:0%,start", "align:"+alignWord)
	} else if alignment >= 4 && alignment <= 6 {
		settings = append(settings, "line:50%,center", "align:"+alignWord)
	} else if alignment >= 1 {
		settings = append(settings, "align:"+alignWord)
	}
	return strings.Join(settings, " ")
}

// vttTimingSettings keeps the cue-setting tokens trailing a WebVTT timing
// line so placement survives a parse/render round trip (timestamp shifts).
func vttTimingSettings(line string) string {
	arrow := strings.Index(line, "-->")
	if arrow < 0 {
		return ""
	}
	var kept []string
	for _, token := range strings.Fields(line[arrow+3:]) {
		if vttSettingRe.MatchString(token) {
			kept = append(kept, token)
		}
	}
	return strings.Join(kept, " ")
}

// ASSHeader is the script header RenderASS writes: FFmpeg's own header for
// a converted text track (PlayRes 384x288, one "Default" style), so a
// player that restyles "Default" (Plex Web's subtitle colour, size and
// position settings) treats it like the converted stream PMS sends.
const ASSHeader = "[Script Info]\n; Script generated by Ether\nScriptType: v4.00+\nPlayResX: 384\nPlayResY: 288\nScaledBorderAndShadow: yes\nYCbCr Matrix: None\n\n" +
	"[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n" +
	"Style: Default,Arial,16,&Hffffff,&Hffffff,&H0,&H0,0,0,0,0,100,100,0,0,1,1,0,2,10,10,10,1\n\n" +
	"[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n"

// RenderASS renders cues as an ASS script with ASSHeader: <i>, <b> and <u>
// become override tags, other markup is dropped and line breaks are \N.
func RenderASS(cues []Cue) string {
	var sb strings.Builder
	sb.WriteString(ASSHeader)
	for _, c := range cues {
		fmt.Fprintf(&sb, "Dialogue: 0,%s,%s,Default,,0,0,0,,%s\n", FormatASSTimestamp(c.Start), FormatASSTimestamp(c.End), assText(c.Text))
	}
	return sb.String()
}

// FormatASSTimestamp formats a duration as an ASS timestamp, H:MM:SS.cc.
func FormatASSTimestamp(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	cs := int64(d / (10 * time.Millisecond))
	return fmt.Sprintf("%d:%02d:%02d.%02d", cs/360000, cs/6000%60, cs/100%60, cs%100)
}

func assText(s string) string {
	s = CleanCueText(s)
	var b strings.Builder
	start := 0
	for _, loc := range htmlTagRe.FindAllStringIndex(s, -1) {
		b.WriteString(assLiteral(s[start:loc[0]]))
		tag := s[loc[0]:loc[1]]
		switch tag {
		case "<i>", "<b>", "<u>":
			b.WriteString(`{\` + tag[1:2] + `1}`)
		case "</i>", "</b>", "</u>":
			b.WriteString(`{\` + tag[2:3] + `0}`)
		}
		start = loc[1]
	}
	b.WriteString(assLiteral(s[start:]))
	s = strings.ReplaceAll(strings.ReplaceAll(b.String(), "\r\n", "\n"), "\r", "\n")
	return strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", `\N`)
}

func assLiteral(s string) string {
	return tagRe.ReplaceAllString(html.UnescapeString(s), "")
}
