package core

// PlaybackRefusal keeps the failed check available to owner diagnostics while
// preserving the protocol's existing authorization response.
type PlaybackRefusal string

func (e PlaybackRefusal) Error() string { return ErrUnauthorized.Error() }
func (e PlaybackRefusal) Unwrap() error { return ErrUnauthorized }

const (
	PlaybackViewerMissing        PlaybackRefusal = "viewer_missing"
	PlaybackViewerInactive       PlaybackRefusal = "viewer_inactive"
	PlaybackRemoteDisabled       PlaybackRefusal = "remote_streaming_off"
	PlaybackPolicyUnavailable    PlaybackRefusal = "playback_policy_unavailable"
	PlaybackPolicyDenied         PlaybackRefusal = "playback_policy_denied"
	PlaybackClientMissing        PlaybackRefusal = "client_id_missing"
	PlaybackSessionViewerClash   PlaybackRefusal = "session_viewer_mismatch"
	PlaybackSessionClientClash   PlaybackRefusal = "session_client_mismatch"
	PlaybackSessionProtocolClash PlaybackRefusal = "session_protocol_mismatch"
	PlaybackSessionIDInvalid     PlaybackRefusal = "session_id_invalid"
	PlaybackRequestInvalid       PlaybackRefusal = "playback_request_invalid"
	PlaybackPlanExpired          PlaybackRefusal = "playback_plan_expired"
	PlaybackBitrateChanged       PlaybackRefusal = "playback_bitrate_changed"
)
