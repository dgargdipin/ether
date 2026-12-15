package core

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Lyrics are a playable item's words: timed lines when the source has them,
// otherwise plain text. Any media class may have them (songs, podcasts).
type Lyrics struct {
	Lines        []LyricLine
	Plain        string
	Instrumental bool
	// Source names where they came from, for attribution ("LRCLIB").
	Source string
}

// LyricLine is one line: when it starts and ends (End is zero when unknown),
// its words with their own timing when the source has them, and optional
// translation and romanization lines.
type LyricLine struct {
	Start        time.Duration
	End          time.Duration
	Text         string
	Words        []LyricWord
	Translation  string
	Romanization string
}

// LyricWord is one word of a line and when it is sung (End zero when unknown).
type LyricWord struct {
	Start time.Duration
	End   time.Duration
	Text  string
	// TextStart and TextEnd are byte offsets in the normalized line. A
	// zero TextEnd means this word could not be located in the line text.
	TextStart int
	TextEnd   int
}

// lrcWord is an enhanced-LRC word stamp ("<mm:ss.xx>").
var lrcWord = regexp.MustCompile(`<(\d{1,3}):(\d{1,2})(?:[.:](\d{1,3}))?>`)

var lrcLine = regexp.MustCompile(`^((?:\[\d{1,3}:\d{1,2}(?:[.:]\d{1,3})?\])+)(.*)$`)
var lrcStamp = regexp.MustCompile(`\[(\d{1,3}):(\d{1,2})(?:[.:](\d{1,3}))?\]`)

// ParseLRC reads LRC timed lyrics, one line per stamp, in time order.
// Metadata and untimed lines are dropped. Enhanced LRC markers become
// word timings while the text between them is preserved.
func ParseLRC(lrc string) []LyricLine {
	var lines []LyricLine
	for _, raw := range strings.Split(lrc, "\n") {
		m := lrcLine.FindStringSubmatch(strings.TrimSpace(raw))
		if m == nil {
			continue
		}
		text, words := parseLRCWords(m[2])
		stamps := lrcStamp.FindAllStringSubmatch(m[1], -1)
		first := lrcTime(stamps[0][1], stamps[0][2], stamps[0][3])
		for _, stamp := range stamps {
			start := lrcTime(stamp[1], stamp[2], stamp[3])
			shift := start - first
			line := LyricLine{Start: start, Text: text, Words: append([]LyricWord(nil), words...)}
			for i := range line.Words {
				word := &line.Words[i]
				word.Start += shift
				if word.End != 0 {
					word.End += shift
				}
			}
			lines = append(lines, line)
		}
	}
	return NormalizeLyricLines(lines)
}

func parseLRCWords(text string) (string, []LyricWord) {
	stamps := lrcWord.FindAllStringSubmatchIndex(text, -1)
	if len(stamps) == 0 {
		return text, nil
	}

	var visible strings.Builder
	visible.WriteString(text[:stamps[0][0]])
	var words []LyricWord
	for i, stamp := range stamps {
		end := len(text)
		var endTime time.Duration
		if i+1 < len(stamps) {
			end = stamps[i+1][0]
			endTime = lrcIndexedTime(text, stamps[i+1])
		}
		part := text[stamp[1]:end]
		if word := strings.TrimSpace(part); word != "" {
			offset := visible.Len() + strings.Index(part, word)
			words = append(words, LyricWord{
				Start: lrcIndexedTime(text, stamp), End: endTime, Text: word,
				TextStart: offset, TextEnd: offset + len(word),
			})
		}
		visible.WriteString(part)
	}
	return visible.String(), words
}

func lrcIndexedTime(text string, stamp []int) time.Duration {
	fraction := ""
	if stamp[6] >= 0 {
		fraction = text[stamp[6]:stamp[7]]
	}
	return lrcTime(text[stamp[2]:stamp[3]], text[stamp[4]:stamp[5]], fraction)
}

func lrcTime(minutes, seconds, fraction string) time.Duration {
	m, _ := strconv.Atoi(minutes)
	s, _ := strconv.Atoi(seconds)
	ms, _ := strconv.Atoi(fraction)
	for n := len(fraction); n < 3; n++ {
		ms *= 10
	}
	return time.Duration(m)*time.Minute + time.Duration(s)*time.Second + time.Duration(ms)*time.Millisecond
}

// NormalizePlainLyrics preserves line breaks and interior spacing.
func NormalizePlainLyrics(text string) string {
	return strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
}

// NormalizeLyricLines sorts lines and resolves their timing and text spans
// in place. Explicit ends take precedence over inferred ends.
func NormalizeLyricLines(lines []LyricLine) []LyricLine {
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].Start < lines[j].Start })
	var nextStart time.Duration
	for i := len(lines) - 1; i >= 0; i-- {
		line := &lines[i]
		if i+1 < len(lines) && lines[i+1].Start > line.Start {
			nextStart = lines[i+1].Start
		}
		normalizeLyricWords(line)
		if line.End <= line.Start {
			line.End = nextStart
			if line.End <= line.Start {
				line.End = lyricTailEnd(line.Start, line.Words)
			}
		}
		endLyricWords(line)
	}
	return lines
}

// Give a final line with no end marker four seconds to display. If the
// source times its final word, use that word's end or allow time to sing it.
func lyricTailEnd(start time.Duration, words []LyricWord) time.Duration {
	if len(words) != 0 {
		last := words[len(words)-1]
		if last.End > last.Start {
			return last.End
		}
		start = last.Start
	}
	const tail = 4 * time.Second
	return min(start, math.MaxInt64-tail) + tail
}

func normalizeLyricWords(line *LyricLine) {
	left := strings.TrimLeftFunc(line.Text, unicode.IsSpace)
	leading := len(line.Text) - len(left)
	line.Text = strings.TrimRightFunc(left, unicode.IsSpace)

	if line.Text == "" {
		var text strings.Builder
		for _, word := range line.Words {
			if part := strings.TrimSpace(word.Text); part != "" {
				if text.Len() > 0 {
					text.WriteByte(' ')
				}
				text.WriteString(part)
			}
		}
		line.Text = text.String()
	}

	offset := 0
	words := line.Words[:0]
	for _, word := range line.Words {
		word.Text = strings.TrimSpace(word.Text)
		if word.Text == "" {
			continue
		}
		if word.TextEnd > 0 {
			word.TextStart -= leading
			word.TextEnd -= leading
		} else if at := strings.Index(line.Text[offset:], word.Text); at >= 0 {
			word.TextStart = offset + at
			word.TextEnd = word.TextStart + len(word.Text)
		}
		if word.TextEnd > 0 {
			offset = word.TextEnd
		}
		if word.Start < line.Start || (len(words) > 0 && word.Start < words[len(words)-1].Start) {
			continue
		}
		words = append(words, word)
	}
	line.Words = words
}

func endLyricWords(line *LyricLine) {
	words := line.Words
	nextStart := line.End
	for i := len(words) - 1; i >= 0; i-- {
		word := &words[i]
		if i+1 < len(words) && words[i+1].Start > word.Start {
			nextStart = min(line.End, words[i+1].Start)
		}
		if word.End <= word.Start {
			word.End = nextStart
		}
		word.End = min(word.End, line.End)
	}
	// A word starting at or after the line end has no display interval.
	for i, word := range words {
		if word.Start >= line.End {
			line.Words = words[:i]
			break
		}
	}
}
