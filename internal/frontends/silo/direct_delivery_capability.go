package silo

import (
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// etherDirectDeliveryOnlyFeature is an Ether extension to the Silo playback
// contract, not general Silo protocol behavior. A client that negotiates it
// accepts only a provider redirect for original-file media.
const etherDirectDeliveryOnlyFeature = "ether_direct_delivery_only_v1"

// etherDirectPlayGrantsFeature advertises the sessionless immutable
// direct-play grant protocol (revision 1).
const etherDirectPlayGrantsFeature = frontend.DirectPlayGrantFeature

func negotiatesDirectDelivery(features []string) bool {
	return slices.Contains(features, etherDirectDeliveryOnlyFeature)
}

// directDeliveryConfigured reports whether this process can honor the strict
// guarantee: the owner's direct-to-client delivery is on. A mount without
// config access is treated as configured so tests and embedded hosts are not
// silently denied.
func (i *instance) directDeliveryConfigured() bool {
	if i.host.HostConfig == nil {
		return true
	}
	return i.host.HostConfig().Debrid.DirectToClient
}

// directPlayGrantsConfigured reports whether the dedicated sessionless grant
// service is wired and the direct-to-client policy is enabled. The immutable
// direct-play contract is advertised only in that case.
func (i *instance) directPlayGrantsConfigured(v *frontend.Viewer) bool {
	if v == nil || !v.IsOwner || v.Delegated || i.host.Sessions == nil || !i.directDeliveryConfigured() {
		return false
	}
	if _, ok := i.host.Sessions.(frontend.DirectPlayGrantService); !ok {
		return false
	}
	if availability, ok := i.host.Sessions.(frontend.DirectPlayGrantAvailability); ok {
		return availability.DirectPlayGrantsAvailable()
	}
	return true
}
