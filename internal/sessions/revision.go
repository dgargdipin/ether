package sessions

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func sourceRevision(s *core.PlaySession) string {
	return frontend.PlaybackSourceRevision(s)
}
