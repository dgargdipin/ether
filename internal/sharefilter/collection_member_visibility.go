package sharefilter

// SQLiteCollectionMemberVisibilityMaxArgs leaves room for the requested-ID
// bind and both copies of the existing title predicate's binds.
const SQLiteCollectionMemberVisibilityMaxArgs = (32766 - 1) / 2

// SQLiteCollectionMemberVisibilityCTEs builds one live title verdict per key
// in the remaining requested collections. Collections often overlap, and on
// a sparse share a member-first probe would recheck the same rejected titles
// in each collection. Check one member first so a broad share can stop early.
// The caller selects spec_id and present from collection_visibility.
func SQLiteCollectionMemberVisibilityCTEs(requested, titleCondition string, requestedArgs, titleArgs []any) (string, []any) {
	query := `WITH requested(spec_id) AS (` + requested + `),
		first_member(spec_id, present) AS MATERIALIZED (
			SELECT r.spec_id, EXISTS (
				SELECT 1 FROM (
					SELECT cm.key FROM collections_members cm
					WHERE cm.spec_id=r.spec_id AND cm.shared=1 LIMIT 1
				) member CROSS JOIN catalog_titles t NOT INDEXED
				WHERE t.key=member.key AND (` + titleCondition + `)
			)
			FROM requested r
		),
		matching_keys(key) AS MATERIALIZED (
			SELECT t.key FROM (
				SELECT DISTINCT cm.key
				FROM first_member r CROSS JOIN collections_members cm
				WHERE NOT r.present AND cm.spec_id=r.spec_id AND cm.shared=1
			) members CROSS JOIN catalog_titles t NOT INDEXED
			WHERE t.key=members.key AND (` + titleCondition + `)
		),
		collection_visibility(spec_id, present) AS (
			SELECT r.spec_id, CASE WHEN r.present THEN 1 ELSE EXISTS (
				SELECT 1 FROM collections_members cm
				WHERE cm.spec_id=r.spec_id AND cm.shared=1
				AND cm.key IN (SELECT key FROM matching_keys)
			) END
			FROM first_member r
		)`
	args := make([]any, 0, len(requestedArgs)+2*len(titleArgs))
	args = append(args, requestedArgs...)
	args = append(args, titleArgs...)
	return query, append(args, titleArgs...)
}
