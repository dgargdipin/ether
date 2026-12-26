package artwork

// MediuxAttribution identifies the creator of the artwork actually shown.
type MediuxAttribution struct {
	CreatorUsername string `json:"creatorUsername"`
	CreatorURL      string `json:"creatorURL,omitempty"`
	SetID           string `json:"setId,omitempty"`
	SetType         string `json:"setType,omitempty"`
	Revision        string `json:"revision,omitempty"`
}
