package admin

import (
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

// RuntimeSourceConfig drops structurally invalid source rows from the copy
// used to create clients. The stored rows and their positions stay available
// for the editor and for diagnostics.
func RuntimeSourceConfig(c config.Config) config.Config {
	problems := ValidateConfigSections(c, []string{"usenet", "indexers", "subtitles"})
	c.Usenet.Providers = withoutInvalidRows(c.Usenet.Providers, problems, "usenet.providers[")
	c.Indexers = slices.Clone(withoutInvalidRows(c.Indexers, problems, "indexers["))
	for i, ix := range c.Indexers {
		c.Indexers[i] = c.IndexerWithProwlarrKey(ix)
	}
	c.Subtitles.Providers = withoutInvalidRows(c.Subtitles.Providers, problems, "subtitles.providers[")
	return c
}

func withoutInvalidRows[T any](rows []T, problems []FieldError, prefix string) []T {
	var invalid map[int]bool
	for _, problem := range problems {
		rest, ok := strings.CutPrefix(problem.Field, prefix)
		if !ok {
			continue
		}
		index, _, _ := strings.Cut(rest, "]")
		if i, err := strconv.Atoi(index); err == nil {
			if invalid == nil {
				invalid = make(map[int]bool)
			}
			invalid[i] = true
		}
	}
	if len(invalid) == 0 {
		return rows
	}
	valid := make([]T, 0, len(rows)-len(invalid))
	for i, row := range rows {
		if !invalid[i] {
			valid = append(valid, row)
		}
	}
	return valid
}
