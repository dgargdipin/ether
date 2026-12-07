package core

// KindLevelPresentation describes how clients present one plugin hierarchy level.
type KindLevelPresentation struct {
	CardShape     string                `json:"cardShape,omitempty"`
	ViewerActions *[]string             `json:"viewerActions,omitempty"` // nil follows client defaults; [] suppresses all
	DetailFacts   *[]KindDetailFactDecl `json:"detailFacts,omitempty"`
}

type KindDetailFactDecl struct {
	Field string `json:"field"`
	Label string `json:"label"`
}

// KindLevelView describes a level in a published plugin library.
type KindLevelView struct {
	Key          string                 `json:"key"`
	Label        string                 `json:"label"`
	Parent       string                 `json:"parent,omitempty"`
	Media        MediaClass             `json:"media,omitempty"`
	Role         string                 `json:"role,omitempty"`
	Presentation *KindLevelPresentation `json:"presentation,omitempty"`
}

// KindTitlePresentation is the item projection with facts resolved to display values.
type KindTitlePresentation struct {
	CardShape     string            `json:"cardShape,omitempty"`
	ViewerActions *[]string         `json:"viewerActions,omitempty"`
	DetailFacts   *[]KindDetailFact `json:"detailFacts,omitempty"`
}

type KindDetailFact struct {
	Field string `json:"field"`
	Label string `json:"label"`
	Value string `json:"value"`
}
