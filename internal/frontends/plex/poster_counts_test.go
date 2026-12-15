package plex

import (
	"encoding/xml"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestHideUnwatchedEpisodeCounts(t *testing.T) {
	f := newFixture(func(d *testServerDeps) {
		base := d.Host.HostConfig
		setDepsConfig(d, func() config.Config {
			cfg := base()
			cfg.Plex.ShowUnwatchedEpisodeCounts = new(false)
			return cfg
		})
	})
	defer f.srv.Close()

	f.state.set(ownerUser.ID, ws(bbE1.Key, 0, 1))
	target := "/library/metadata/" + breakingBad.Key.String()
	check := func(product string, wantTotal string, wantViewed int) {
		t.Helper()
		res := f.get(t, target, "X-Plex-Product", product)
		if res.Code != http.StatusOK {
			t.Fatalf("detail status %d: %s", res.Code, res.Body)
		}
		var detail struct {
			Show struct {
				Total  string `xml:"leafCount,attr"`
				Viewed int    `xml:"viewedLeafCount,attr"`
			} `xml:"Directory"`
		}
		if err := xml.Unmarshal(res.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if detail.Show.Total != wantTotal || detail.Show.Viewed != wantViewed {
			t.Fatalf("%s: got leafCount=%q, viewedLeafCount=%d, want %q and %d",
				product, detail.Show.Total, detail.Show.Viewed, wantTotal, wantViewed)
		}
	}

	check("Plex for Apple TV", "", 1)
	check("Plex Web", "2", 1)
	f.state.set(ownerUser.ID, ws(bbE2.Key, 0, 1))
	check("Plex for Apple TV", "2", 2)
}
