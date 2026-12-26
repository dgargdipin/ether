// Package flight coalesces concurrent requests for the same key.
package flight

import "github.com/braedonsaunders/ether/internal/flight"

// Group shares a single in-flight result per key. The zero value is ready to use.
type Group[K comparable, V any] = flight.Group[K, V]
