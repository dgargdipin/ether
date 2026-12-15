// Package locales embeds the owner console's translation catalogue for server-side rendering.
package locales

import "embed"

//go:embed *.json
var Files embed.FS
