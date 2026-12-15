package frontend

// SiloControlCommandName returns the wire name for a command supported by
// Silo playback control. An empty name means the target cannot receive it.
func SiloControlCommandName(kind CommandKind) string {
	switch kind {
	case CommandPause, CommandUnpause, CommandStop, CommandSeek:
		return string(kind)
	case CommandMessage:
		return "display_message"
	default:
		return ""
	}
}
