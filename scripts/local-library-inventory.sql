-- Run on a fixture or a read-only copy with :library_id bound to the library ID.
-- Compare title_key with the IDs returned by a complete Library browse.
WITH files AS (
    SELECT f.* FROM local_roots r JOIN local_files f ON f.root_id = r.id
    WHERE r.library_id = :library_id
), versions AS (
    SELECT title_key, COUNT(*) AS file_count FROM files
    WHERE title_key <> 0 AND match_state = 'matched' GROUP BY title_key
), local_rank AS (
    SELECT entry_id FROM local_personal_rank_rows
    WHERE library_id = :library_id AND scope = '~mixed:title'
      AND kind IN (3, 4) AND coverage = 1 AND ordering = 2
)
SELECT m.key AS title_key, t.title, t.type, COALESCE(v.file_count, 0) AS matched_files,
       CASE WHEN lr.entry_id IS NULL THEN 0 ELSE 1 END AS in_local_title_rank,
       CASE WHEN cr.key IS NULL THEN 0 ELSE 1 END AS in_catalogue_rank,
       t.browsable, t.adult, t.release_known, t.released_ts, t.status,
       t.language, t.vote_count, t.popularity, t.detail,
       CASE WHEN t.poster <> '' THEN 1 ELSE 0 END AS has_poster,
       t.content_rating, t.enforcement_rating, t.collection_id
FROM libraries_catalogue_members m
LEFT JOIN catalog_titles t ON t.key = m.key
LEFT JOIN versions v ON v.title_key = m.key
LEFT JOIN local_rank lr ON lr.entry_id = m.key
LEFT JOIN catalog_rank cr ON cr.key = m.key
WHERE m.source_id = ('local:' || CAST(:library_id AS TEXT))
ORDER BY m.key;

-- These are file rows. Personal videos and extras have their own views;
-- unmatched files have no catalogue title key to compare with the page.
SELECT f.match_state, f.match_kind, COUNT(*) AS files,
       SUM(CASE WHEN f.title_key = 0 THEN 1 ELSE 0 END) AS without_title,
       SUM(CASE WHEN f.catalogue_pending = 1 AND f.title_key <> 0 AND t.key IS NULL THEN 1 ELSE 0 END) AS awaiting_title,
       SUM(CASE WHEN f.missing_since <> 0 OR f.unreadable <> 0 THEN 1 ELSE 0 END) AS unavailable_files
FROM local_roots r JOIN local_files f ON f.root_id = r.id
LEFT JOIN catalog_titles t ON t.key = f.title_key
WHERE r.library_id = :library_id
GROUP BY f.match_state, f.match_kind
ORDER BY f.match_state, f.match_kind;
