package xmltv

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestGuideWireGolden(t *testing.T) {
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	c := []frontend.LiveChannel{{ID: "first", Name: "A & B"}}
	p := []frontend.LiveProgramme{
		{ChannelID: "hidden", Start: start, End: start.Add(time.Hour), Title: "Hidden"},
		{ChannelID: "first", Start: start, End: start.Add(time.Hour), Title: "A < B", Summary: "A & B", EpisodeTitle: "Pilot", Season: 2, Episode: 3, Rating: "PG", Item: 123},
	}
	const want = `<?xml version="1.0" encoding="UTF-8"?>
<tv><channel id="first"><display-name>A &amp; B</display-name><icon src="https://ether.test/image/a?x=y&amp;h=z"></icon></channel><programme start="20261201120000 +0000" stop="20261201130000 +0000" channel="first"><title>A &lt; B</title><desc>A &amp; B</desc><sub-title>Pilot</sub-title><episode-num system="xmltv_ns">1.2.</episode-num><rating><value>PG</value></rating><icon src="https://ether.test/image/a?x=y&amp;h=z"></icon></programme></tv>`
	var out strings.Builder
	err := WriteM3U(&out, c, p, func(frontend.RatingKey, string, []frontend.Image) string {
		return "https://ether.test/image/a?x=y&h=z"
	})
	if err != nil || out.String() != want {
		t.Fatalf("guide wire format changed (%v):\n%s", err, out.String())
	}
}
