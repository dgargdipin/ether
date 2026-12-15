// Package jellyfinweb defines shared settings limits for the served web client.
package jellyfinweb

// MaxCustomCSS limits the bytes sent to every Jellyfin Web browser.
const MaxCustomCSS = 64 << 10

// ValidTheme accepts the built-in themes and Jellyfin's own look.
func ValidTheme(name string) bool {
	switch name {
	case "", "cinematic-doc", "mochi", "marquee", "jellytwin", "index", "lounge", "latenight", "kids", "broadcast":
		return true
	default:
		return false
	}
}
