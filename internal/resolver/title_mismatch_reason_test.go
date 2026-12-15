package resolver

import "testing"

func TestFormatTitleMismatchCountsTitlesNotShown(t *testing.T) {
	expected := []string{
		"Re:ZERO -Starting Life in Another World-",
		"Re:ゼロから始める異世界生活",
		"Each One's Promise",
		"Re:Zero kara Hajimeru Isekai Seikatsu",
		"Re: Life in a Different World from Zero",
	}
	for _, tc := range []struct {
		parsed   string
		expected []string
		want     string
	}{
		{"BlurayDesuYo ReZero kara Hajimeru Isekai Seikatsu", expected,
			`title mismatch (parsed "BlurayDesuYo ReZero kara Hajimeru Isekai Seikatsu"; expected "Re:ZERO -Starting Life in Another World-", "Re:ゼロから始める異世界生活" or "Each One's Promise" (+2 more))`},
		{"Made in Abyss Episode-01", []string{"Made in Abyss", "メイドインアビス", "Made in Abyss Retsujitsu No Ougonkyou"},
			`title mismatch (parsed "Made in Abyss Episode-01"; expected "Made in Abyss", "メイドインアビス" or "Made in Abyss Retsujitsu No Ougonkyou")`},
		{"", expected,
			`title mismatch (expected "Re:ZERO -Starting Life in Another World-" or "Re:ゼロから始める異世界生活" or "Each One's Promise" (+2 more))`},
		{"Dungeon Meshi", expected[:1], `title mismatch (parsed "Dungeon Meshi"; expected "Re:ZERO -Starting Life in Another World-")`},
	} {
		if got := formatTitleMismatch(tc.parsed, tc.expected); got != tc.want {
			t.Errorf("formatTitleMismatch(%q) =\n %s\nwant\n %s", tc.parsed, got, tc.want)
		}
	}
}
