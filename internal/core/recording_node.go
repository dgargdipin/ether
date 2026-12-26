package core

// RecordingNodeOfflineMessage is the viewer wording for a recording stored on
// a cluster node that is offline. {node} is the node's name.
const RecordingNodeOfflineMessage = "This recording is on {node}, which is offline. It plays again when {node} is back."

// RecordingNodeOfflineError reports a DVR recording kept on another cluster
// node's own disk while that node is offline. It is a source-unavailable
// error, so existing checks keep working.
type RecordingNodeOfflineError struct{ Node string }

func (e *RecordingNodeOfflineError) Error() string {
	return "recording is on cluster node " + e.Node + ", which is offline"
}

func (e *RecordingNodeOfflineError) Unwrap() error { return ErrSourceUnavailable }
