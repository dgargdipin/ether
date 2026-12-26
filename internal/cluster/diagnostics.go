package cluster

import "time"

// Diagnostics are heartbeat-carried observations, never placement authority.
// Missing counters mean unmeasured; zero is reserved for an actual observation.
type Diagnostics struct {
	OS              string       `json:"os,omitempty"`
	Clock           *ClockStatus `json:"clock,omitempty"`
	SampledAt       time.Time    `json:"sampledAt"`
	ReadyExisting   bool         `json:"readyExisting"`
	AcceptingNew    bool         `json:"acceptingNew"`
	Draining        bool         `json:"draining"`
	ReadinessReason string       `json:"readinessReason,omitempty"`
	// Inactive marks a ready node that is idle on purpose, such as a Live TV
	// node while placement puts Live TV elsewhere. It is never a failure.
	Inactive          bool   `json:"inactive,omitempty"`
	InactiveReason    string `json:"inactiveReason,omitempty"`
	TranscodeCapacity *int   `json:"transcodeCapacity,omitempty"`
	Transcodes        *int   `json:"transcodes,omitempty"`
	RemoteTranscodes  *int   `json:"remoteTranscodes,omitempty"`
	// Source counters describe NNTP provider slots only, excluding gateway and HTTP sockets.
	SourceConnectionCapacity *int     `json:"sourceConnectionCapacity,omitempty"`
	SourceConnections        *int     `json:"sourceConnections,omitempty"`
	DeliveryBytesPerSecond   *int64   `json:"deliveryBytesPerSecond,omitempty"`
	Codecs                   []string `json:"codecs,omitempty"`
	CPUPercent               *float64 `json:"cpuPercent,omitempty"`
	MemoryUsedBytes          *uint64  `json:"memoryUsedBytes,omitempty"`
	MemoryTotalBytes         *uint64  `json:"memoryTotalBytes,omitempty"`
}
