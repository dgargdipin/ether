package livetv

import "testing"

// An encoder start may wait for the graphics card. A failed tune of the same
// channel must not hold up every other channel meanwhile.
func TestFailedTuneDoesNotWaitForAnEncoderStart(t *testing.T) {
	b, err := newBroadcast(t.Context(), &broadcastFakeRunner{}, broadcastFakePlanner{}, smallBroadcastFormat())
	if err != nil {
		t.Fatal(err)
	}
	key := broadcastKey{channelID: "c"}
	r := &broadcastRegistry{outputs: map[broadcastKey]*broadcast{key: b}}
	b.startMu.Lock()
	r.discardCold(b)
	if r.running(key) != b {
		t.Error("the channel was ended while someone was attaching")
	}
	b.startMu.Unlock()
	r.discardCold(b)
	if r.running(key) != nil {
		t.Error("an unused channel was kept")
	}
}
