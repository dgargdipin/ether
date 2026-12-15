package rowtext

import "testing"

func TestLocaleUsesSupportedPreferences(t *testing.T) {
	for _, test := range []struct {
		preferences []string
		want        string
	}{
		{[]string{"ar-EG", "de-AT;q=0.7, fr;q=0.9"}, "fr"},
		{[]string{"pt-PT"}, "pt-BR"},
		{[]string{"nn-NO"}, "nb"},
		{[]string{"zh-Hant"}, "zh-TW"},
		{[]string{"zh-CN"}, "zh-CN"},
		{[]string{"en;q=0, *"}, "en"},
	} {
		if got := Locale(test.preferences...); got != test.want {
			t.Errorf("Locale(%q) = %q, want %q", test.preferences, got, test.want)
		}
	}
}

func TestRowCatalogueCoverage(t *testing.T) {
	for _, locale := range supported {
		for _, message := range messages {
			if got := lookup(locale, message.Source); got == "" {
				t.Errorf("%s: missing %q", locale, message.Source)
			}
		}
	}
	if got := Template("Top Rated {genre}", "genre", "Crime").Render("de", "Top-Rated Crime Films"); got != "Bestbewertet: Krimi" {
		t.Errorf("localized genre row = %q", got)
	}
}
