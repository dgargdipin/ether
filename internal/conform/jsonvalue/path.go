package jsonvalue

import "strings"

// Step is either an object key or a collapsed array dimension.
type Step struct {
	Key   string
	Array bool
}

// The bracket escapes extend JSON Pointer's escaping so a literal key
// ending in brackets cannot be mistaken for an array step.
var escapeKey = strings.NewReplacer("~", "~0", "/", "~1", "[", "~2", "]", "~3")
var unescapeKey = strings.NewReplacer("~0", "~", "~1", "/", "~2", "[", "~3", "]")

func AppendKey(path, key string) string { return path + "/" + escapeKey.Replace(key) }
func AppendArray(path string) string    { return path + "[]" }

func ParsePath(path string) ([]Step, bool) {
	rest, ok := strings.CutPrefix(path, "$")
	if !ok {
		return nil, false
	}
	var steps []Step
	for strings.HasPrefix(rest, "[]") {
		steps = append(steps, Step{Array: true})
		rest = rest[2:]
	}
	for rest != "" {
		if rest[0] != '/' {
			return nil, false
		}
		part, tail, more := strings.Cut(rest[1:], "/")
		key := part
		for strings.HasSuffix(key, "[]") {
			key = key[:len(key)-2]
		}
		unescaped := unescapeKey.Replace(key)
		if escapeKey.Replace(unescaped) != key {
			return nil, false
		}
		steps = append(steps, Step{Key: unescaped})
		for i := len(key); i < len(part); i += 2 {
			steps = append(steps, Step{Array: true})
		}
		rest = ""
		if more {
			rest = "/" + tail
		}
	}
	return steps, true
}
