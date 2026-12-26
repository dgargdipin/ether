package problems

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// AskPrompt is the question the console sends to Ask Ether for one
// problem: what happened, scrubbed for a model. Nothing leaves the server
// until the owner presses Ask Ether. Credentials, links, addresses, the
// exact secret values the server stores and indexer names are removed;
// viewers appear only as counts.
func (s *Service) AskPrompt(ctx context.Context, id string) (string, error) {
	p, err := s.Get(ctx, id)
	if err != nil {
		return "", err
	}
	redact := s.redactor()
	var b strings.Builder
	b.WriteString("Ether noticed a problem on my server. Explain in plain words what the evidence suggests. Include steps only when they use confirmed controls in the Ether console. If the evidence points to a server problem I cannot fix in the console, explain what happened and leave out repair steps.\n\n")
	b.WriteString(redact(explainPrompt(p)))
	return clip(b.String(), 16000), nil
}

// redactor returns the owner's secret-value redaction, or none.
func (s *Service) redactor() func(string) string {
	if s.opts.Redactor != nil {
		if r := s.opts.Redactor(); r != nil {
			return r
		}
	}
	return func(v string) string { return v }
}

// explainPrompt describes the problem with every value scrubbed. Indexer
// names are replaced, so a private indexer is never named to a model.
func explainPrompt(p *Problem) string {
	hide := hider(p)
	var b strings.Builder
	fmt.Fprintf(&b, "Problem %s: %s\n", p.Ref, Scrub(hide(p.Headline)))
	fmt.Fprintf(&b, "Kind: %s (severity %s, status %s)\n", p.Type, p.Severity, p.Status)
	fmt.Fprintf(&b, "Happened %d times between %s and %s.\n", p.Occurrences, p.FirstSeen.Format(time.RFC3339), p.LastSeen.Format(time.RFC3339))
	fmt.Fprintf(&b, "Affected: %d viewers, %d devices, %d Plays.\n", p.Affected.Viewers, p.Affected.Devices, p.Affected.Plays)
	if p.CameBack > 0 {
		fmt.Fprintf(&b, "It was resolved and came back %d times.\n", p.CameBack)
	}
	fmt.Fprintf(&b, "What Ether says: %s\n", Scrub(hide(p.SummaryText)))
	if len(p.AlreadyDone) > 0 {
		done := make([]string, 0, len(p.AlreadyDone))
		for _, l := range p.AlreadyDone {
			done = append(done, l.Label)
		}
		fmt.Fprintf(&b, "Ether already: %s.\n", strings.Join(done, "; "))
	}
	if len(p.Fixes) > 0 {
		labels := make([]string, 0, len(p.Fixes))
		for _, f := range p.Fixes {
			labels = append(labels, f.Label)
		}
		fmt.Fprintf(&b, "Suggested next steps in the console: %s.\n", strings.Join(labels, "; "))
	}
	if p.Error != "" {
		fmt.Fprintf(&b, "Latest error: %s\n", Scrub(hide(p.Error)))
	}
	b.WriteString("\nTimeline (most recent last):\n")
	steps := p.Timeline
	if len(steps) > 25 {
		steps = steps[len(steps)-25:]
	}
	lines := 0
	for _, e := range steps {
		fmt.Fprintf(&b, "- %s %s: %s", e.At.Format(time.RFC3339), e.Kind, Scrub(hide(e.Text)))
		if len(e.Detail) > 0 {
			b.WriteString(" [" + Scrub(hide(formatDetail(exportDetail(e.Detail)))) + "]")
		}
		b.WriteByte('\n')
		for _, l := range e.Logs {
			if lines >= 60 {
				break
			}
			l = exportLine(l)
			fmt.Fprintf(&b, "    log %s %s %s\n", l.Level, hide(l.Msg), hide(formatDetail(l.Attrs)))
			lines++
		}
	}
	return clip(b.String(), 16000)
}

// hider replaces indexer and viewer names with neutral words, so a private
// indexer is never named to a model and viewers appear only as counts.
func hider(p *Problem) func(string) string {
	var pairs []string
	add := func(name, as string) {
		if name = strings.TrimSpace(name); len(name) >= 2 {
			pairs = append(pairs, name, as)
		}
	}
	if p.Subject.Kind == "indexer" {
		add(p.Subject.Name, "the indexer")
	}
	if p.Subject.Kind == "viewer" || p.Subject.Kind == "account" {
		add(p.Subject.Name, "a viewer")
	}
	for _, e := range p.Timeline {
		add(e.Detail["indexer"], "the indexer")
		for _, k := range []string{"fromIndexer", "toIndexer"} {
			add(e.Detail[k], "the indexer")
		}
	}
	for _, v := range p.AffectedDetail.Viewers {
		add(v.Name, "a viewer")
	}
	if len(pairs) == 0 {
		return func(s string) string { return s }
	}
	r := strings.NewReplacer(pairs...)
	return r.Replace
}

func formatDetail(d map[string]string) string {
	keys := make([]string, 0, len(d))
	for k := range d {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+d[k])
	}
	return strings.Join(parts, " ")
}

// WriteBundle writes a scrubbed zip for support: the problem as JSON and a
// readable timeline with its log lines.
func (s *Service) WriteBundle(ctx context.Context, id string, w io.Writer) error {
	p, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	redact := s.redactor()
	clean := func(v string) string { return Scrub(redact(v)) }
	exported := *p
	exported.Client = nil
	exported.Headline = clean(p.Headline)
	exported.SummaryText = clean(p.SummaryText)
	exported.Error = clean(p.Error)
	exported.Timeline = make([]TimelineEntry, len(p.Timeline))
	for i, e := range p.Timeline {
		e.Text = clean(e.Text)
		e.TextKey, e.Count = "", 0
		if len(e.Detail) > 0 {
			e.Detail = exportDetail(e.Detail)
			for k, v := range e.Detail {
				e.Detail[k] = redact(v)
			}
		}
		logs := make([]LogLine, len(e.Logs))
		for j, l := range e.Logs {
			l = exportLine(l)
			l.Msg = redact(l.Msg)
			for k, v := range l.Attrs {
				l.Attrs[k] = redact(v)
			}
			logs[j] = l
		}
		e.Logs = logs
		exported.Timeline[i] = e
	}
	// Viewer names stay out of a file meant for someone else.
	exported.AffectedDetail = AffectedDetail{Viewers: []Ref{}, Devices: exported.AffectedDetail.Devices, Titles: exported.AffectedDetail.Titles}
	z := zip.NewWriter(w)
	f, err := z.Create("problem.json")
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(exported); err != nil {
		return err
	}
	f, err = z.Create("timeline.txt")
	if err != nil {
		return err
	}
	fmt.Fprintf(f, "%s\n%s\n\n", exported.Headline, exported.SummaryText)
	for _, e := range exported.Timeline {
		fmt.Fprintf(f, "%s  %-10s %s\n", e.At.Format(time.RFC3339), e.Kind, e.Text)
		if len(e.Detail) > 0 {
			fmt.Fprintf(f, "    %s\n", formatDetail(e.Detail))
		}
		for _, l := range e.Logs {
			fmt.Fprintf(f, "    %s %-5s %s %s\n", l.At.Format("15:04:05.000"), l.Level, l.Msg, formatDetail(l.Attrs))
		}
	}
	return z.Close()
}
