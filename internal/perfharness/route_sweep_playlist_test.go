package perfharness

import (
	"net/http"
	"strings"
	"testing"
)

func TestSweepPlaylistMutationsDiscoverFreshEntries(t *testing.T) {
	var cases int
	for _, client := range MatrixClients(false, false) {
		playlist, entry := "matrixPlaylist", "matrixPlaylistEntry"
		body := `{"Items":[{"PlaylistItemId":"first"},{"PlaylistItemId":"second"}]}`
		want := "first"
		if client.Surface == "vela" {
			playlist, entry = "velaPlaylist", "velaEntry"
			body = `{"items":[{"entryId":"first"},{"entryId":"second"}]}`
			want = "second"
		}
		for _, step := range client.Steps {
			if !strings.Contains(step.Path, "{"+entry+"}") {
				continue
			}
			cases++
			t.Run(client.Name+"/"+step.Name, func(t *testing.T) {
				vars := map[string]string{
					playlist: "old-list", entry: "old-entry",
					"movieId": "movie", "episodeId": "episode", "velaMovie": "movie",
				}
				request := sweepRequest{key: MatrixRouteKey{Surface: client.Surface, Method: sweepMethod(step)}, client: client, step: step}
				setup := sweepClientFixtureSteps(request, vars)
				if len(setup) != 3 || sweepMethod(setup[0]) != http.MethodPost || sweepMethod(setup[1]) != http.MethodPost || sweepMethod(setup[2]) != http.MethodGet {
					t.Fatalf("want create, append and read for %s", step.Path)
				}
				if _, _, ok := expand(step.Path, vars); ok {
					t.Fatal("retained a playlist entry from a different worker")
				}
				setup[0].Discover(vars, []byte(`{"Id":"fresh-list"}`))
				for _, prerequisite := range setup[1:] {
					if path, _, ok := expand(prerequisite.Path, vars); !ok || !strings.Contains(path, "/fresh-list") {
						t.Fatalf("prerequisite used wrong playlist: %s", path)
					}
				}
				setup[2].Discover(vars, []byte(`{"Items":[]}`))
				if _, _, ok := expand(step.Path, vars); ok {
					t.Fatal("an empty response supplied an entry")
				}
				setup[2].Discover(vars, []byte(body))
				path, _, ok := expand(step.Path, vars)
				if !ok || !strings.Contains(path, "/fresh-list") || vars[entry] != want {
					t.Fatalf("mutation %q used entry %q, want %q", path, vars[entry], want)
				}
			})
		}
	}
	if cases != 6 {
		t.Fatalf("covered %d mutations, want move and remove for three clients", cases)
	}
}
