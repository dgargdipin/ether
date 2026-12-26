package caps

import (
	"net/url"
	"strconv"

	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

// VideoSizeLimits reads MediaBrowser's HLS dimensions as output ceilings.
func VideoSizeLimits(query url.Values) (width, height int) {
	return TighterVideoSize(positiveQueryInt(query, "MaxWidth", 2), positiveQueryInt(query, "Width", 2)),
		TighterVideoSize(positiveQueryInt(query, "MaxHeight", 2), positiveQueryInt(query, "Height", 2))
}

// VideoMaxDimensions reads only the explicit ceilings, excluding viewport hints.
func VideoMaxDimensions(query url.Values) (width, height int) {
	return positiveQueryInt(query, "MaxWidth", 2), positiveQueryInt(query, "MaxHeight", 2)
}

// ExplicitVideoSizeLimit recognizes dimensions on a conversion request.
func ExplicitVideoSizeLimit(query url.Values, playlist bool) bool {
	if width, height := VideoMaxDimensions(query); width == 0 && height == 0 {
		return false
	}
	static, present, valid := route.SingleQuery(query, "Static")
	if present {
		value, err := strconv.ParseBool(static)
		if !valid || err != nil || value {
			return false
		}
	}
	for _, key := range []string{"AllowVideoStreamCopy", "EnableAutoStreamCopy"} {
		if raw, present, valid := route.SingleQuery(query, key); present && valid {
			if copyVideo, err := strconv.ParseBool(raw); err == nil && !copyVideo {
				return true
			}
		}
	}
	return playlist && present
}

// VideoBitrateLimits reports the total streaming cap and video-only cap in bps.
func VideoBitrateLimits(query url.Values) (streaming, video int) {
	return positiveQueryInt(query, "MaxStreamingBitrate", 1), positiveQueryInt(query, "VideoBitrate", 1)
}

func positiveQueryInt(query url.Values, key string, minimum int64) int {
	raw, present, valid := route.SingleQuery(query, key)
	if !present || !valid {
		return 0
	}
	n, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || n < minimum {
		return 0
	}
	return int(n)
}

func TighterVideoSize(current, requested int) int {
	if requested > 0 && (current <= 0 || requested < current) {
		return requested
	}
	return current
}
