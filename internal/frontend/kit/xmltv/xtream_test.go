package xmltv

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestXMLTVWireGolden(t *testing.T) {
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	c := []frontend.LiveChannel{{ID: "first", Name: "A & B"}, {ID: "second", Name: "Second"}}
	p := []frontend.LiveProgramme{
		{ChannelID: "second", Start: start, End: start.Add(time.Hour), Title: "News"},
		{ChannelID: "first", Start: start, End: start.Add(time.Hour), Title: "A < B", Summary: "A & B"},
		{ChannelID: "first", Start: start, End: start, Title: "Invalid"},
	}
	const want = `<?xml version="1.0" encoding="UTF-8"?>
<tv><channel id="first"><display-name>A &amp; B</display-name></channel><channel id="second"><display-name>Second</display-name></channel><programme channel="first" start="20261201120000 +0000" stop="20261201130000 +0000"><title>A &lt; B</title><desc>A &amp; B</desc><icon src="https://ether.test/image/a?x=y&amp;h=z"></icon></programme><programme channel="second" start="20261201120000 +0000" stop="20261201130000 +0000"><title>News</title><desc></desc></programme></tv>`
	var out strings.Builder
	err := WriteXtream(&out, c, p, func(p frontend.LiveProgramme) string {
		if p.ChannelID == "first" {
			return "https://ether.test/image/a?x=y&h=z"
		}
		return ""
	})
	if err != nil || out.String() != want {
		t.Fatalf("XMLTV wire format changed (%v):\n%s", err, out.String())
	}
}
