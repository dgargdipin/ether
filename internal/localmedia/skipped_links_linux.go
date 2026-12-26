package localmedia

import "github.com/braedonsaunders/ether/internal/datafs"

func linkMountPoints() []string { return datafs.MountPoints() }
