package frontendtest

// LogLines captures writes from a slog text handler as independent strings.
// Give the channel enough capacity for any writes made before the test reads it.
type LogLines chan string

func (l LogLines) Write(p []byte) (int, error) {
	l <- string(p)
	return len(p), nil
}
