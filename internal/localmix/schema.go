// Package localmix registers the shared personal and catalogue browse schema.
package localmix

import "github.com/braedonsaunders/ether/internal/localmedia"

func init() {
	localmedia.RegisterMixedPersonalRanks()
}
