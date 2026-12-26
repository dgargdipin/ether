package releaseparse

import "testing"

func TestTitleIsBareYear(t *testing.T) {
	for title, want := range map[string]bool{
		"1992": true, " 2024 ": true, "1923": true,
		"": false, "24": false, "1883 Origins": false, "86": false, "3000": false, "12345": false, "Bastard": false,
	} {
		if got := TitleIsBareYear(title); got != want {
			t.Errorf("TitleIsBareYear(%q) = %v, want %v", title, got, want)
		}
	}
}
