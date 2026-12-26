package availability

import (
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("availability_gate", 5, sectionGateRevisionSQL(false))
	store.RegisterDialect("availability_gate", 5, store.Postgres, sectionGateRevisionSQL(true))
}

func sectionGateRevisionSQL(postgres bool) string {
	sql := `CREATE TABLE availability_section_hub_revision (
		policy TEXT NOT NULL, media TEXT NOT NULL, generation BIGINT NOT NULL, visibility BIGINT NOT NULL,
		PRIMARY KEY(policy,media)
	);`
	// Any historical opening can admit a title. Only a closure under the
	// current policy can hide it. Record those two dependencies separately.
	const otherOpening = "EXISTS (SELECT 1 FROM availability_gate ag WHERE ag.rating_key=%[1]s.rating_key AND ag.closed=0 AND ag.policy<>%[1]s.policy)"
	const moved = "(OLD.policy<>NEW.policy OR OLD.rating_key<>NEW.rating_key)"
	for _, event := range []struct {
		name, action, row, when, policy string
		loss                            int
	}{
		{"open", "INSERT", "NEW", "NEW.closed=0 AND NOT " + fmt.Sprintf(otherOpening, "NEW"), "''", 0},
		{"close", "INSERT", "NEW", "NEW.closed<>0", "NEW.policy", 1},
		{"delete_open", "DELETE", "OLD", "OLD.closed=0 AND NOT " + fmt.Sprintf(otherOpening, "OLD"), "''", 1},
		{"delete_closed", "DELETE", "OLD", "OLD.closed<>0", "OLD.policy", 0},
		{"update_open", "UPDATE", "NEW", "NEW.closed=0 AND (OLD.closed<>0 OR " + moved + ") AND NOT " + fmt.Sprintf(otherOpening, "NEW"), "''", 0},
		{"update_close", "UPDATE", "NEW", "NEW.closed<>0 AND (OLD.closed=0 OR " + moved + ")", "NEW.policy", 1},
		{"update_reopen", "UPDATE", "OLD", "OLD.closed<>0 AND (NEW.closed=0 OR " + moved + ")", "OLD.policy", 0},
		{"update_delete_open", "UPDATE", "OLD", "OLD.closed=0 AND (NEW.closed<>0 OR " + moved + ") AND NOT EXISTS (SELECT 1 FROM availability_gate ag WHERE ag.rating_key=OLD.rating_key AND ag.closed=0)", "''", 1},
		{"update_playable_at", "UPDATE", "NEW", "NEW.closed=0 AND OLD.closed=0 AND OLD.first_playable_at<>NEW.first_playable_at", "''", 0},
	} {
		name := "availability_section_hub_" + event.name
		body := fmt.Sprintf(`INSERT INTO availability_section_hub_revision(policy,media,generation,visibility)
			VALUES (%[1]s,CASE WHEN %[2]s.rating_key>=%[3]d AND %[2]s.rating_key<%[4]d THEN 'movie' ELSE 'show' END,1,%[5]d)
			ON CONFLICT(policy,media) DO UPDATE SET generation=availability_section_hub_revision.generation+1,
				visibility=availability_section_hub_revision.visibility+%[5]d;`, event.policy, event.row, core.MovieKey(0), core.ShowKey(0), event.loss)
		if postgres {
			fmtBody := "IF " + event.when + " THEN " + body + " END IF;"
			sql += fmt.Sprintf("CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN %s RETURN NULL; END; $$;", name, fmtBody)
			sql += fmt.Sprintf("CREATE TRIGGER %s AFTER %s ON availability_gate FOR EACH ROW EXECUTE FUNCTION %s();", name, event.action, name)
		} else {
			sql += fmt.Sprintf("CREATE TRIGGER %s AFTER %s ON availability_gate WHEN %s BEGIN %s END;", name, event.action, event.when, body)
		}
	}
	return sql
}

// SectionHubGatePolicy selects the same published policy as the browse gate.
func (s *Service) SectionHubGatePolicy() string { return s.currentGatePolicy() }
