package pluginitems

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// Search credit predicates read the same fields as the title projection.
// IDs in these rows are plugin person IDs; a catalogue person can match a
// plugin credit only through an explicitly supplied name.
func pluginSearchCreditCondition(dialect store.Dialect, decl plugins.MediaKindMeta, credit core.CreditFilter) (string, []any) {
	if len(credit.People)+len(credit.Names) == 0 {
		return "", nil
	}
	var fields []any
	for _, field := range declaredPeopleFields(decl) {
		bucket := peopleFieldBucket(field)
		switch credit.Kind {
		case "cast":
			if bucket != "actor" {
				continue
			}
		case "director", "writer", "crew":
			if bucket != credit.Kind {
				continue
			}
		}
		fields = append(fields, field)
	}
	var ids []any
	for _, person := range credit.People {
		if core.IsPluginPersonID(person) {
			ids = append(ids, person)
		}
	}
	if len(fields) == 0 || len(ids)+len(credit.Names) == 0 {
		if credit.Exclude {
			return "", nil
		}
		return "0=1", nil
	}
	var alternatives []string
	args := fields
	if len(ids) > 0 {
		alternatives = append(alternatives, "(pf.v_int<>0 AND pf.v_int IN ("+store.Placeholders(len(ids))+"))")
		args = append(args, ids...)
	}
	for _, name := range credit.Names {
		folded := strings.ToLower(strings.TrimSpace(name))
		alternatives = append(alternatives, store.FoldEqSQL(dialect, "TRIM(pf.v_text)", folded))
		args = append(args, folded)
	}
	op := "EXISTS"
	if credit.Exclude {
		op = "NOT EXISTS"
	}
	return op + " (SELECT 1 FROM plugin_item_fields pf WHERE pf.item_ref=i.item_ref AND pf.field IN (" +
		store.Placeholders(len(fields)) + ") AND (" + strings.Join(alternatives, " OR ") + "))", args
}
