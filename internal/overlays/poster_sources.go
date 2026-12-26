package overlays

type PosterSources struct {
	Order   []string       `json:"order"`
	Sources []PosterSource `json:"sources"`
}

type PosterSource struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	Configured bool   `json:"configured"`
	Setup      string `json:"setup"`
}
