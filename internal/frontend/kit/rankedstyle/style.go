// Package rankedstyle defines the artwork identity shared by the renderer and clients.
package rankedstyle

const (
	Inset   = "inset"
	Swell   = "swell"
	Corner  = "corner"
	Caption = "caption"
	Edge    = "edge"
	Wide    = "wide"

	Portrait = Swell

	// RendererVersion versions the generated cache. Bump it when rank
	// rendering changes, including the landscape composite.
	RendererVersion = "4"
	Version         = Portrait + "-" + RendererVersion
	QueryParam      = "rs"
)
