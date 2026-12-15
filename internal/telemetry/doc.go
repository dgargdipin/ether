// Package telemetry holds Ether's OpenTelemetry setup: Init (off unless
// the Telemetry settings enable it), the Start helper that picks a span class, and WrapHandler,
// which stamps trace and span IDs onto log records.
//
// Hot-path registry. Each row names a path that is instrumented or planned:
//
//	| path          | spans       | attributes           | metrics        | class                                |
//	| ------------- | ----------- | -------------------- | -------------- | ------------------------------------ |
//	| playback/NNTP | usenet.body | usenet.* body fields | ether.usenet.* | Interactive, Background for prefetch |
//
// Rows not listed yet are playback paths still to be instrumented.
package telemetry
