package releasehealth

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

func TestWD1ContractVectors(t *testing.T) {
	for _, tc := range []struct {
		size, enclosure int64
		poster          string
		date            time.Time
		want            string
	}{
		{4831838208, 0, "  Bob@Example.COM (Bob) ", time.Unix(1795824000, 0), "wd1:804f1d3106e2b72ec8b39948c1dc7d18"},
		{1234567, 0, "", time.Unix(1795910399, 0), "wd1:f09618c655350b5daeada318c684800b"},
		{1234567, 0, "poster@x", time.Time{}, "wd1:f341145a38791dbda3bb29b0406f6b3a"},
		{1234567, 0, "  ", time.Time{}, ""},
		{0, 0, "poster@x", time.Time{}, ""},
		{-1, 0, "poster@x", time.Time{}, ""},
		{1 << 53, 0, "poster@x", time.Time{}, ""},
		{1, 1234567, "poster@x", time.Time{}, "wd1:f341145a38791dbda3bb29b0406f6b3a"},
		{1234567, -1, "poster@x", time.Time{}, "wd1:f341145a38791dbda3bb29b0406f6b3a"},
		{1234567, 1 << 53, "poster@x", time.Time{}, ""},
	} {
		r := core.Release{Size: tc.size, EnclosureLength: tc.enclosure, Poster: tc.poster, PubDate: tc.date}
		if got := strings.Join(searchKeys(r, false), ","); got != tc.want {
			t.Errorf("%+v: got %q, want %q", tc, got, tc.want)
		}
	}
}

func TestNH1ContractVectors(t *testing.T) {
	many := make([]string, 5000)
	for i := range many {
		many[i] = fmt.Sprintf("seg%d@host", i)
	}
	for _, tc := range []struct {
		files [][]string
		want  string
	}{
		{[][]string{{"b@x", "a@x", "b@x", "Part2of2.ABC@news.example"}}, "nh1:ca00111a0bb8defd3c49ec549f718e34a0cbc2b0"},
		{[][]string{{" &lt;b@x&gt; ", "&lt;a@x&gt;", "Part2of2.ABC@news.example", "b@x"}}, "nh1:ca00111a0bb8defd3c49ec549f718e34a0cbc2b0"},
		{[][]string{many}, "nh1:ff2577d233589c5f2457353930d91adc6061c494"},
		{[][]string{{"a1@host", "a2@host"}, {"b1@other.example"}}, "nh1:69e85346bc89b3dc99471a132090d28817dd8322"},
		{[][]string{{"a&amp;b@h", "c&lt;d@h", "plain@h"}}, "nh1:49283152e0e35df211a01d81970911f4ecaeacf4"},
		{[][]string{{"Part1of2.AbC$xyz@News.Example", "part1of2.abc$xyz@news.example"}}, "nh1:b2d991c16da446a50e4b1e8920c0b7fece11b61b"},
		{[][]string{{"x@h", "y@h"}, {"y@h", "x@h", "z@h"}}, "nh1:2188407c6e120cfc1135bdad0333941b573bb727"},
		{[][]string{{"seg30@h", "seg2@h", "seg11@h", "seg1@h", "seg29@h", "seg3@h", "seg10@h"}}, "nh1:5bdbf10dea086cd39f9c1c72237cde05fc5e9bd1"},
		{[][]string{{}}, ""},
		{[][]string{{" ", "\t", "\n"}}, ""},
	} {
		var b strings.Builder
		b.WriteString("<nzb>")
		for _, file := range tc.files {
			b.WriteString("<file><segments>")
			for _, id := range file {
				fmt.Fprintf(&b, "<segment>%s</segment>", id)
			}
			b.WriteString("</segments></file>")
		}
		b.WriteString("</nzb>")
		ids, _, ok := nzb.ReleaseHealthIDs([]byte(b.String()))
		if got := contentKey(ids); got != tc.want || ok != (tc.want != "") {
			t.Errorf("got %q (valid=%v), want %q", got, ok, tc.want)
		}
	}
}

func TestND1ContractVectors(t *testing.T) {
	for _, tc := range []struct{ name, date, want string }{
		{"Some.Release.2026.1080p", "2026-11-30", "nd1:01aac9eb09571f08965c5e40d246f201"},
		{"some release 2026 1080p.nzb", "2026-11-30", "nd1:01aac9eb09571f08965c5e40d246f201"},
		{"Some: Release / 2026 [1080p]", "2026-11-30", "nd1:a23c89004a6385e39fccbddb95ba22e6"},
		{"Some.Release.2026.1080p", "2026-11-29", "nd1:951b6ce066e7083d4c03600158b018a4"},
		{"Some.Release.2026.1080p", "2026-12-01", "nd1:f2c24446f3c6cf441569a5aaa70a71f7"},
	} {
		date, err := time.Parse(time.DateOnly, tc.date)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(searchKeys(core.Release{Name: tc.name, PubDate: date}, false), ","); got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
	for input, want := range map[string]string{
		"Some: Release / 2026 [1080p]":    "some.release.2026.[1080p]",
		" .A<>:\"/\\|?* \t....B..nzb... ": "a.b",
		"A.nzb.nzb":                       "a.nzb",
	} {
		if got := canonicalName(input); got != want {
			t.Errorf("%q canonicalized to %q, want %q", input, got, want)
		}
	}
}

func TestReleaseKeySyntaxAndReservedPlaceholder(t *testing.T) {
	const zero = "wd1:00000000000000000000000000000000"
	if !validKey(zero, "wd1", 16) || releaseKey(zero) {
		t.Fatal("reserved placeholder must be syntactically valid but never name a release")
	}
	for _, key := range []string{wdVector, nhVector, ndVector} {
		if !releaseKey(key) || releaseKey(strings.ToUpper(key)) || releaseKey(key+"\n") || releaseKey(" "+key) {
			t.Errorf("incorrect validation for %q", key)
		}
	}
	rows, err := parseList(strings.NewReader(fmt.Sprintf("{\"blocklist\":1}\n{\"k\":%q,\"v\":\"dead\",\"n\":0,\"at\":0}\n", zero)))
	if err != nil || len(rows) != 0 {
		t.Fatalf("placeholder feed = %v, %v", rows, err)
	}
}
