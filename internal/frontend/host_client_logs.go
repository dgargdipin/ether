package frontend

// ClientLog is a log or crash report a signed-in client app uploaded.
type ClientLog struct {
	// Name is the suggested file name.
	Name string
	// Client and Version are what the app calls itself.
	Client  string
	Version string
	Viewer  string
	Body    []byte
}
