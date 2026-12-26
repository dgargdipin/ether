package localmedia

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

func libraryAllowed(ctx context.Context, libraryID core.LibraryID) bool {
	if libraryID <= 0 {
		return false
	}
	allowed, restricted := core.CatalogViewerAllowedLibraries(ctx)
	if !restricted {
		return true
	}
	return slices.Contains(allowed, libraryID)
}

func normalizePersonalChain(chain []string) ([]string, string) {
	if len(chain) == 0 {
		return []string{}, ""
	}
	clean := make([]string, 0, len(chain))
	for _, raw := range chain {
		for _, seg := range strings.Split(strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/"), "/") {
			seg = strings.TrimSpace(seg)
			if seg == "" || seg == "." || seg == ".." {
				continue
			}
			if normSeg, err := NormalizeRelPath(seg); err == nil {
				clean = append(clean, normSeg)
			}
		}
	}
	if len(clean) == 0 {
		return []string{}, ""
	}
	return clean, strings.Join(clean, "/")
}

func (s *Service) ensurePersonalFolderChainTx(ctx context.Context, tx *sql.Tx, libraryID core.LibraryID, chain []string) error {
	for i := range chain {
		folderPath := strings.Join(chain[:i+1], "/")
		folderParent := strings.Join(chain[:i], "/")
		folderName := chain[i]
		var existingID int64
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM local_personal_folders WHERE library_id=? AND path=?`,
			int64(libraryID), folderPath).Scan(&existingID)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		folderID, err := nextSeq(ctx, tx, 3)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx,
			`INSERT INTO local_personal_folders(id, library_id, path, parent_path, name)
			VALUES(?, ?, ?, ?, ?) ON CONFLICT(library_id, path) DO NOTHING`,
			folderID, int64(libraryID), folderPath, folderParent, folderName)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if inserted > 0 {
			if err := writePersonalSearch(ctx, tx, int64(libraryID), 0, folderID, folderName); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) upsertPersonalTx(ctx context.Context, tx *sql.Tx, libraryID core.LibraryID, fileID, mtimeNano int64, chain []string, title string) error {
	cleanChain, parentPath := normalizePersonalChain(chain)
	var oldParent string
	hadOld := false
	if err := tx.QueryRowContext(ctx, `SELECT parent_path FROM local_personal WHERE file_id=?`, fileID).Scan(&oldParent); err == nil {
		hadOld = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := s.ensurePersonalFolderChainTx(ctx, tx, libraryID, cleanChain); err != nil {
		return err
	}
	chainJSON, _ := json.Marshal(cleanChain)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO local_personal(file_id, library_id, parent_path, mtime, folder_chain, title)
		VALUES(?, ?, ?, ?, ?, ?)
		ON CONFLICT(file_id) DO UPDATE SET
			library_id=excluded.library_id,
			parent_path=excluded.parent_path,
			mtime=excluded.mtime,
			folder_chain=excluded.folder_chain,
			title=excluded.title`,
		fileID, int64(libraryID), parentPath, mtimeNano, string(chainJSON), title); err != nil {
		return err
	}
	if err := writePersonalSearch(ctx, tx, int64(libraryID), 1, fileID, title); err != nil {
		return err
	}
	if hadOld && oldParent != "" && oldParent != parentPath {
		return s.prunePersonalFolderChainTx(ctx, tx, libraryID, oldParent)
	}
	return nil
}

func (s *Service) deletePersonalTx(ctx context.Context, tx *sql.Tx, libraryID core.LibraryID, fileID int64) error {
	var oldParent string
	var oldLib int64
	err := tx.QueryRowContext(ctx, `SELECT library_id, parent_path FROM local_personal WHERE file_id=?`, fileID).Scan(&oldLib, &oldParent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM local_personal WHERE file_id=?`, fileID); err != nil {
		return err
	}
	targetLib := libraryID
	if targetLib == 0 && oldLib > 0 {
		targetLib = core.LibraryID(oldLib)
	}
	if targetLib > 0 && oldParent != "" {
		return s.prunePersonalFolderChainTx(ctx, tx, targetLib, oldParent)
	}
	return nil
}

func (s *Service) prunePersonalFolderChainTx(ctx context.Context, tx *sql.Tx, libraryID core.LibraryID, startPath string) error {
	for cur := startPath; cur != ""; cur = dirOf(cur) {
		var one int
		err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM local_personal WHERE library_id=? AND parent_path=? LIMIT 1`,
			int64(libraryID), cur).Scan(&one)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		err = tx.QueryRowContext(ctx,
			`SELECT 1 FROM local_personal_folders WHERE library_id=? AND parent_path=? LIMIT 1`,
			int64(libraryID), cur).Scan(&one)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM local_personal_folders WHERE library_id=? AND path=?`,
			int64(libraryID), cur); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) prunePersonalFoldersTx(ctx context.Context, tx *sql.Tx, libraryID core.LibraryID) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT path FROM local_personal_folders WHERE library_id=? ORDER BY length(path) DESC, path DESC`,
		int64(libraryID))
	if err != nil {
		return err
	}
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			_ = rows.Close()
			return err
		}
		paths = append(paths, p)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, p := range paths {
		var one int
		if err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM local_personal WHERE library_id=? AND parent_path=? LIMIT 1`,
			int64(libraryID), p).Scan(&one); err == nil {
			continue
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM local_personal_folders WHERE library_id=? AND parent_path=? LIMIT 1`,
			int64(libraryID), p).Scan(&one); err == nil {
			continue
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM local_personal_folders WHERE library_id=? AND path=?`,
			int64(libraryID), p); err != nil {
			return err
		}
	}
	return nil
}

func normalizePersonalPageBounds(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 5000 {
		limit = 5000
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func probeDuration(raw string) time.Duration {
	if p, ok := ParseProbe(raw); ok && p.Info.Duration > 0 {
		return p.Info.Duration
	}
	return 0
}

// CountPersonalItems counts the personal video leaves of libraryID visible to
// ctx's viewer.
func (s *Service) CountPersonalItems(ctx context.Context, libraryID core.LibraryID) (int, error) {
	if s == nil || !libraryAllowed(ctx, libraryID) {
		return 0, nil
	}
	return personalCount(ctx, s.db, libraryID, "", 1, false)
}

// A scope has at most two counter rows per kind: direct children and
// descendants. SUM reads just those counters.
func personalCount(ctx context.Context, read store.Querier, libraryID core.LibraryID, scope string, kind int, direct bool) (int, error) {
	query := `SELECT COALESCE(SUM(total), 0) FROM local_personal_counts WHERE library_id=? AND scope=? AND kind=?`
	if direct {
		query += ` AND direct=1`
	}
	var total int
	err := read.QueryRowContext(ctx, query, int64(libraryID), scope, kind).Scan(&total)
	return total, err
}

func (s *Service) populateFolderCountsAndParent(ctx context.Context, f *PersonalFolder) error {
	if f.ParentPath != "" && f.ParentID == 0 {
		var pid int64
		if err := s.db.QueryRowContext(ctx,
			`SELECT id FROM local_personal_folders WHERE library_id=? AND path=?`,
			int64(f.LibraryID), f.ParentPath).Scan(&pid); err == nil {
			f.ParentID = pid
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	err := s.db.QueryRowContext(ctx, personalChildCountSQL, int64(f.LibraryID), f.Path).Scan(&f.ChildCount)

	return err
}

const personalChildCountSQL = `SELECT COALESCE(SUM(total), 0) FROM local_personal_counts
	WHERE library_id=? AND scope=? AND direct=1`

// GetPersonalFolder returns one personal folder node by ID, enforcing viewer
// library restrictions.
func (s *Service) GetPersonalFolder(ctx context.Context, folderID int64) (PersonalFolder, error) {
	if s == nil || folderID <= 0 {
		return PersonalFolder{}, ErrNotFound
	}
	var f PersonalFolder
	var libID int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id, library_id, path, parent_path, name FROM local_personal_folders WHERE id=?`,
		folderID).Scan(&f.ID, &libID, &f.Path, &f.ParentPath, &f.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return PersonalFolder{}, ErrNotFound
	}
	if err != nil {
		return PersonalFolder{}, err
	}
	f.LibraryID = core.LibraryID(libID)
	if !libraryAllowed(ctx, f.LibraryID) {
		return PersonalFolder{}, ErrNotFound
	}
	if err := s.populateFolderCountsAndParent(ctx, &f); err != nil {
		return PersonalFolder{}, err
	}
	return f, nil
}

// GetPersonalFolderByPath returns one personal folder node by library and
// relative folder path.
func (s *Service) GetPersonalFolderByPath(ctx context.Context, libraryID core.LibraryID, folderPath string) (PersonalFolder, error) {
	if s == nil || !libraryAllowed(ctx, libraryID) {
		return PersonalFolder{}, ErrNotFound
	}
	normPath, err := normalizeDirPrefix(folderPath)
	if err != nil || normPath == "" {
		return PersonalFolder{}, ErrNotFound
	}
	var f PersonalFolder
	var libID int64
	err = s.db.QueryRowContext(ctx,
		`SELECT id, library_id, path, parent_path, name FROM local_personal_folders WHERE library_id=? AND path=?`,
		int64(libraryID), normPath).Scan(&f.ID, &libID, &f.Path, &f.ParentPath, &f.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return PersonalFolder{}, ErrNotFound
	}
	if err != nil {
		return PersonalFolder{}, err
	}
	f.LibraryID = core.LibraryID(libID)
	if err := s.populateFolderCountsAndParent(ctx, &f); err != nil {
		return PersonalFolder{}, err
	}
	return f, nil
}

// GetPersonalItem reads one personal video item and its underlying File row by
// file ID, enforcing viewer library permissions.
func (s *Service) GetPersonalItem(ctx context.Context, fileID int64) (PersonalItem, File, error) {
	if s == nil || fileID <= 0 {
		return PersonalItem{}, File{}, ErrNotFound
	}
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return PersonalItem{}, File{}, err
	}
	if f.MatchState != StatePersonal {
		return PersonalItem{}, File{}, ErrNotFound
	}
	var it PersonalItem
	var libID, mt int64
	var parentFolderID sql.NullInt64
	var chain string
	err = s.db.QueryRowContext(ctx,
		`SELECT p.library_id, p.parent_path, p.folder_chain, p.title, p.mtime, pf.id
		FROM local_personal p
		LEFT JOIN local_personal_folders pf ON pf.library_id=p.library_id AND pf.path=p.parent_path
		WHERE p.file_id=?`,
		fileID).Scan(&libID, &it.ParentPath, &chain, &it.Title, &mt, &parentFolderID)
	if errors.Is(err, sql.ErrNoRows) {
		return PersonalItem{}, File{}, ErrNotFound
	}
	if err != nil {
		return PersonalItem{}, File{}, err
	}
	if libID == 0 {
		root, rerr := s.GetRoot(ctx, f.RootID)
		if rerr != nil {
			return PersonalItem{}, File{}, rerr
		}
		libID = int64(root.LibraryID)
	}
	it.LibraryID = core.LibraryID(libID)
	if !libraryAllowed(ctx, it.LibraryID) {
		return PersonalItem{}, File{}, ErrNotFound
	}
	it.FileID = f.ID
	it.RootID = f.RootID
	it.ParentFolderID = parentFolderID.Int64
	it.RelPath = f.RelPath
	it.Size = f.Size
	it.ModTime = nanoOrZero(mt)
	if it.ModTime.IsZero() {
		it.ModTime = f.ModTime
	}
	_ = json.Unmarshal([]byte(chain), &it.FolderChain)
	it.Duration = probeDuration(f.Probe)
	it.Version = f.Version()
	it.identityVersion = f.identityVersion
	return it, f, nil
}

// ListPersonalDirectory returns one SQL-paged directory level of personal
// subfolders and video items under parentPath ("" for the library's root level).
// Totals come from the counters maintained by the scan transaction.
func (s *Service) ListPersonalDirectory(ctx context.Context, libraryID core.LibraryID, parentPath string, limit, offset int) (PersonalDirectoryPage, error) {
	return s.ListPersonalDirectoryFiltered(ctx, libraryID, parentPath, true, true, false, limit, offset)
}

// ListPersonalDirectoryFiltered pages one directory level of personal folders
// and/or video items under parentPath in SQL.
func (s *Service) ListPersonalDirectoryFiltered(ctx context.Context, libraryID core.LibraryID, parentPath string, includeFolders, includeItems, sortByMtimeDesc bool, limit, offset int) (PersonalDirectoryPage, error) {
	return s.browsePersonalPath(ctx, libraryID, PersonalBrowse{
		Scope: parentPath, Folders: includeFolders, Videos: includeItems,
		ByDate: sortByMtimeDesc, Desc: sortByMtimeDesc, Limit: limit, Offset: offset,
	})
}

// ListPersonalSubtreeVideos lists personal video leaves recursively under
// parentPath ("" for the entire library), ordered by title or mtime descending.
func (s *Service) ListPersonalSubtreeVideos(ctx context.Context, libraryID core.LibraryID, parentPath string, sortByMtimeDesc bool, limit, offset int) ([]PersonalItem, int, error) {
	page, err := s.browsePersonalPath(ctx, libraryID, PersonalBrowse{
		Scope: parentPath, Videos: true, Recursive: true,
		ByDate: sortByMtimeDesc, Desc: sortByMtimeDesc, Limit: limit, Offset: offset,
	})
	return page.Items, page.ItemTotal, err
}

func (s *Service) browsePersonalPath(ctx context.Context, libraryID core.LibraryID, q PersonalBrowse) (PersonalDirectoryPage, error) {
	if s == nil || !libraryAllowed(ctx, libraryID) || (!q.Folders && !q.Videos) {
		return PersonalDirectoryPage{}, nil
	}
	scope, err := normalizeDirPrefix(q.Scope)
	if err != nil {
		return PersonalDirectoryPage{}, err
	}
	if scope != "" {
		if _, err := s.GetPersonalFolderByPath(ctx, libraryID, scope); err != nil {
			return PersonalDirectoryPage{}, err
		}
	}
	q.Scope = scope
	return s.BrowsePersonal(ctx, libraryID, q)
}

// ListRecentPersonal returns the most-recent personal video leaves of libraryID
// ordered by file mtime descending (standing Recently added fallback when no
// release date exists). Uses local_personal_mtime index.
func (s *Service) ListRecentPersonal(ctx context.Context, libraryID core.LibraryID, limit int, excluded ...core.RatingKey) ([]PersonalItem, error) {
	if s == nil || !libraryAllowed(ctx, libraryID) {
		return nil, nil
	}
	limit, _ = normalizePersonalPageBounds(limit, 0)
	args := []any{int64(libraryID)}
	var ids []int64
	for _, key := range excluded {
		if id, ok := key.LocalFileID(); ok {
			ids = append(ids, id)
		}
	}
	var omit string
	if len(ids) > 0 {
		bind, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		keys := "SELECT value FROM json_each(?)"
		if store.DialectOf(s.db) == store.Postgres {
			keys = "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))"
		}
		omit = " AND p.file_id NOT IN (" + keys + ")"
		args = append(args, string(bind))
	}
	return queryPersonalItems(ctx, s.db,
		`SELECT p.file_id, f.root_id, p.library_id, p.parent_path, f.relpath, p.folder_chain, p.title, f.size, p.mtime, f.probe, COALESCE(pf.id, 0), f.mtime, f.key_volume, f.key_index,
		COALESCE(f.identity_mtime,f.mtime), COALESCE(f.identity_volume,f.key_volume), COALESCE(f.identity_index,f.key_index)
		FROM local_personal p
		JOIN local_files f ON f.id=p.file_id
		LEFT JOIN local_personal_folders pf ON pf.library_id=p.library_id AND pf.path=p.parent_path
		WHERE p.library_id=?`+omit+`
		ORDER BY p.mtime DESC, p.file_id DESC
		LIMIT ?`, append(args, limit)...)
}

// PersonalRecentByIDs hydrates just the personal video keys on a recent page.
func (s *Service) PersonalRecentByIDs(ctx context.Context, libraryID core.LibraryID, ids []int64) ([]PersonalItem, error) {
	if s == nil || !libraryAllowed(ctx, libraryID) || len(ids) == 0 {
		return nil, nil
	}
	bind, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	keys := "SELECT value FROM json_each(?)"
	if store.DialectOf(s.db) == store.Postgres {
		keys = "SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON))"
	}
	return queryPersonalItems(ctx, s.db,
		`SELECT p.file_id, f.root_id, p.library_id, p.parent_path, f.relpath, p.folder_chain, p.title, f.size, p.mtime, f.probe,
			COALESCE(pf.id,0), f.mtime, f.key_volume, f.key_index, COALESCE(f.identity_mtime,f.mtime),
			COALESCE(f.identity_volume,f.key_volume), COALESCE(f.identity_index,f.key_index)
		FROM local_personal p JOIN local_files f ON f.id=p.file_id
		LEFT JOIN local_personal_folders pf ON pf.library_id=p.library_id AND pf.path=p.parent_path
		WHERE p.library_id=? AND p.file_id IN (`+keys+")", libraryID, string(bind))
}

// PersonalByFileID provides an indexed continuation for library exports.
func (s *Service) PersonalByFileID(ctx context.Context, libraryID core.LibraryID, after int64, limit int) ([]PersonalItem, error) {
	if s == nil || !libraryAllowed(ctx, libraryID) {
		return nil, nil
	}
	return queryPersonalItems(ctx, s.db,
		`SELECT p.file_id, f.root_id, p.library_id, p.parent_path, f.relpath, p.folder_chain, p.title, f.size, p.mtime, f.probe, COALESCE(pf.id, 0), f.mtime, f.key_volume, f.key_index,
		COALESCE(f.identity_mtime,f.mtime), COALESCE(f.identity_volume,f.key_volume), COALESCE(f.identity_index,f.key_index)
		FROM local_personal p
		JOIN local_files f ON f.id=p.file_id
		LEFT JOIN local_personal_folders pf ON pf.library_id=p.library_id AND pf.path=p.parent_path
		WHERE p.library_id=? AND p.file_id>?
		ORDER BY p.file_id LIMIT ?`, libraryID, after, min(max(limit, 1), 250))
}

func queryPersonalItems(ctx context.Context, read store.Querier, query string, args ...any) ([]PersonalItem, error) {
	rows, err := read.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PersonalItem
	for rows.Next() {
		var it PersonalItem
		var libID, mt, parentFolderID, fileMT, volume, index, identityMT, identityVolume, identityIndex int64
		var chain string
		var probe sql.NullString
		if err := rows.Scan(
			&it.FileID, &it.RootID, &libID, &it.ParentPath, &it.RelPath,
			&chain, &it.Title, &it.Size, &mt, &probe, &parentFolderID, &fileMT, &volume, &index, &identityMT, &identityVolume, &identityIndex,
		); err != nil {
			return nil, err
		}
		it.LibraryID = core.LibraryID(libID)
		it.ParentFolderID = parentFolderID
		it.ModTime = nanoOrZero(mt)
		_ = json.Unmarshal([]byte(chain), &it.FolderChain)
		it.Duration = probeDuration(probe.String)
		it.Version = (File{Size: it.Size, ModTime: nanoOrZero(fileMT), Key: FileKey{Volume: uint64(volume), Index: uint64(index)}}).Version()                             //nolint:gosec // stored bit patterns
		it.identityVersion = (File{Size: it.Size, ModTime: nanoOrZero(identityMT), Key: FileKey{Volume: uint64(identityVolume), Index: uint64(identityIndex)}}).Version() //nolint:gosec // stored bit patterns
		out = append(out, it)
	}
	return out, rows.Err()
}

// PersonalPlayback describes the direct release and stored media facts for a personal video.
type PersonalPlayback struct {
	Release   core.Release
	Media     core.MediaInfo
	PartCount int
}

func (s *Service) PersonalRelease(ctx context.Context, item PersonalItem, file File) (PersonalPlayback, error) {
	name := path.Base(item.RelPath)
	info := releaseparse.Parse(name)
	info.Title = item.Title
	size := item.Size
	media := core.MediaInfo{
		Container: strings.TrimPrefix(strings.ToLower(path.Ext(name)), "."),
		Duration:  item.Duration, Size: size, FileSize: size, Estimated: true,
	}
	p, ok := ParseProbe(file.Probe)
	if ok {
		p.ApplyTo(&info)
		media = p.ClientMediaInfo(size)
		if size <= 0 && p.Info.Size > 0 {
			size = p.Info.Size
		}
	}
	stack, err := s.stackManifest(ctx, item.FileID)
	if err != nil {
		return PersonalPlayback{}, err
	}
	if len(stack.members) > 0 {
		size = stack.size
		stackMedia, known := stack.mediaInfo()
		if known {
			media = stackMedia
		} else {
			media.Duration, media.Size, media.FileSize = 0, size, size
			media.Chapters, media.ChaptersProbed = nil, false
		}
	}
	guid := stack.releaseGUID(file)
	return PersonalPlayback{
		Media:     media,
		PartCount: len(stack.members),
		Release: core.Release{
			ID:       ReleaseIDFor(guid),
			GUID:     guid,
			Name:     name,
			Indexer:  "Local files",
			Protocol: "direct",
			Size:     size,
			Info:     info,
			Category: 2000,
			PubDate:  item.ModTime,
			Grabs:    1_000_000,
		},
	}, nil
}
