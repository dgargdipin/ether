//go:build windows || darwin

package scan

// Windows and default macOS volumes compare names case-insensitively.
const caseInsensitive = true
