//go:build !race

package debrid

// raceSlowdown scales claimWriteTimeout in a race-detector build only.
const raceSlowdown = 1
