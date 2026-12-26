package mediabrowser

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// Jellyfin's search result reports the provider's two translation flags.
func TestRemoteSubtitleDTOTranslationFlags(t *testing.T) {
	i := &instance{protocol: "jellyfin"}
	for _, tc := range []struct {
		offer       frontend.SubtitleOffer
		ai, machine bool
	}{
		{frontend.SubtitleOffer{ID: "1", Language: "pl"}, false, false},
		{frontend.SubtitleOffer{ID: "2", Language: "pl", AITranslated: true}, true, false},
		{frontend.SubtitleOffer{ID: "3", Language: "pl", MachineTranslated: true}, false, true},
	} {
		dto := i.remoteSubtitleDTO("pl", "pl", tc.offer)
		if dto["AiTranslated"] != tc.ai || dto["MachineTranslated"] != tc.machine {
			t.Fatalf("offer %s: AiTranslated %v MachineTranslated %v", tc.offer.ID, dto["AiTranslated"], dto["MachineTranslated"])
		}
	}
}
