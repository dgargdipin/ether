package subtitles

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLegacySubtitleSRT(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		fps      float64
		want     []string
	}{
		{"mpl2", "[10][35]Raz|/dwa\n[40][]Trzy\n", 0, []string{"00:00:01,000 --> 00:00:03,500\nRaz\n<i>dwa</i>", "00:00:04,000 --> 00:00:09,000\nTrzy"}},
		{"microdvd with its own rate", "{1}{1}25\r\n{25}{50}Raz\r\n{75}{100}{y:i}Dwa\r\n", 23.976, []string{"00:00:01,000 --> 00:00:02,000\nRaz", "00:00:03,000 --> 00:00:04,000\nDwa"}},
		{"microdvd with a given rate", "{24}{48}Raz\n", 23.976, []string{"00:00:01,001 --> 00:00:02,002\nRaz"}},
		{"tmplayer", "00:00:01:Raz\n00:00:03=Dwa\n", 0, []string{"00:00:01,000 --> 00:00:03,000\nRaz", "00:00:03,000 --> 00:00:08,000\nDwa"}},
		{"subrip passes through", "1\n00:00:01,000 --> 00:00:02,000\nRaz\n", 0, []string{"00:00:01,000 --> 00:00:02,000\nRaz"}},
	} {
		got, ok := legacySubtitleSRT(tc.in, tc.fps)
		if !ok {
			t.Errorf("%s: not read", tc.name)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q lacks %q", tc.name, got, w)
			}
		}
	}
	for _, bad := range []string{"{25}{50}no rate\n", "<html>nope</html>", "[99999999999999999999][1]overflow\n"} {
		if got, ok := legacySubtitleSRT(bad, 0); ok {
			t.Errorf("%q read as %q", bad, got)
		}
	}
}

func TestLegacySubtitleSRTLimits(t *testing.T) {
	// More cues than any film has: refused instead of expanded.
	var many strings.Builder
	for i := range legacyMaxCues + 1 {
		fmt.Fprintf(&many, "[%d][%d]x\n", i*10, i*10+5)
	}
	if _, ok := legacySubtitleSRT(many.String(), 0); ok {
		t.Fatal("a file over the cue cap must be refused")
	}
	// The rendered SubRip may not pass the download limit.
	long := strings.Repeat("a", 1<<20)
	cues := make([]legacyCue, maxSubtitleBytes/(1<<20)+1)
	for i := range cues {
		cues[i] = legacyCue{start: time.Duration(i) * time.Second, end: time.Duration(i)*time.Second + time.Second, text: long}
	}
	if out, err := legacyRender(cues); err == nil || out != "" {
		t.Fatalf("render over the limit: %d bytes, %v", len(out), err)
	}
	// A normal file at the cue cap still converts.
	var ok strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&ok, "[%d][%d]Linia %d\n", i*30, i*30+20, i)
	}
	if out, good := legacySubtitleSRT(ok.String(), 0); !good || !strings.Contains(out, "Linia 2999") {
		t.Fatal("a normal file must convert")
	}
}
