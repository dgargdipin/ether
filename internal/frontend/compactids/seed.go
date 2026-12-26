package compactids

import "fmt"

// SeedXtreamSQL seeds a namespace from a trusted SQL query projecting ref.
func SeedXtreamSQL(kind, refs string) string {
	return SeedSQL("xtream", kind, refs)
}

// SeedSQL seeds a trusted namespace before its publishers begin allocating IDs.
func SeedSQL(surface, kind, refs string) string {
	return fmt.Sprintf(`
INSERT INTO frontend_compact_id_counters(surface,kind,last_id) VALUES('%[3]s','%[1]s',0)
 ON CONFLICT(surface,kind) DO NOTHING;
UPDATE frontend_compact_id_counters SET last_id=last_id WHERE surface='%[3]s' AND kind='%[1]s';
`, kind, refs, surface) + AllocateSQL(surface, kind, refs)
}

// AllocateXtreamSQL allocates missing IDs from a trusted SQL query projecting ref.
// The caller holds the write transaction and serializes namespace allocation.
func AllocateXtreamSQL(kind, refs string) string {
	return AllocateSQL("xtream", kind, refs)
}

// AllocateSQL allocates missing IDs from trusted inputs while a write
// transaction holds the namespace counter lock.
func AllocateSQL(surface, kind, refs string) string {
	return fmt.Sprintf(`
INSERT INTO frontend_compact_ids(surface,kind,ref,id)
 SELECT '%[3]s','%[1]s',r.ref,c.last_id+ROW_NUMBER() OVER (ORDER BY r.ref)
 FROM (SELECT DISTINCT ref FROM (%[2]s) AS candidates WHERE ref<>'') r
 CROSS JOIN frontend_compact_id_counters c
 WHERE c.surface='%[3]s' AND c.kind='%[1]s'
 AND NOT EXISTS (SELECT 1 FROM frontend_compact_ids i WHERE i.surface='%[3]s' AND i.kind='%[1]s' AND i.ref=r.ref);
UPDATE frontend_compact_id_counters SET last_id=COALESCE(
 (SELECT MAX(id) FROM frontend_compact_ids WHERE surface='%[3]s' AND kind='%[1]s'),0)
 WHERE surface='%[3]s' AND kind='%[1]s' AND last_id<COALESCE(
 (SELECT MAX(id) FROM frontend_compact_ids WHERE surface='%[3]s' AND kind='%[1]s'),0);
`, kind, refs, surface)
}
