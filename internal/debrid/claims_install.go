package debrid

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/atomicfile"
)

// InstallFile holds this installation's id in the data directory. It is
// generated once and kept beside the database, never inside it: backups do
// not carry it, so a database copied to or restored on another installation
// names a different installation on the claims it holds. Each cluster node
// has its own data directory and so its own id.
const InstallFile = "install-id"

// LoadInstallID reads dataDir's installation id, creating it on first run.
// A damaged file is an error rather than silently replaced, as a new id
// would disown the claims this installation wrote.
func LoadInstallID(dataDir string) (string, error) {
	if dataDir == "" {
		return "", nil
	}
	path := filepath.Join(dataDir, InstallFile)
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		id := strings.TrimSpace(string(b))
		if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
			return "", fmt.Errorf("debrid: %s does not hold an installation id", path)
		}
		return id, nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("debrid: read %s: %w", path, err)
	}
	id := newClaimID()
	if err := atomicfile.Write(path, []byte(id+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("debrid: write %s: %w", path, err)
	}
	return id, nil
}
