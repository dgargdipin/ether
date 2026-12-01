package vela

import "testing"

func TestDeclaresContainer(t *testing.T) {
	cases := []struct {
		name      string
		declared  []string
		container string
		want      bool
	}{
		{"mkv declared", []string{"mkv", "mp4"}, "mkv", true},
		{"matroska answers to mkv", []string{"matroska"}, "mkv", true},
		{"mkv answers to matroska", []string{"mkv"}, "matroska", true},
		{"case and spacing", []string{" MKV "}, "mkv", true},
		{"not declared", []string{"mp4", "webm"}, "mkv", false},
		{"empty source container", []string{"mkv"}, "", false},
		{"no declaration", nil, "mkv", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := declaresContainer(client{Containers: tc.declared}, tc.container); got != tc.want {
				t.Fatalf("declaresContainer(%v, %q) = %v, want %v", tc.declared, tc.container, got, tc.want)
			}
		})
	}
}
