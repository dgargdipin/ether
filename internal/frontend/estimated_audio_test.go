package frontend

import "testing"

func TestEstimatedAudioLanguagesNormalizeAndDeduplicate(t *testing.T) {
	info := MediaInfo{Estimated: true, Streams: []StreamInfo{
		{Type: "video"},
		{Type: "audio", Language: "fre", Codec: "eac3"},
		{Type: "audio"},
		{Type: "audio", Language: "und"},
		{Type: "audio", Language: "fr"},
		{Type: "audio", ImplicitLanguage: "eng"},
		{Type: "subtitle", Language: "de"},
		{Type: "audio", Language: "pt-br"},
	}}
	if got := EstimatedAudioLanguages(info); got != "fr,en,pt-BR" {
		t.Fatalf("languages = %q", got)
	}
	info.Estimated = false
	if got := EstimatedAudioLanguages(info); got != "" {
		t.Fatalf("probed media published estimates: %q", got)
	}
	target := SourceOfferTarget{EstimatedAudio: "fr,en"}
	for position, want := range map[int]string{-1: "", 0: "fr", 1: "en", 2: ""} {
		if got := target.AudioLanguageAt(position); got != want {
			t.Errorf("position %d = %q, want %q", position, got, want)
		}
	}
	if got := (SourceOfferTarget{}).AudioLanguageAt(0); got != "" {
		t.Errorf("empty list = %q", got)
	}
}
