package core

// The top half of the ephemeral smart range is reserved for Networks.
const homeNetworkKeyStart = 850_000_000_000_000

func HomeNetworkKey(hash uint64) RatingKey {
	return SmartKey(homeNetworkKeyStart + int64(hash%uint64(EphemeralSmartEnd-homeNetworkKeyStart)))
}

func (k RatingKey) IsHomeNetwork() bool {
	return k.IsEphemeral() && k.payload() >= homeNetworkKeyStart
}
