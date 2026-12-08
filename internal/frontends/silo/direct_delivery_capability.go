package silo

import "slices"

// etherDirectDeliveryOnlyFeature is an Ether extension to the Silo playback
// contract, not general Silo protocol behavior. A client that negotiates it
// accepts only a provider redirect for original-file media.
const etherDirectDeliveryOnlyFeature = "ether_direct_delivery_only_v1"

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
