package frontend

import "strings"

// SharedListenerSpecs mounts the declared namespaces on the main listener.
func SharedListenerSpecs(paths []string) []ListenerSpec {
	specs := make([]ListenerSpec, 0, len(paths))
	for _, path := range paths {
		specs = append(specs, ListenerSpec{Shared: true, PathPrefix: path})
	}
	return specs
}

// RouteRoot returns the namespace containing a root-mounted route pattern.
func RouteRoot(pattern string) string {
	root, _, _ := strings.Cut(strings.TrimPrefix(pattern, "/"), "/")
	return "/" + root
}
