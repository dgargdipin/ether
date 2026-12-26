package partids

import (
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

func AttachedReleaseID(source core.ManualTitleSource) string {
	ref := strings.TrimSpace(source.Ref)
	guid := "plugin:" + source.Plugin + ":" + source.Kind + ":" + ref
	return fmt.Sprintf("attached:%x", sha256.Sum256([]byte(guid)))
}
