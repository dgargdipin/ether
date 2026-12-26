package perfharness

import (
	"net/http"
	"testing"
)

func TestSweepConsolePluginArtworkPath(t *testing.T) {
	const pattern = "/ether/api/libraries/{id}/item/{ref}/art/{role}"
	const want = "/libraries/117/item/pk:community.example.matrixcatalogue:music:track-1/art/poster"
	client := console()
	s := &session{vars: map[string]string{
		"consoleLiveLibrary": "117",
		"pluginLibrary":      "100",
		"consoleItemRef":     "pk:other.plugin:clip:item",
	}}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		key := MatrixRouteKey{Surface: client.Surface, Method: method, Pattern: pattern}
		step := (&Runner{}).sweepStep(client, s, key, "/libraries/{id}/item/{ref}/art/{role}")
		path, _, ok := expand(step.Path, s.vars)
		if !ok || path != want || step.Method != method {
			t.Errorf("%s selected %s %q (resolved %t), want %q", method, step.Method, path, ok, want)
		}
	}
}
