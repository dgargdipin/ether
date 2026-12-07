package config

// RemuxDB fills version details from files other servers have probed.
// Lookups send the title's IMDb id from this server to a third party, so the
// switch defaults to off.
type RemuxDB struct {
	Enabled bool `json:"enabled"`
	// BaseURL overrides the public instance; empty uses remuxdb.BaseURL.
	BaseURL string `json:"baseUrl,omitempty"`
}
