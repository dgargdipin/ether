package vela

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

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

func TestAlignDeclaredContainers(t *testing.T) {
	profiles := &core.ClientCapabilityProfiles{DirectPlay: []core.ClientDirectPlayProfile{
		{MediaType: "Video", Containers: nil},
		{MediaType: "Audio", Containers: []string{"mp4", "mka"}},
	}}
	cc := frontend.ClientCaps{Containers: []string{"mkv", "mp4"}, Profiles: profiles}
	alignDeclaredContainers(&cc)
	if got := strings.Join(cc.Profiles.DirectPlay[0].Containers, ","); got != "mkv,mp4" {
		t.Fatalf("video profile containers = %q, want %q", got, "mkv,mp4")
	}
	if got := strings.Join(cc.Profiles.DirectPlay[1].Containers, ","); got != "mp4,mka" {
		t.Fatalf("audio profile containers changed to %q", got)
	}
	// No containers resolved, or no profiles: nothing to align, no panic.
	alignDeclaredContainers(&frontend.ClientCaps{Profiles: profiles})
	alignDeclaredContainers(&frontend.ClientCaps{Containers: []string{"mkv"}})
	alignDeclaredContainers(nil)
}
