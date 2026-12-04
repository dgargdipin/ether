package vela

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type detailedPluginRejection struct{ reason core.PlaybackRejectionReason }

func (e *detailedPluginRejection) Error() string { return core.ErrKindCandidatesRejected.Error() }
func (e *detailedPluginRejection) Unwrap() error { return core.ErrKindCandidatesRejected }
func (e *detailedPluginRejection) PlaybackProblemReason() core.PlaybackRejectionReason {
	return e.reason
}

func TestVelaSourceProblemSeparatesLocalizedMessageAndPluginDetail(t *testing.T) {
	err := &detailedPluginRejection{reason: core.PlaybackRejectionSceneDateMismatch}
	w := httptest.NewRecorder()
	fail(w, err, httptest.NewRequest(http.MethodPost, "/vela/v0/play", nil))
	var body struct {
		Error struct {
			Code, Message, Detail string
		}
	}
	if decodeErr := json.Unmarshal(w.Body.Bytes(), &body); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if w.Code != http.StatusUnprocessableEntity || body.Error.Code != "releases_rejected" ||
		body.Error.Message != "No release matched this title" || body.Error.Detail != "No indexed release matched this scene's date." {
		t.Fatalf("Vela rejection = %d %+v", w.Code, body.Error)
	}
}
