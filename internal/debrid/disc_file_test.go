package debrid

import (
	"errors"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestChooseCompleteBluRayTorrentFile(t *testing.T) {
	rel := core.Release{Name: "Dune.Part.Two.2024.4K.UHD.COMPLETE.BLURAY", Target: &core.ReleaseTarget{MovieTitles: []string{"Dune Part Two"}, MovieYear: 2024}}
	files := []File{
		{ID: "1", Path: "BDMV/index.bdmv", Size: 1024},
		{ID: "2", Path: "BDMV/STREAM/00001.m2ts", Size: 20 << 30},
		{ID: "3", Path: "BDMV/STREAM/00002.m2ts", Size: 30 << 30},
	}
	if f, err := chooseReleaseFile(files, rel); !errors.Is(err, core.ErrWrongContent) || !strings.Contains(err.Error(), "authored playlist") {
		t.Fatalf("folder selection = %+v, %v", f, err)
	}
	iso := File{ID: "4", Path: "Dune.Part.Two.2024.iso", Size: 80 << 30}
	if f, err := chooseReleaseFile(append(files, iso), rel); err != nil || f.ID != iso.ID {
		t.Fatalf("ISO selection = %+v, %v", f, err)
	}
}
