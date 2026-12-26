package core

import "time"

// LivePreviewCanceled is a guide preview abandoned before media was delivered.
const LivePreviewCanceled = "client_cancelled"

type AttemptState string

const (
	AttemptPending   AttemptState = "pending"
	AttemptSucceeded AttemptState = "succeeded"
	AttemptFailed    AttemptState = "failed"
	AttemptDeferred  AttemptState = "deferred"
	AttemptCanceled  AttemptState = "canceled"
	AttemptRejected  AttemptState = "rejected"
	AttemptEmpty     AttemptState = "empty"
)

// AttemptOutcome is the result of one search or playback attempt. Code is a
// stable reason identifier; Detail holds the redacted diagnostics for owners.
type AttemptOutcome struct {
	State       AttemptState `json:"state"`
	Code        string       `json:"code,omitempty"`
	Stage       string       `json:"stage,omitempty"`
	Detail      string       `json:"detail,omitempty"`
	Subject     string       `json:"subject,omitempty"`
	ReleaseDate string       `json:"releaseDate,omitempty"`
	Profile     string       `json:"profile,omitempty"`
	RetryAt     time.Time    `json:"retryAt,omitzero"`
	Candidates  *int         `json:"candidates,omitempty"`
	OtherCopies bool         `json:"otherCopiesTried,omitempty"`
}

func (o AttemptOutcome) IsZero() bool { return o.State == "" }
