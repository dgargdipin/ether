package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// ParentCounts holds the indexed child and descendant leaf counts for one
// container item in a multi-level plugin kind, read from
// plugin_item_parent_tally in O(1) without walking descendants. ByLevel holds
// direct child counts partitioned by child level key (e.g. album, concert).
type ParentCounts struct {
	ChildCount int
	LeafCount  int
	ByLevel    map[string]int
}

type parentTallyKey struct {
	parent     core.ItemRef
	childLevel string
}

type parentTallyDelta struct {
	child int64
	leaf  int64
}

// ParentCountsMany returns the stored direct-child (total and per-child-level)
// and descendant-leaf counts for each ref in a single library from
// plugin_item_parent_tally. Missing refs have no stored children and are
// omitted from the returned map.
func (s *Service) ParentCountsMany(ctx context.Context, libraryID core.LibraryID, refs []core.ItemRef) (map[core.ItemRef]ParentCounts, error) {
	if s == nil || s.db == nil || libraryID <= 0 || len(refs) == 0 {
		return nil, nil
	}
	set, arg := memberRefSource(store.DialectOf(s.db) == store.Postgres, refs)
	rows, err := s.catalogueReader(ctx).QueryContext(ctx,
		`SELECT parent_ref, child_level, child_count, leaf_count FROM plugin_item_parent_tally WHERE library_id=? AND parent_ref IN (`+set+`)`, libraryID, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[core.ItemRef]ParentCounts, len(refs))
	for rows.Next() {
		var ref core.ItemRef
		var childLevel string
		var childCount, leafCount int
		if err := rows.Scan(&ref, &childLevel, &childCount, &leafCount); err != nil {
			return nil, err
		}
		pc := out[ref]
		pc.ChildCount += childCount
		pc.LeafCount += leafCount
		if childLevel != "" && childCount > 0 {
			if pc.ByLevel == nil {
				pc.ByLevel = make(map[string]int, 2)
			}
			pc.ByLevel[childLevel] += childCount
		}
		out[ref] = pc
	}
	return out, rows.Err()
}

// parentTallyTracker computes exact per-(parent_ref, child_level)
// plugin_item_parent_tally deltas from the pre-chunk state of plugin_items
// and plugin_item_parent_tally. Tracking parent links, levels, and leaf
// counts handles out-of-order inserts, reparenting, branching trees, and level
// changes within a single chunk identically to sequential writes.
type parentTallyTracker struct {
	q                 queryer
	libraryID         int64
	leafLevels        map[string]bool
	formerLeafThrough map[string]string
	parentOf          map[core.ItemRef]core.ItemRef
	levelOf           map[core.ItemRef]string
	leafOf            map[core.ItemRef]int64
	delta             map[parentTallyKey]parentTallyDelta
}

func newParentTallyTracker(ctx context.Context, q queryer, kind KindRecord, leafLevels map[string]bool, existing map[core.ItemRef]existingItemMeta) (*parentTallyTracker, error) {
	rows, err := q.QueryContext(ctx, `SELECT k.schema_version,k.decl,p.level,p.after_ref FROM plugin_kinds k
 LEFT JOIN plugin_kind_parent_leaf_repair p ON p.plugin_id=k.plugin_id AND p.kind_key=k.kind_key
 WHERE k.plugin_id=? AND k.kind_key=?`, kind.PluginID, kind.KindKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	former := map[string]string{}
	for rows.Next() {
		var version int64
		var declJSON string
		var level, after sql.NullString
		if err := rows.Scan(&version, &declJSON, &level, &after); err != nil {
			return nil, err
		}
		// A PostgreSQL writer can fetch the registration before waiting on
		// the presence lock. Use the declaration published by that lock.
		if version != kind.SchemaVersion {
			var decl plugins.MediaKindMeta
			if err := json.Unmarshal([]byte(declJSON), &decl); err != nil {
				return nil, err
			}
			leafLevels = decl.LeafLevels()
			kind.SchemaVersion = version
		}
		if level.Valid {
			former[level.String] = after.String
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	parentOf := make(map[core.ItemRef]core.ItemRef, len(existing))
	levelOf := make(map[core.ItemRef]string, len(existing))
	for ref, ex := range existing {
		parentOf[ref] = ex.parentRef
		levelOf[ref] = ex.level
	}
	return &parentTallyTracker{
		q:                 q,
		libraryID:         int64(kind.LibraryID),
		leafLevels:        leafLevels,
		formerLeafThrough: former,
		parentOf:          parentOf,
		levelOf:           levelOf,
		leafOf:            make(map[core.ItemRef]int64),
		delta:             make(map[parentTallyKey]parentTallyDelta),
	}, nil
}

func (t *parentTallyTracker) isLeaf(level string) bool {
	return level != "" && t.leafLevels[level]
}

func (t *parentTallyTracker) ownLeaf(ref core.ItemRef, level string) int64 {
	after, pending := t.formerLeafThrough[level]
	if t.isLeaf(level) || pending && string(ref) > after {
		return 1
	}
	return 0
}

func (t *parentTallyTracker) primeParents(ctx context.Context, refs []core.ItemRef) error {
	missing := make([]core.ItemRef, 0, len(refs))
	seen := make(map[core.ItemRef]struct{}, len(refs))
	for _, r := range refs {
		if r == "" {
			continue
		}
		if _, ok := t.parentOf[r]; ok {
			continue
		}
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		missing = append(missing, r)
	}
	if len(missing) == 0 {
		return nil
	}
	const chunkSize = 250
	for start := 0; start < len(missing); start += chunkSize {
		end := min(start+chunkSize, len(missing))
		chunk := missing[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, r := range chunk {
			placeholders[i] = "?"
			args[i] = string(r)
			t.parentOf[r] = ""
			t.levelOf[r] = ""
		}
		rows, err := t.q.QueryContext(ctx,
			`SELECT item_ref, parent_ref, level FROM plugin_items WHERE item_ref IN (`+strings.Join(placeholders, ",")+`)`,
			args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var refStr, parentStr, levelStr string
			if err := rows.Scan(&refStr, &parentStr, &levelStr); err != nil {
				rows.Close()
				return err
			}
			ref := core.ItemRef(refStr)
			t.parentOf[ref] = core.ItemRef(parentStr)
			t.levelOf[ref] = levelStr
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	return nil
}

func (t *parentTallyTracker) primeLeaves(ctx context.Context, refs []core.ItemRef) error {
	missing := make([]core.ItemRef, 0, len(refs))
	seen := make(map[core.ItemRef]struct{}, len(refs))
	for _, r := range refs {
		if r == "" {
			continue
		}
		if _, ok := t.leafOf[r]; ok {
			continue
		}
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		missing = append(missing, r)
	}
	if len(missing) == 0 {
		return nil
	}
	const chunkSize = 250
	for start := 0; start < len(missing); start += chunkSize {
		end := min(start+chunkSize, len(missing))
		chunk := missing[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, 0, 1+len(chunk))
		args = append(args, t.libraryID)
		for i, r := range chunk {
			placeholders[i] = "?"
			args = append(args, string(r))
			t.leafOf[r] = 0
		}
		rows, err := t.q.QueryContext(ctx,
			`SELECT parent_ref, COALESCE(SUM(leaf_count), 0) FROM plugin_item_parent_tally WHERE library_id = ? AND parent_ref IN (`+strings.Join(placeholders, ",")+`) GROUP BY parent_ref`,
			args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var refStr string
			var leafCount int64
			if err := rows.Scan(&refStr, &leafCount); err != nil {
				rows.Close()
				return err
			}
			t.leafOf[core.ItemRef(refStr)] = leafCount
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	return nil
}

func (t *parentTallyTracker) parentAndLevel(ctx context.Context, ref core.ItemRef) (core.ItemRef, string, error) {
	if ref == "" {
		return "", "", nil
	}
	if p, ok := t.parentOf[ref]; ok {
		return p, t.levelOf[ref], nil
	}
	var parentStr, levelStr string
	err := t.q.QueryRowContext(ctx, `SELECT parent_ref, level FROM plugin_items WHERE item_ref = ?`, string(ref)).Scan(&parentStr, &levelStr)
	if errors.Is(err, sql.ErrNoRows) {
		t.parentOf[ref] = ""
		t.levelOf[ref] = ""
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	p := core.ItemRef(parentStr)
	t.parentOf[ref] = p
	t.levelOf[ref] = levelStr
	return p, levelStr, nil
}

func (t *parentTallyTracker) leafCount(ctx context.Context, ref core.ItemRef) (int64, error) {
	if ref == "" {
		return 0, nil
	}
	if n, ok := t.leafOf[ref]; ok {
		return n, nil
	}
	var leafCount int64
	err := t.q.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(leaf_count), 0) FROM plugin_item_parent_tally WHERE library_id = ? AND parent_ref = ?`,
		t.libraryID, string(ref)).Scan(&leafCount)
	if errors.Is(err, sql.ErrNoRows) {
		t.leafOf[ref] = 0
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	t.leafOf[ref] = leafCount
	return leafCount, nil
}

func (t *parentTallyTracker) addChild(parent core.ItemRef, childLevel string, d int64) {
	if parent == "" || childLevel == "" || d == 0 {
		return
	}
	k := parentTallyKey{parent: parent, childLevel: childLevel}
	cur := t.delta[k]
	cur.child += d
	t.delta[k] = cur
}

func (t *parentTallyTracker) addLeafAncestors(ctx context.Context, startParent, originRef core.ItemRef, startChildLevel string, d int64, skip map[core.ItemRef]struct{}) error {
	if startParent == "" || d == 0 {
		return nil
	}
	const maxParentHops = 8
	visited := make(map[core.ItemRef]struct{}, 4)
	if originRef != "" {
		visited[originRef] = struct{}{}
	}
	cur := startParent
	viaLevel := startChildLevel
	for hops := 0; hops < maxParentHops && cur != ""; hops++ {
		if _, seen := visited[cur]; seen {
			break
		}
		visited[cur] = struct{}{}
		if _, skipped := skip[cur]; !skipped && viaLevel != "" {
			base, err := t.leafCount(ctx, cur)
			if err != nil {
				return err
			}
			t.leafOf[cur] = base + d
			k := parentTallyKey{parent: cur, childLevel: viaLevel}
			curDelta := t.delta[k]
			curDelta.leaf += d
			t.delta[k] = curDelta
		}
		next, curLevel, err := t.parentAndLevel(ctx, cur)
		if err != nil {
			return err
		}
		cur = next
		viaLevel = curLevel
	}
	return nil
}

// apply records one item insert or structural update (parent or level change).
func (t *parentTallyTracker) apply(ctx context.Context, ref core.ItemRef, existed bool, oldParent, newParent core.ItemRef, oldLevel, newLevel string) error {
	if !existed {
		var childLeaves int64
		if !t.isLeaf(newLevel) {
			var err error
			childLeaves, err = t.leafCount(ctx, ref)
			if err != nil {
				return err
			}
		}
		sub := t.ownLeaf(ref, newLevel) + childLeaves
		t.parentOf[ref] = newParent
		t.levelOf[ref] = newLevel
		if newParent != "" {
			t.addChild(newParent, newLevel, 1)
			if sub != 0 {
				if err := t.addLeafAncestors(ctx, newParent, ref, newLevel, sub, nil); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if oldParent == newParent && oldLevel == newLevel {
		return nil
	}
	var childLeaves int64
	if !t.isLeaf(oldLevel) || !t.isLeaf(newLevel) {
		var err error
		childLeaves, err = t.leafCount(ctx, ref)
		if err != nil {
			return err
		}
	}
	oldSub := t.ownLeaf(ref, oldLevel) + childLeaves
	newSub := t.ownLeaf(ref, newLevel) + childLeaves
	if oldParent != "" {
		t.addChild(oldParent, oldLevel, -1)
		if oldSub != 0 {
			if err := t.addLeafAncestors(ctx, oldParent, ref, oldLevel, -oldSub, nil); err != nil {
				return err
			}
		}
	}
	t.parentOf[ref] = newParent
	t.levelOf[ref] = newLevel
	if newParent != "" {
		t.addChild(newParent, newLevel, 1)
		if newSub != 0 {
			if err := t.addLeafAncestors(ctx, newParent, ref, newLevel, newSub, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func applyParentTallyDeltaTx(ctx context.Context, tx *sql.Tx, libraryID core.LibraryID, delta map[parentTallyKey]parentTallyDelta) error {
	if len(delta) == 0 || libraryID <= 0 {
		return nil
	}
	keys := make([]parentTallyKey, 0, len(delta))
	for k, d := range delta {
		if d.child != 0 || d.leaf != 0 {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].parent != keys[j].parent {
			return keys[i].parent < keys[j].parent
		}
		return keys[i].childLevel < keys[j].childLevel
	})
	libID := int64(libraryID)
	for _, k := range keys {
		d := delta[k]
		refStr := string(k.parent)
		if d.child > 0 || d.leaf > 0 {
			initChild := max(d.child, 0)
			initLeaf := max(d.leaf, 0)
			if _, err := tx.ExecContext(ctx, `
INSERT INTO plugin_item_parent_tally(library_id, parent_ref, child_level, child_count, leaf_count)
VALUES(?, ?, ?, ?, ?)
ON CONFLICT(library_id, parent_ref, child_level) DO UPDATE SET
	child_count = CASE WHEN plugin_item_parent_tally.child_count + ? < 0 THEN 0 ELSE plugin_item_parent_tally.child_count + ? END,
	leaf_count  = CASE WHEN plugin_item_parent_tally.leaf_count  + ? < 0 THEN 0 ELSE plugin_item_parent_tally.leaf_count  + ? END`,
				libID, refStr, k.childLevel, initChild, initLeaf, d.child, d.child, d.leaf, d.leaf); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
UPDATE plugin_item_parent_tally
SET child_count = CASE WHEN child_count + ? < 0 THEN 0 ELSE child_count + ? END,
    leaf_count  = CASE WHEN leaf_count  + ? < 0 THEN 0 ELSE leaf_count  + ? END
WHERE library_id = ? AND parent_ref = ? AND child_level = ?`,
				d.child, d.child, d.leaf, d.leaf, libID, refStr, k.childLevel); err != nil {
				return err
			}
		}
		if d.child < 0 || d.leaf < 0 {
			if _, err := tx.ExecContext(ctx, `
DELETE FROM plugin_item_parent_tally
WHERE library_id = ? AND parent_ref = ? AND child_level = ? AND child_count <= 0 AND leaf_count <= 0`,
				libID, refStr, k.childLevel); err != nil {
				return err
			}
		}
	}
	return nil
}

func deleteParentTallyRefsTx(ctx context.Context, tx *sql.Tx, libraryID core.LibraryID, refs []core.ItemRef) error {
	if len(refs) == 0 || libraryID <= 0 {
		return nil
	}
	libID := int64(libraryID)
	const chunkSize = 250
	for start := 0; start < len(refs); start += chunkSize {
		end := min(start+chunkSize, len(refs))
		chunk := refs[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, 0, 1+len(chunk))
		args = append(args, libID)
		for i, r := range chunk {
			placeholders[i] = "?"
			args = append(args, string(r))
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM plugin_item_parent_tally WHERE library_id = ? AND parent_ref IN (`+strings.Join(placeholders, ",")+`)`,
			args...); err != nil {
			return err
		}
	}
	return nil
}

func rebuildKindParentTallyTx(ctx context.Context, tx *sql.Tx, libraryID core.LibraryID, decl plugins.MediaKindMeta) error {
	if libraryID <= 0 {
		return nil
	}
	libID := int64(libraryID)
	if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_item_parent_tally WHERE library_id = ?`, libID); err != nil {
		return err
	}
	if len(decl.Levels) < 2 {
		return nil
	}
	leafSet := decl.LeafLevels()
	leafList := make([]string, 0, len(leafSet))
	for lv := range leafSet {
		leafList = append(leafList, lv)
	}
	slices.Sort(leafList)
	if len(leafList) == 0 {
		return nil
	}
	placeholders := make([]string, len(leafList))
	args := make([]any, 0, len(leafList)+1)
	for i, lv := range leafList {
		placeholders[i] = "?"
		args = append(args, lv)
	}
	args = append(args, libID)
	if _, err := tx.ExecContext(ctx, `
INSERT INTO plugin_item_parent_tally(library_id, parent_ref, child_level, child_count, leaf_count)
SELECT library_id, parent_ref, level, COUNT(*), CAST(SUM(CASE WHEN level IN (`+strings.Join(placeholders, ",")+`) THEN 1 ELSE 0 END) AS BIGINT)
FROM plugin_items
WHERE library_id = ? AND parent_ref <> ''
GROUP BY library_id, parent_ref, level`,
		args...); err != nil {
		return err
	}

	// Propagate descendant leaf counts upward across intermediate container
	// levels ordered from deepest to shallowest so arbitrary branching trees
	// roll up accurately in one pass per depth.
	type innerLevel struct {
		key   string
		depth int
	}
	var inner []innerLevel
	for _, lv := range decl.Levels {
		if leafSet[lv.Key] {
			continue
		}
		depth := decl.LevelDepth(lv.Key)
		if depth >= 1 {
			inner = append(inner, innerLevel{key: lv.Key, depth: depth})
		}
	}
	sort.Slice(inner, func(i, j int) bool {
		if inner[i].depth != inner[j].depth {
			return inner[i].depth > inner[j].depth
		}
		return inner[i].key < inner[j].key
	})
	for _, lv := range inner {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO plugin_item_parent_tally(library_id, parent_ref, child_level, child_count, leaf_count)
SELECT i.library_id, i.parent_ref, i.level, 0, CAST(SUM(c.leaf_count) AS BIGINT)
FROM plugin_items i
JOIN (
	SELECT library_id, parent_ref, SUM(leaf_count) AS leaf_count
	FROM plugin_item_parent_tally
	WHERE library_id = ?
	GROUP BY library_id, parent_ref
) c
  ON c.library_id = i.library_id AND c.parent_ref = i.item_ref
WHERE i.library_id = ? AND i.level = ? AND i.parent_ref <> '' AND c.leaf_count > 0
GROUP BY i.library_id, i.parent_ref, i.level
ON CONFLICT(library_id, parent_ref, child_level) DO UPDATE SET
	leaf_count = plugin_item_parent_tally.leaf_count + excluded.leaf_count`,
			libID, libID, lv.key); err != nil {
			return err
		}
	}
	return nil
}

const (
	migration15SQLiteDDL = `
CREATE TABLE plugin_item_parent_tally (
	library_id  INTEGER NOT NULL,
	parent_ref  TEXT    NOT NULL,
	child_count INTEGER NOT NULL DEFAULT 0,
	leaf_count  INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (library_id, parent_ref)
);
`
	migration15PostgresDDL = `
CREATE TABLE plugin_item_parent_tally (
	library_id  BIGINT           NOT NULL,
	parent_ref  TEXT COLLATE "C" NOT NULL,
	child_count BIGINT           NOT NULL DEFAULT 0,
	leaf_count  BIGINT           NOT NULL DEFAULT 0,
	PRIMARY KEY (library_id, parent_ref)
);
`
	migration16SQLiteDDL = `
DROP TABLE IF EXISTS plugin_item_parent_tally;
CREATE TABLE plugin_item_parent_tally (
	library_id  INTEGER NOT NULL,
	parent_ref  TEXT    NOT NULL,
	child_level TEXT    NOT NULL DEFAULT '',
	child_count INTEGER NOT NULL DEFAULT 0,
	leaf_count  INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (library_id, parent_ref, child_level)
);
CREATE INDEX IF NOT EXISTS plugin_items_parent_level ON plugin_items(library_id, parent_ref, level, idx, item_ref);
`
	migration16PostgresDDL = `
DROP TABLE IF EXISTS plugin_item_parent_tally;
CREATE TABLE plugin_item_parent_tally (
	library_id  BIGINT           NOT NULL,
	parent_ref  TEXT COLLATE "C" NOT NULL,
	child_level TEXT             NOT NULL DEFAULT '',
	child_count BIGINT           NOT NULL DEFAULT 0,
	leaf_count  BIGINT           NOT NULL DEFAULT 0,
	PRIMARY KEY (library_id, parent_ref, child_level)
);
CREATE INDEX IF NOT EXISTS plugin_items_parent_level ON plugin_items(library_id, parent_ref, level, idx, item_ref);
`
)

func applyMigration15SQLite(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, migration15SQLiteDDL)
	return err
}

func applyMigration15Postgres(ctx context.Context, tx *sql.Tx) error {
	if err := analyzePostgresBackfill(ctx, tx, "plugin_items", "plugin_kinds"); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, migration15PostgresDDL)
	return err
}

func applyMigration16SQLite(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, migration16SQLiteDDL); err != nil {
		return err
	}
	return backfillParentTallyTx(ctx, tx)
}

func applyMigration16Postgres(ctx context.Context, tx *sql.Tx) error {
	if err := analyzePostgresBackfill(ctx, tx, "plugin_items", "plugin_kinds"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, migration16PostgresDDL); err != nil {
		return err
	}
	return backfillParentTallyTx(ctx, tx)
}

func backfillParentTallyTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT library_id, decl FROM plugin_kinds WHERE library_id > 0`)
	if err != nil {
		return err
	}
	type kindRow struct {
		libraryID core.LibraryID
		declJSON  string
	}
	var kinds []kindRow
	for rows.Next() {
		var libID int64
		var declJSON string
		if err := rows.Scan(&libID, &declJSON); err != nil {
			rows.Close()
			return err
		}
		kinds = append(kinds, kindRow{libraryID: core.LibraryID(libID), declJSON: declJSON})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, k := range kinds {
		var decl plugins.MediaKindMeta
		if err := json.Unmarshal([]byte(k.declJSON), &decl); err != nil || len(decl.Levels) < 2 {
			continue
		}
		if err := rebuildKindParentTallyTx(ctx, tx, k.libraryID, decl); err != nil {
			return err
		}
	}
	return nil
}

func init() {
	const component = "plugin_parent_leaf_repair"
	store.RegisterAfterVersion(component, 1, "pluginitems", 1)
	store.Register(component, 1, `
CREATE TABLE IF NOT EXISTS plugin_kind_parent_leaf_repair (
 plugin_id TEXT NOT NULL, kind_key TEXT NOT NULL, level TEXT NOT NULL, after_ref TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(plugin_id,kind_key,level),
 FOREIGN KEY(plugin_id,kind_key) REFERENCES plugin_kinds(plugin_id,kind_key) ON DELETE CASCADE
);`)
}

func hasPendingParentLeaves(ctx context.Context, q queryer, pluginID, kindKey string) (bool, error) {
	var pending bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plugin_kind_parent_leaf_repair WHERE plugin_id=? AND kind_key=?)`, pluginID, kindKey).Scan(&pending)
	return pending, err
}

func queueParentLeafChangesTx(ctx context.Context, tx *sql.Tx, pluginID, kindKey string, levels []string) error {
	args := make([]any, 0, len(levels)*3)
	rows := make([]string, 0, len(levels))
	for _, level := range levels {
		rows = append(rows, "(?,?,?)")
		args = append(args, pluginID, kindKey, level)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO plugin_kind_parent_leaf_repair(plugin_id,kind_key,level) VALUES `+
		strings.Join(rows, ",")+` ON CONFLICT(plugin_id,kind_key,level) DO NOTHING`, args...)
	return err
}

// Repair one keyed page of former leaves. Only their actual ancestors are
// updated. Item mutations use the same cursor to account for each leaf until
// this transaction subtracts its old contribution.
func applyParentLeafRepairChunk(ctx context.Context, tx *sql.Tx, pluginID, kindKey string) (bool, error) {
	var level, after string
	err := tx.QueryRowContext(ctx, `SELECT level,after_ref FROM plugin_kind_parent_leaf_repair
 WHERE plugin_id=? AND kind_key=? ORDER BY level LIMIT 1`, pluginID, kindKey).Scan(&level, &after)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	const pageSize = 64
	prefix := string(core.NewItemRef(pluginID, kindKey, ""))
	// The canonical prefix ends with ':'. Its exclusive bytewise upper
	// bound has ';' in that position. Read a fixed primary-key page even
	// if only a few items in the kind are at the affected level.
	end := prefix[:len(prefix)-1] + ";"
	rows, err := tx.QueryContext(ctx, `SELECT item_ref,level FROM plugin_items
 WHERE item_ref>? AND item_ref<? ORDER BY item_ref LIMIT ?`, max(after, prefix), end, pageSize)
	if err != nil {
		return false, err
	}
	var refs []any
	var count int
	for rows.Next() {
		var itemLevel string
		if err := rows.Scan(&after, &itemLevel); err != nil {
			rows.Close()
			return false, err
		}
		count++
		if itemLevel == level {
			refs = append(refs, after)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(refs) > 0 {
		_, err = tx.ExecContext(ctx, `
WITH RECURSIVE ancestors(library_id,parent_ref,child_level,depth) AS (
 SELECT library_id,parent_ref,level,1 FROM plugin_items
 WHERE item_ref IN (`+store.Placeholders(len(refs))+`) AND parent_ref<>''
 UNION ALL
 SELECT a.library_id,i.parent_ref,i.level,a.depth+1
 FROM ancestors a JOIN plugin_items i ON i.item_ref=a.parent_ref AND i.library_id=a.library_id
 WHERE a.depth<8 AND i.parent_ref<>''
), delta AS (
 SELECT library_id,parent_ref,child_level,COUNT(*) AS n FROM ancestors GROUP BY library_id,parent_ref,child_level
)
UPDATE plugin_item_parent_tally AS t
SET leaf_count=CASE WHEN t.leaf_count>d.n THEN t.leaf_count-d.n ELSE 0 END
FROM delta d WHERE t.library_id=d.library_id AND t.parent_ref=d.parent_ref
 AND t.child_level=d.child_level AND t.leaf_count>0`, refs...)
		if err != nil {
			return false, err
		}
	}
	if count < pageSize {
		_, err = tx.ExecContext(ctx, `DELETE FROM plugin_kind_parent_leaf_repair WHERE plugin_id=? AND kind_key=? AND level=?`,
			pluginID, kindKey, level)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE plugin_kind_parent_leaf_repair SET after_ref=? WHERE plugin_id=? AND kind_key=? AND level=?`,
			after, pluginID, kindKey, level)
	}
	return false, err
}
