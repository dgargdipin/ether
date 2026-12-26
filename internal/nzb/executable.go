package nzb

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasename"
)

// ParseMedia parses an NZB for media planning before any payload is opened.
func ParseMedia(data []byte) (*NZB, error) {
	doc, err := Parse(data)
	if err == nil && doc.HasExecutablePayload() {
		return nil, core.ErrNotMediaFile
	}
	return doc, err
}

// HasExecutablePayload reports whether any of the largest listed payloads is
// an executable or script. Listed segment sizes suffice without article reads.
func (n *NZB) HasExecutablePayload() bool {
	if n == nil {
		return false
	}
	var largest int64
	var executable bool
	for _, f := range n.Files {
		if f == nil || !f.Info.Kind.IsPayload() || f.Info.Kind == KindNFO || f.Info.Kind == KindSFV {
			continue
		}
		size := f.Bytes()
		if size < largest {
			continue
		}
		isExecutable := releasename.IsExecutableFile(f.Name) ||
			(f.SubjectName != "" && f.SubjectName != f.Name && releasename.IsExecutableFile(f.SubjectName))
		executable = isExecutable || size == largest && executable
		largest = size
	}
	return executable
}
