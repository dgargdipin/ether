package artwork

// Windows does not expose directory fsync through os.File.
func syncArtworkDirectory(string) error { return nil }
