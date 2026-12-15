package builtin

import (
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/livetv"
)

type programmeExample struct {
	Title string `json:"title"`
	Scope string `json:"scope"`
	Name  string `json:"name,omitempty"`
	item  livetv.Item
}

// Sample in rounds so a long base playlist cannot crowd out blocks and pins.
// The first occurrence of a catalogue key wins in base, block, pin order
// within each round. Non-catalogue programmes use their slate and title.
func sampleChannelProgramming(c livetv.Channel, limit int) []programmeExample {
	type group struct {
		scope, name string
		items       []livetv.Item
	}
	groups := []group{{scope: "base", items: c.Items}}
	for _, b := range c.Blocks {
		groups = append(groups, group{"block", b.Name, b.Items})
	}
	for _, p := range c.Pins {
		groups = append(groups, group{"pin", p.Name, p.Items})
	}
	type identity struct {
		key   core.RatingKey
		slate string
		title string
	}
	seen := make(map[identity]bool)
	examples := make([]programmeExample, 0, limit)
	visited := 0
	for rank := 0; visited < limit; rank++ {
		start := visited
		for _, g := range groups {
			if rank >= len(g.items) {
				continue
			}
			it := g.items[rank]
			id := identity{key: it.Key}
			if it.Key == 0 {
				id.slate, id.title = it.Slate, it.Title
			}
			if !seen[id] {
				seen[id] = true
				examples = append(examples, programmeExample{it.Title, g.scope, g.name, it})
			}
			visited++
			if visited == limit {
				break
			}
		}
		if visited == start {
			break
		}
	}
	return examples
}

func channelReviewText(language string) func(extend.Text) string {
	locale := rowtext.Locale(language)
	return func(message extend.Text) string {
		return rowtext.Template(message.Source).Render(locale, message.Source)
	}
}

func describeChannelProgramming(c livetv.Channel, expanded bool, local func(extend.Text) string) string {
	state := local(extend.T("Enabled"))
	if !c.Enabled {
		state = local(extend.T("Disabled"))
	}
	tz := c.Timezone
	if tz == "" {
		tz = "UTC"
	}
	look := local(extend.T("None"))
	if c.Look != nil && c.Look.LookID != "" {
		look = c.Look.LookID
	}
	lines := []string{
		fmt.Sprintf("%s · %s · %s", c.Number, c.Name, state),
		local(extend.T("Time zone")) + " · " + tz,
		local(extend.T("Look")) + " · " + look,
	}
	if c.Mode != "" {
		mode := c.Mode
		switch c.Mode {
		case "order":
			mode = local(extend.T("In order"))
		case "shuffle":
			mode = local(extend.T("Shuffle"))
		case "random":
			mode = local(extend.T("Random order"))
		case "marathon":
			mode = local(extend.T("Series marathon"))
		case "newest":
			mode = local(extend.T("Newest first"))
		}
		lines = append(lines, mode)
	}
	if c.MarathonKey != 0 {
		lines = append(lines, fmt.Sprintf("%s · %d", local(extend.T("Series marathon")), c.MarathonKey))
	}
	count := func(items []livetv.Item, selected bool) string {
		n := fmt.Sprint(len(items))
		if !expanded && selected {
			n = local(extend.T("Unknown"))
		}
		return local(extend.T("Titles")) + " · " + n
	}
	selection := func(sources []livetv.ProgramSource, collection core.RatingKey, filter *core.Filter) string {
		switch {
		case len(sources) > 0:
			names := make([]string, 0, len(sources))
			for _, src := range sources {
				if src.Name != "" {
					names = append(names, src.Name)
				}
			}
			return " " + strings.TrimSpace(fmt.Sprintf("· %s · %d %s", local(extend.T("Sources")), len(sources), strings.Join(names, ", ")))
		case collection != 0:
			return fmt.Sprintf(" · %s %d", local(extend.T("Collection")), collection)
		case filter != nil:
			parts := []string{local(extend.T("Filter"))}
			if filter.Type != "" {
				switch filter.Type {
				case core.TypeMovie:
					parts = append(parts, local(extend.T("Movies")))
				case core.TypeShow:
					parts = append(parts, local(extend.T("Shows")))
				default:
					parts = append(parts, string(filter.Type))
				}
			}
			parts = append(parts, filter.Genres...)
			if filter.YearFrom != 0 || filter.YearTo != 0 {
				parts = append(parts, fmt.Sprintf("%d–%d", filter.YearFrom, filter.YearTo))
			}
			if filter.MinRating > 0 {
				parts = append(parts, fmt.Sprintf("%s %.1f+", local(extend.T("Rating")), filter.MinRating))
			}
			return " · " + strings.Join(parts, " · ")
		default:
			return ""
		}
	}
	base := count(c.Items, c.Collection != 0 || c.Filter != nil || len(c.Sources) > 0 || c.Personal != nil)
	lines = append(lines, base+selection(c.Sources, c.Collection, c.Filter))
	for _, b := range c.Blocks {
		line := fmt.Sprintf("%s %s · %s", b.Name, programmingWindow(b.Start, b.End, b.Days, local), count(b.Items, b.Collection != 0 || b.Filter != nil || len(b.Sources) > 0))
		lines = append(lines, line+selection(b.Sources, b.Collection, b.Filter))
	}
	for _, p := range c.Pins {
		line := fmt.Sprintf("%s %s %s · %s", p.Name, p.Date, programmingWindow(p.Start, p.End, p.Days, local), count(p.Items, len(p.Sources) > 0))
		lines = append(lines, strings.TrimSpace(line)+selection(p.Sources, 0, nil))
	}
	var titles []string
	for _, example := range sampleChannelProgramming(c, 12) {
		if example.Name != "" {
			titles = append(titles, fmt.Sprintf("%s (%s)", example.Title, example.Name))
		} else {
			titles = append(titles, example.Title)
		}
	}
	if len(titles) > 0 {
		lines = append(lines, strings.Join(titles, ", "))
	}
	return strings.Join(lines, "\n")
}

func programmingWindow(start, end int, days []int, local func(extend.Text) string) string {
	when := local(extend.T("Every day"))
	if len(days) > 0 {
		week := [...]extend.Text{extend.T("Sunday"), extend.T("Monday"), extend.T("Tuesday"), extend.T("Wednesday"), extend.T("Thursday"), extend.T("Friday"), extend.T("Saturday")}
		names := make([]string, 0, len(days))
		for _, day := range days {
			if day >= 0 && day <= 6 {
				names = append(names, local(week[day]))
			}
		}
		when = strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s %02d:%02d–%02d:%02d", when, start/60, start%60, end/60, end%60)
}
