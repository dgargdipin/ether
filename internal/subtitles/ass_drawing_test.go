package subtitles

import "testing"

// Typeset sign shapes are ASS drawings: their text is path commands. As
// plain cues they showed as "m 0 0 l 100 0 ..." under the dialogue. A line
// that draws a shape and also writes words keeps the words.
func TestParseASSDropsDrawings(t *testing.T) {
	script := `[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,{\i1}Hello{\i0}\Nthere
Dialogue: 1,0:00:01.00,0:00:03.00,Sign,,0,0,0,,{\an7\pos(10,10)\p1}m 0 0 l 100 0 100 100 0 100{\p0}
Dialogue: 0,0:00:04.00,0:00:05.00,Sign,,0,0,0,,{\pos(640,80)}TITAN
Dialogue: 0,0:00:06.00,0:00:07.00,Sign,,0,0,0,,{\p1\pos(5,5)}m 0 0 l 10 0 10 10{\p0\b1}Wall Maria{\b0}
Dialogue: 0,0:00:08.00,0:00:09.00,Sign,,0,0,0,,Shiganshina{\p2}m 0 0 l 4 4{\p0} District
Dialogue: 0,0:00:10.00,0:00:11.00,Sign,,0,0,0,,{\p1}m 0 0 l 8 8
`
	cues, err := ParseASS(script)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Hello\nthere", "TITAN", "Wall Maria", "Shiganshina District"}
	if len(cues) != len(want) {
		t.Fatalf("cues %q, want %q", cues, want)
	}
	for i, cue := range cues {
		if cue.Text != want[i] {
			t.Errorf("cue %d = %q, want %q", i, cue.Text, want[i])
		}
	}
}

// Tags that only start with p (\pos, \pbo) are not drawing mode, and \p0
// or a zero-padded scale ends it.
func TestStripASSDrawingsTagForms(t *testing.T) {
	for in, want := range map[string]string{
		`{\pos(1,2)\pbo3}Sign`:             `{\pos(1,2)\pbo3}Sign`,
		`{\p1}m 0 0{\p00}after`:            `{\p1}{\p00}after`,
		`{\p4}m 0 0 l 1 1`:                 `{\p4}`,
		`plain text`:                       `plain text`,
		`{\p1}m 0 0{\i1}still drawn{\p0}x`: `{\p1}{\i1}{\p0}x`,
	} {
		if got := stripASSDrawings(in); got != want {
			t.Errorf("stripASSDrawings(%q) = %q, want %q", in, got, want)
		}
	}
}
