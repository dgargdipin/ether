package core

// IndexerTestNote describes the local cap after a successful connection test.
type IndexerTestNote struct {
	DailyCapResetAt int64 `json:"dailyCapResetAt"`
}

// IndexerStatus reports one indexer's budget state for today (UTC).
// A remaining value of -1 means there is no personal cap; service limits still apply.
type IndexerStatus struct {
	ID                  string `json:"id"`                // configured source ID
	Indexer             string `json:"indexer,omitempty"` // display label, omitted on the private node wire
	Day                 string `json:"day"`
	HitsUsed            int    `json:"hitsUsed"`
	HitsLimit           int    `json:"hitsLimit"`
	HitsRemaining       int    `json:"hitsRemaining"`
	UnlimitedDailyLimit bool   `json:"unlimitedDailyLimit,omitempty"`
	GrabsUsed           int    `json:"grabsUsed"`
	GrabsLimit          int    `json:"grabsLimit"`
	GrabsRemaining      int    `json:"grabsRemaining"`
	RetryAt             int64  `json:"retryAt,omitempty"`     // service-reported throttling; automatic retry (Unix seconds)
	PausedUntil         int64  `json:"pausedUntil,omitempty"` // circuit-breaker pause after repeated failures (Unix seconds)
	LastError           string `json:"lastError,omitempty"`
	MissingDefinition   bool   `json:"missingDefinition,omitempty"`
	// Enabled and Torrent let the dashboard warn when nothing can be
	// searched, or when debrid has no torrent indexer to search.
	Enabled bool `json:"enabled"`
	Torrent bool `json:"torrent"` // Torznab, a Stremio addon or a torrent built-in site
}
