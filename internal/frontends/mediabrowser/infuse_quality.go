package mediabrowser

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// Infuse advertises 200 Mbps for Original on its PlaybackInfo device profile.
const infuseOriginalBitrate = 200_000_000

func infuseVideoClient(protocol frontend.Protocol, product string) bool {
	product = strings.ToLower(strings.TrimSpace(product))
	return (protocol == "jellyfin" || protocol == "emby") &&
		strings.HasPrefix(product, "infuse") && product != "infuse-download"
}

// Some Infuse quality picks send the preset bitrate without dimensions.
func infusePresetSize(bitrate int) (width, height int) {
	switch bitrate {
	case 3_000_000, 4_000_000:
		return 1280, 720
	case 6_000_000, 8_000_000, 12_000_000, 20_000_000, 30_000_000:
		return 1920, 1080
	case 1_500_000:
		return 854, 480
	case 400_000:
		return 640, 360
	default:
		return 0, 0
	}
}
