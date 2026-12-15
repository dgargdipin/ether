package subtext

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

var (
	samiHeader = regexp.MustCompile(`(?i)^(?:<!doctype\s+sami[^>]*>\s*)?<sami(?:\s|>)`)
	powerDivX  = regexp.MustCompile(`^\{(\d+):(\d{2}):(\d{2})\}\{(\d+):(\d{2}):(\d{2})\}(.*)$`)
)

func recognizesSAMI(text string) bool { return samiHeader.MatchString(text) }

func parseSAMI(text string) ([]Cue, error) {
	if !recognizesSAMI(text) {
		return nil, errNoCues
	}
	z := html.NewTokenizer(strings.NewReader(text))
	var cues []Cue
	var body strings.Builder
	var start time.Duration = -1
	inBody := false
	flush := func(end time.Duration) {
		if start >= 0 && end > start {
			caption := strings.TrimSpace(CleanCueText(body.String()))
			if strings.TrimSpace(html.UnescapeString(htmlTagRe.ReplaceAllString(caption, ""))) != "" {
				cues = append(cues, Cue{Start: start, End: end, Text: caption})
			}
		}
		body.Reset()
	}
	for {
		switch kind := z.Next(); kind {
		case html.ErrorToken:
			// A final caption may have no clearing SYNC. Give it a
			// short display interval when no explicit end is present.
			tail := min(2*time.Second, time.Duration(1<<63-1)-max(start, 0))
			flush(start + tail)
			if len(cues) == 0 {
				return nil, errNoCues
			}
			return cues, nil
		case html.StartTagToken, html.SelfClosingTagToken, html.EndTagToken:
			tag := z.Token()
			switch tag.Data {
			case "body":
				inBody = kind != html.EndTagToken
			case "sync":
				if !inBody || kind == html.EndTagToken {
					continue
				}
				for _, attr := range tag.Attr {
					if attr.Key != "start" {
						continue
					}
					ms, err := strconv.ParseInt(strings.TrimSpace(attr.Val), 10, 64)
					if err == nil && ms >= 0 && ms <= (1<<63-1)/int64(time.Millisecond) {
						next := time.Duration(ms) * time.Millisecond
						flush(next)
						start = next
					}
					break
				}
			case "p":
				if inBody && kind == html.StartTagToken && body.Len() > 0 {
					body.WriteByte('\n')
				}
			case "br", "b", "i", "u", "font":
				if inBody && start >= 0 {
					body.WriteString(tag.String())
				}
			}
		case html.TextToken:
			if inBody && start >= 0 {
				body.WriteString(z.Token().String())
			}
		}
	}
}

func recognizesPowerDivX(text string) bool {
	line, _, _ := strings.Cut(text, "\n")
	return powerDivX.MatchString(line)
}

func parsePowerDivX(text string) ([]Cue, error) {
	var cues []Cue
	for line := range strings.SplitSeq(text, "\n") {
		m := powerDivX.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		start, end := ts(m[1], m[2], m[3], "0"), ts(m[4], m[5], m[6], "0")
		body := strings.TrimSpace(CleanCueText(strings.ReplaceAll(m[7], "|", "\n")))
		if start >= 0 && end > start && body != "" {
			cues = append(cues, Cue{Start: start, End: end, Text: body})
		}
	}
	if len(cues) == 0 {
		return nil, errNoCues
	}
	return cues, nil
}
