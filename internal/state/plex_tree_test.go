package state

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlexTreeMovieHistoryKeepsNumericDevice(t *testing.T) {
	db := store.OpenTest(t)
	s := New(db, Options{})
	const deviceID int64 = 5_000_000_000
	ctx := WithOrigin(t.Context(), Origin{DeviceID: deviceID})
	keys := []core.RatingKey{core.MovieKey(21), core.MovieKey(22)}
	if err := s.writePlexTree(ctx, 1, keys, nil, true); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM state_history WHERE user_id=1 AND device_id=?`, deviceID).Scan(&count); err != nil || count != len(keys) {
		t.Fatalf("history rows with device %d = %d, err %v", deviceID, count, err)
	}
}
