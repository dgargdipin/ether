package collections

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// LegacyPlacement is where a collection was published before
// Recommendations pages (its old "targets"), for the one-time rows-pages-v1
// migration (internal/app). Collections are content only now.
type LegacyPlacement struct {
	ID         string // public id
	MediaType  string // movie | show | mixed
	Enabled    bool
	HomeRow    bool
	SectionRow bool
	// Viewers is the old audience: nil for everyone.
	Viewers []int64
	// When is the old collection schedule.
	When *core.Schedule
}

// legacyTargets is the stored shape of the old targets.
type legacyTargets struct {
	CollectionsTab bool            `json:"collectionsTab"`
	HomeRow        bool            `json:"homeRow"`
	SectionRow     bool            `json:"sectionRow"`
	Users          json.RawMessage `json:"users"`
	Schedule       *struct {
		Days      []int    `json:"days"`
		FromHour  *int     `json:"fromHour"`
		ToHour    *int     `json:"toHour"`
		Dayparts  []string `json:"dayparts"`
		Months    []int    `json:"months"`
		StartDate string   `json:"startDate"`
		EndDate   string   `json:"endDate"`
	} `json:"schedule"`
}

// LegacyPlacements reads old targets without changing the collection specs.
func (s *Service) LegacyPlacements(ctx context.Context) ([]LegacyPlacement, error) {
	return s.legacyPlacements(ctx, false)
}

// ClearLegacyPlacements removes targets after the pages have been saved.
// Each update converts the old Collections tab switch to browseInApps.
func (s *Service) ClearLegacyPlacements(ctx context.Context) error {
	_, err := s.legacyPlacements(ctx, true)
	return err
}

func (s *Service) legacyPlacements(ctx context.Context, clear bool) ([]LegacyPlacement, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, slug, spec_json FROM collections_specs`)
	if err != nil {
		return nil, err
	}
	type stored struct {
		id   int64
		slug string
		raw  string
	}
	var all []stored
	for rows.Next() {
		var st stored
		if err := rows.Scan(&st.id, &st.slug, &st.raw); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, st)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []LegacyPlacement
	for _, st := range all {
		var doc map[string]json.RawMessage
		if err := json.Unmarshal([]byte(st.raw), &doc); err != nil {
			continue
		}
		rawTargets, ok := doc["targets"]
		if !ok {
			continue
		}
		var t legacyTargets
		_ = json.Unmarshal(rawTargets, &t)
		if clear {
			delete(doc, "targets")
			b, _ := json.Marshal(t.CollectionsTab)
			doc["browseInApps"] = b
			js, err := json.Marshal(doc)
			if err != nil {
				return nil, err
			}
			if _, err := s.db.ExecContext(ctx, `UPDATE collections_specs SET `+specDocumentColumns+` WHERE id=?`, append(specDocumentArgs(string(js)), st.id)...); err != nil {
				return nil, err
			}
			continue
		}
		var mediaType string
		_ = json.Unmarshal(doc["mediaType"], &mediaType)
		pid := st.slug
		if pid == "" {
			pid = fmt.Sprint(st.id)
		}
		p := LegacyPlacement{ID: pid, MediaType: mediaType, Enabled: true, HomeRow: t.HomeRow, SectionRow: t.SectionRow}
		var users any
		if len(t.Users) > 0 && json.Unmarshal(t.Users, &users) == nil {
			if list, ok := users.([]any); ok {
				p.Viewers = []int64{}
				for _, v := range list {
					switch n := v.(type) {
					case float64:
						p.Viewers = append(p.Viewers, int64(n))
					case string:
						var id int64
						if _, err := fmt.Sscan(n, &id); err == nil {
							p.Viewers = append(p.Viewers, id)
						}
					}
				}
			}
		}
		if sc := t.Schedule; sc != nil {
			when := &core.Schedule{Days: sc.Days, FromHour: sc.FromHour, ToHour: sc.ToHour, Dayparts: sc.Dayparts, Months: sc.Months}
			if strings.TrimSpace(sc.StartDate) != "" || strings.TrimSpace(sc.EndDate) != "" {
				when.Dates = []core.DateRange{{From: strings.TrimSpace(sc.StartDate), To: strings.TrimSpace(sc.EndDate)}}
			}
			if !when.IsZero() {
				p.When = when
			}
		}
		out = append(out, p)

	}
	if clear {
		s.forgetRowMemo(ctx)
	}
	return out, nil
}

// DeleteRetired removes built-in collections that became built-in row
// sources (the Ether-managed discovery collections), with their members.
func (s *Service) DeleteRetired(ctx context.Context, slugs []string) error {
	if len(slugs) == 0 {
		return nil
	}
	args := make([]any, len(slugs))
	marks := make([]string, len(slugs))
	for i, id := range slugs {
		args[i], marks[i] = id, "?"
	}
	in := strings.Join(marks, ",")
	if _, err := s.db.ExecContext(ctx, `DELETE FROM collections_members WHERE spec_id IN (SELECT id FROM collections_specs WHERE builtin=1 AND slug IN (`+in+`))`, args...); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM collections_specs WHERE builtin=1 AND slug IN (`+in+`)`, args...); err != nil {
		return err
	}
	s.forgetRowMemo(ctx)
	return nil
}
