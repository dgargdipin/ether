package subtext

import (
	"errors"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

func recognizesASS(text string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, ";") {
			continue
		}
		switch strings.ToLower(line) {
		case "[script info]", "[events]", "[v4 styles]", "[v4+ styles]", "[v4++ styles]":
			return true
		}
		return false
	}
	return false
}

func assEventFields(fields []string) bool {
	// The final Text field may contain commas.
	if len(fields) < 3 || fields[len(fields)-1] != "text" {
		return false
	}
	start, end := 0, 0
	for _, field := range fields {
		switch field {
		case "start":
			start++
		case "end":
			end++
		}
	}
	return start == 1 && end == 1
}

// ParseASS converts Dialogue events using the declared Format field. Styling,
// positioning and karaoke effects are deliberately dropped for text fallbacks.
func ParseASS(text string) ([]Cue, error) {
	var out []Cue
	var decoder ASSDecoder
	for line := range strings.SplitSeq(normalizeText(text), "\n") {
		if cue, ok := decoder.Line(line); ok {
			out = append(out, cue)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no ASS dialogue cues found")
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Start < out[j].Start })
	return out, nil
}

// ParseASSTimestamp reads an ASS dialogue timestamp.
func ParseASSTimestamp(raw string) time.Duration {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 3 {
		return -1
	}
	h, e1 := strconv.ParseInt(parts[0], 10, 64)
	m, e2 := strconv.ParseInt(parts[1], 10, 32)
	sec, e3 := strconv.ParseFloat(parts[2], 64)
	if e1 != nil || e2 != nil || e3 != nil || h < 0 || h > math.MaxInt64/int64(time.Hour) || m < 0 || m > 59 || math.IsNaN(sec) || math.IsInf(sec, 0) || sec < 0 || sec >= 60 {
		return -1
	}
	// Round to whole milliseconds: 2.01 s is 2.009999999 s in float64, which
	// would truncate to a cue one millisecond early.
	return durationAt(h, time.Duration(m)*time.Minute+time.Duration(math.Round(sec*1000))*time.Millisecond)
}

var (
	// assDrawRe finds an ASS drawing mode tag: \p1 and up start drawing,
	// and \p0 or a style reset ends it. \pos and \pbo do not match.
	assDrawRe = regexp.MustCompile(`\\(?:p(\d+)|r[^\\}]*)`)
)

var assLineBreaks = strings.NewReplacer(`\N`, "\n", `\n`, "\n", `\h`, " ")

var assStyleTag = regexp.MustCompile(`^([ibu])([01])\s*$`)

// ASSDialogueText converts an ASS event's text field to cue text. When
// keepStyles is set, basic bold, italic and underline overrides become markup.
func ASSDialogueText(body string, keepStyles bool) string {
	body = StripASSDrawings(body)
	if keepStyles {
		var active []byte
		var out strings.Builder
		at := 0
		for _, block := range tagRe.FindAllStringIndex(body, -1) {
			out.WriteString(body[at:block[0]])
			at = block[1]
			next := append([]byte(nil), active...)
			for _, tag := range strings.Split(body[block[0]+1:block[1]-1], `\`) {
				match := assStyleTag.FindStringSubmatch(tag)
				if match == nil {
					continue
				}
				style := match[1][0]
				i := slices.Index(next, style)
				if match[2] == "1" && i < 0 {
					next = append(next, style)
				} else if match[2] == "0" && i >= 0 {
					next = slices.Delete(next, i, i+1)
				}
			}
			common := 0
			for common < min(len(active), len(next)) && active[common] == next[common] {
				common++
			}
			for i := len(active) - 1; i >= common; i-- {
				out.WriteString("</" + string(active[i]) + ">")
			}
			for _, style := range next[common:] {
				out.WriteString("<" + string(style) + ">")
			}
			active = next
		}
		out.WriteString(body[at:])
		for i := len(active) - 1; i >= 0; i-- {
			out.WriteString("</" + string(active[i]) + ">")
		}
		body = out.String()
	}
	body = tagRe.ReplaceAllString(body, "")
	return CleanCueText(assLineBreaks.Replace(body))
}

// StripASSDrawings removes the text an ASS line draws in drawing mode
// (typeset sign backgrounds, masks): from an override block with \p1 or
// higher up to one with \p0 or a style reset, the text is vector path commands such as
// "m 0 0 l 100 0", never words. Text before and after a drawing in the same
// line is kept, and override blocks are left for tagRe.
func StripASSDrawings(body string) string {
	if !strings.Contains(body, `\p`) {
		return body
	}
	var out strings.Builder
	drawing := false
	for body != "" {
		open := strings.IndexByte(body, '{')
		if open < 0 {
			if !drawing {
				out.WriteString(body)
			}
			break
		}
		if !drawing {
			out.WriteString(body[:open])
		}
		end := strings.IndexByte(body[open:], '}')
		if end < 0 {
			if !drawing {
				out.WriteString(body[open:])
			}
			break
		}
		block := body[open : open+end+1]
		for _, m := range assDrawRe.FindAllStringSubmatch(block, -1) {
			drawing = strings.TrimLeft(m[1], "0") != ""
		}
		out.WriteString(block)
		body = body[open+end+1:]
	}
	return out.String()
}
