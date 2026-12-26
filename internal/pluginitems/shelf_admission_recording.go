package pluginitems

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	store.RegisterAfter("pluginitems", "state_recording_prefs")
}

// Which recording copies a viewer hides is that viewer's own state. A shelf
// applies it when it is read, so changing the preference writes no shelf row.
func shelfRecordingPredicate(key string) string {
	return "NOT EXISTS (SELECT 1 FROM state_recording_hidden h WHERE h.user_id=? AND h.item_key=" + key + ")"
}
