package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
)

// Selection uses paths within the release, independent of provider file IDs.
// The zero value means unknown and cannot prove that a file is available.
type Selection struct {
	All   bool     `json:"all,omitempty"`
	Paths []string `json:"paths,omitempty"`
}

func (s Selection) Covers(path string) bool {
	return path != "" && (s.All || slices.Contains(s.Paths, path))
}

// Keep distinct combinations. A provider may cache a particular selection
// without caching the union of all selections seen on other accounts.
func rememberSelections(ctx context.Context, tx *sql.Tx, h Hold, choices []Selection) (Hold, error) {
	before := len(h.Selections)
	for _, choice := range choices {
		if choice.All && len(choice.Paths) > 0 || slices.Contains(choice.Paths, "") {
			return Hold{}, fmt.Errorf("keep: invalid selection")
		}
		if !choice.All && len(choice.Paths) == 0 {
			continue
		}
		choice.Paths = slices.Clone(choice.Paths)
		slices.Sort(choice.Paths)
		choice.Paths = slices.Compact(choice.Paths)
		if !slices.ContainsFunc(h.Selections, func(old Selection) bool { return old.All == choice.All && slices.Equal(old.Paths, choice.Paths) }) {
			h.Selections = append(h.Selections, choice)
		}
	}
	if len(h.Selections) == before {
		return h, nil
	}
	data, err := json.Marshal(h.Selections)
	if err != nil {
		return Hold{}, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE keep_holds SET selections=? WHERE id=?`, string(data), h.ID)
	return h, err
}
