package silo

import (
	"encoding/json"
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// The replacement is already committed by the broker. Project the new
// source before accepting any further operations on the old track menu.
func (i *instance) replanRecoveredOriginal(w http.ResponseWriter, r *http.Request, access frontend.SessionAccess, id string, request replanRequest, snap playbackPlan) bool {
	reader, ok := i.host.Sessions.(frontend.OriginalPlaybackReader)
	if !ok {
		return false
	}
	state, err := reader.OriginalPlaybackState(r.Context(), access, id)
	if err != nil {
		return false
	}
	if state.Unavailable {
		versionUnavailable(w)
		return true
	}
	if state.Revision == "" || snap.replacement == state.Revision {
		return false
	}
	var start startRequest
	if json.Unmarshal(snap.start, &start) != nil {
		return false
	}
	start.Quality = ""
	plan := frontend.PlayPlan{ID: state.Revision, Media: state.Media, Decision: state.Decision}
	output, authored := i.projectPlayback(r, access, id, start, plan, frontend.StreamDirect, false, snap.hlsRenditions, state.Revision, state.Position.Seconds())
	setEffectiveMediaFileID(output, snap.effectiveFileID, start.FileID)
	output["source"].(map[string]any)["source_origin"] = state.Origin
	document := siloPlanDocument(id, output)
	snap.replacement, snap.baseID = state.Revision, state.Revision
	snap.requireAuthored, snap.body, snap.media = authored, document, state.Media
	snap.decision, snap.baseDecision, snap.subtitle = state.Decision, state.Decision, plan.SubtitleStream()
	snap.receipts = nil
	if !nonFailureReplan(request.Operation) {
		snap.receipts = map[string]map[string]any{request.ReplanID: document}
	}
	i.rememberPlan(id, snap)
	reply(w, http.StatusOK, document)
	return true
}
