package admin

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

var setupIndexerPresets = map[string]struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}{
	"torrentio": {Name: "Torrentio", URL: "https://torrentio.strem.fun/manifest.json"},
}

func (h *Handler) handleSetupPreset(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	preset, ok := setupIndexerPresets[id]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !h.deps.Config.OperatorPolicy().AllowsSetupPreset(id) {
		operatorpolicy.DenyHTTP(w, "setup preset is disabled by operator policy")
		return
	}
	writeJSON(w, http.StatusOK, preset)
}
