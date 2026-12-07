package core

import "testing"

func TestReleaseFileSelector(t *testing.T) {
	s := ReleaseFileSelector{
		Title: "fixture 2", Extensions: []string{"bin", "dat"},
		PreferredTags: []string{"usa", "world", "europe"},
		ExcludedTags:  []string{"beta", "demo"},
	}
	if !s.Valid() {
		t.Fatal("valid selector rejected")
	}
	for _, check := range []struct {
		name  string
		paths []string
		want  int
	}{
		{"region and format", []string{"Fixture 2 (USA).pdf", "Fixture 2 (Europe).bin", "Pack/Fixture 2 (USA).dat"}, 2},
		{"wrong edition", []string{"Fixture 2 (USA) (Beta 2).bin", "Fixture 3.bin"}, -1},
		{"ambiguous revisions", []string{"Fixture 2 (USA).bin", "Fixture 2 (USA) (Rev 1).dat"}, -1},
		{"unique archive", []string{"README.txt", "Set.7z"}, 1},
		{"named archive", []string{"Other.zip", "Fixture 2 (World).rar"}, 1},
		{"unrelated archives", []string{"Other.zip", "Also other.7z"}, -1},
	} {
		t.Run(check.name, func(t *testing.T) {
			if got := s.Best(check.paths, true); got != check.want {
				t.Errorf("selected %d, want %d", got, check.want)
			}
		})
	}
}

func TestReleaseFileSelectorRankedAlternateAndCompoundTags(t *testing.T) {
	s := ReleaseFileSelector{
		Title: "a title 2 with a subtitle", AlternateTitles: []string{"a title 2"},
		Extensions: []string{"bin"}, PreferredTags: []string{"usa", "europe"}, ExcludedTags: []string{"beta"},
	}
	if !s.Valid() {
		t.Fatal("selector with a normalized alternate should be valid")
	}
	files := []string{
		"Collection/A Title 2 (Europe).ZIP",
		"Collection/A Title 2 (USA, Australia).ZIP",
		"Collection/A Title 2 (USA, Beta).ZIP",
		"Collection/A Title 20 (USA).ZIP",
	}
	if got := s.Best(files, true); got != 1 {
		t.Fatalf("alternate from preferred region = %d, want 1", got)
	}
	files = append(files, "Collection/A Title 2 - With a Subtitle (Europe).ZIP")
	if got := s.Best(files, true); got != 4 {
		t.Fatalf("primary title outranks alternates: got %d, want 4", got)
	}
	s.AlternateTitles = []string{"Not normalized"}
	if s.Valid() {
		t.Fatal("unnormalized alternate should be rejected")
	}
}
