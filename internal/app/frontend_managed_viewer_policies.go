package app

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/trackprefs"
)

type managedViewerPoliciesKey struct{}

type managedViewerPolicyRow struct {
	safety, liveTV sql.NullString
	password       bool
}

type managedViewerPolicies struct {
	rows     map[int64]managedViewerPolicyRow
	revision int64
	hasTV    bool
}

// WithManagedViewerPolicies prepares the fresh policy inputs used in the
// owner-only user listing. Playback and other callers keep their own reads.
func (s surfacePreferences) WithManagedViewerPolicies(ctx context.Context, ids []int64) context.Context {
	rows, err := s.app.users.QueryViewerBatch(ctx, ids, `,
 shared AS (SELECT generation,EXISTS(SELECT 1 FROM livetv_channels LIMIT 1) AS has_tv,
 (SELECT rules FROM trackprefs_rules WHERE user_id=0) AS shared_rules
 FROM viewer_policy_generation WHERE id=1)
SELECT u.id,p.policy,l.data,r.rules,shared.shared_rules,
 EXISTS(SELECT 1 FROM identity_links i WHERE i.viewer_id=u.id AND i.provider='local' AND i.password_hash<>'' AND u.active=1 AND u.origin<>'dlna_guest'),
 shared.generation,shared.has_tv
FROM requested_viewers u
LEFT JOIN safety_policies p ON p.user_id=u.id
LEFT JOIN livetv_policies l ON l.user_id=u.id
LEFT JOIN trackprefs_rules r ON r.user_id=u.id
CROSS JOIN shared`)
	if err != nil {
		return ctx
	}
	defer rows.Close()
	page := managedViewerPolicies{rows: make(map[int64]managedViewerPolicyRow, len(ids))}
	rules := make(map[int64]sql.NullString, len(ids)+1)
	for rows.Next() {
		var id int64
		var row managedViewerPolicyRow
		var own, shared sql.NullString
		if err := rows.Scan(&id, &row.safety, &row.liveTV, &own, &shared, &row.password, &page.revision, &page.hasTV); err != nil {
			return ctx
		}
		page.rows[id] = row
		rules[id], rules[0] = own, shared
	}
	if rows.Err() != nil {
		return ctx
	}
	return context.WithValue(trackprefs.WithStoredViewerRules(ctx, rules), managedViewerPoliciesKey{}, page)
}
