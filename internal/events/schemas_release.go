package events

const EventReleasePlayOutcome = "playback.release.outcome"

type ReleasePlayOutcomePayload struct {
	Keys       []string `json:"keys" event:"label=Release digests"`
	Host       string   `json:"host" event:"label=Usenet provider host"`
	Outcome    string   `json:"outcome" event:"label=Outcome"`
	MessageIDs []string `json:"msgids" event:"label=Segment message IDs"`
}

func init() {
	registerBuiltin(func(r *Registry) {
		mustRegisterBuiltin[ReleasePlayOutcomePayload](r, EventSchema{
			Type: EventReleasePlayOutcome, Version: 1, Domain: "playback",
			Label: "Release play outcome", Owner: OwnerBuiltin,
		})
	})
}
