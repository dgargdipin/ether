// Package activity tracks finite background work owned by a frontend.
package activity

import "github.com/braedonsaunders/ether/internal/lifecycle"

// Tracker signals when all admitted work has finished. Its zero value is idle.
type Tracker = lifecycle.Activity
