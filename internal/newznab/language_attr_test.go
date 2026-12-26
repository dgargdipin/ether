package newznab

import (
	"slices"
	"testing"
)

// #1709: repeated Newznab "language" attributes are the indexer's stated
// audio languages. They are kept, normalised to release language names and
// merged into the parsed audio languages; subtitle languages stay separate.
func TestIndexerLanguageAttributes(t *testing.T) {
	feed := `<?xml version="1.0"?><rss xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel>
<item><title>Movie.2023.1080p.WEB-DL.H264-GRP</title><guid>a</guid><link>https://x.test/a.nzb</link>
<newznab:attr name="language" value="eng"/>
<newznab:attr name="language" value="ger"/>
<newznab:attr name="language" value="deu"/>
<newznab:attr name="language" value="Multi"/>
<newznab:attr name="subs" value="fre"/></item>
<item><title>Movie.2023.VOSTFR.1080p.WEB-DL.H264-GRP</title><guid>b</guid><link>https://x.test/b.nzb</link>
<newznab:attr name="language" value="fre"/>
<newznab:attr name="language" value="eng"/></item>
<item><title>Movie.2023.1080p.BluRay.H264-GRP</title><guid>c</guid><link>https://x.test/c.nzb</link></item>
</channel></rss>`
	rels, err := parseFeed([]byte(feed), "idx")
	if err != nil || len(rels) != 3 {
		t.Fatalf("parseFeed = %d releases, %v", len(rels), err)
	}
	stated := rels[0]
	if want := []string{"english", "german"}; !slices.Equal(stated.IndexerAudioLanguages, want) {
		t.Fatalf("indexer audio = %v, want %v", stated.IndexerAudioLanguages, want)
	}
	if want := []string{"english", "german"}; !slices.Equal(stated.Info.Languages, want) {
		t.Fatalf("audio languages = %v, want %v", stated.Info.Languages, want)
	}
	if want := []string{"french"}; !slices.Equal(stated.IndexerSubtitles, want) {
		t.Fatalf("subs = %v, want %v (audio languages leaked or subs lost)", stated.IndexerSubtitles, want)
	}
	if len(stated.Info.SubtitleLanguages) != 0 {
		t.Fatalf("audio attributes leaked into subtitle languages: %v", stated.Info.SubtitleLanguages)
	}

	// The name declares French as subtitles only; the attribute does not
	// turn it into audio.
	vostfr := rels[1]
	if slices.Contains(vostfr.Info.Languages, "french") || !slices.Contains(vostfr.Info.Languages, "english") {
		t.Fatalf("VOSTFR audio languages = %v, want English without French", vostfr.Info.Languages)
	}
	if !slices.Contains(vostfr.Info.SubtitleLanguages, "french") {
		t.Fatalf("VOSTFR subtitle languages = %v", vostfr.Info.SubtitleLanguages)
	}

	if bare := rels[2]; len(bare.IndexerAudioLanguages) != 0 || len(bare.Info.Languages) != 0 {
		t.Fatalf("release without attributes: indexer %v, audio %v", bare.IndexerAudioLanguages, bare.Info.Languages)
	}

	jsonFeed := `{"channel":{"item":[{"title":"Movie.2023.1080p.WEB-DL.H264-GRP","guid":"j","link":"https://x.test/j.nzb",
"attr":[{"@attributes":{"name":"language","value":"eng"}},{"@attributes":{"name":"language","value":"ger"}}]}]}}`
	jrels, err := parseFeed([]byte(jsonFeed), "idx")
	if err != nil || len(jrels) != 1 {
		t.Fatalf("parseFeed JSON = %d releases, %v", len(jrels), err)
	}
	if want := []string{"english", "german"}; !slices.Equal(jrels[0].IndexerAudioLanguages, want) || !slices.Equal(jrels[0].Info.Languages, want) {
		t.Fatalf("JSON indexer audio = %v, audio = %v, want %v", jrels[0].IndexerAudioLanguages, jrels[0].Info.Languages, want)
	}
}
