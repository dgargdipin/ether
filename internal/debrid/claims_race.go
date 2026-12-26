//go:build race

package debrid

// raceSlowdown scales claimWriteTimeout in a race-detector build while staying
// well below Real-Debrid's 250 ms SQLite add-pacing write timeout so a slow
// claim statement under -race always yields the write gate before pacing times out.
const raceSlowdown = 4
