package nzb

import (
	"reflect"
	"testing"
)

func TestEpisodeHintRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		hint EpisodeHint
		want string
	}{
		{
			name: "season pack default format unchanged",
			hint: EpisodeHint{Season: 1, Episode: 60, Absolute: 60},
			want: "1:60:60",
		},
		{
			name: "season pack with aliases",
			hint: EpisodeHint{Season: 1, Episode: 750, Absolute: 750, Aliases: [][2]int{{18, 4}}},
			want: "1:750:750,18:4",
		},
		{
			name: "range pack single ok",
			hint: EpisodeHint{Season: 1, Episode: 2, SingleOK: true},
			want: "1:2:0,single",
		},
		{
			name: "range pack single ok with aliases",
			hint: EpisodeHint{Season: 1, Episode: 750, Absolute: 750, Aliases: [][2]int{{18, 4}}, SingleOK: true},
			want: "1:750:750,18:4,single",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotStr := tc.hint.String()
			if gotStr != tc.want {
				t.Fatalf("String() = %q, want %q", gotStr, tc.want)
			}
			doc := &NZB{Meta: map[string][]string{MetaEpisode: {gotStr}}}
			got, ok := doc.EpisodeHint()
			if !ok {
				t.Fatalf("EpisodeHint() = false for %q", gotStr)
			}
			if !reflect.DeepEqual(got, tc.hint) {
				t.Fatalf("EpisodeHint() = %+v, want %+v", got, tc.hint)
			}
		})
	}
}
