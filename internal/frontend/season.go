package frontend

// Season is the seasonal occasion a surface shows: decoration CSS for an
// .ether-season layer, an accent colour and an optional greeting.
type Season struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Accent   string `json:"accent,omitempty"`
	CSS      string `json:"css,omitempty"`
	Greeting string `json:"greeting,omitempty"`
	Key      string `json:"key"`
}
