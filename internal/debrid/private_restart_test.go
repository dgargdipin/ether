package debrid

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// After a restart a stored private descriptor counts once it is read.
func TestStoredPrivatePayloadCountsAfterRestart(t *testing.T) {
	h := newHarness(t, 1<<20, config.DebridRealDebrid)
	rel := torrentRelease("stored-private")
	h.svc.savePayload(t.Context(), Payload{
		Key: payloadKey(rel), ReleaseID: rel.ID, Provider: "realdebrid-0", Kind: config.DebridRealDebrid,
		InfoHash: testHash, Private: true, Path: "Movie.2001.1080p.WEB-DL.mkv", Size: 4 << 30, URL: "https://cdn.example/file.mkv",
	})
	core.ForgetPrivateHashes() // the restart
	h.svc.reusablePayload(t.Context(), rel)
	if !core.PrivateHashSeen(testHash) {
		t.Fatal("the stored private descriptor did not count")
	}
}
