package localmedia

const sidecarIdentitySchemaVersion = 16

// Match the offered extensions in textSidecarExts. Migration must skip
// everything the old ordinal skipped.
const textSidecarSQL = `(LOWER(sc.relpath) LIKE '%.srt' OR LOWER(sc.relpath) LIKE '%.vtt'
	OR LOWER(sc.relpath) LIKE '%.ass' OR LOWER(sc.relpath) LIKE '%.ssa' OR LOWER(sc.relpath) LIKE '%.sub')`

const backfillSidecarIDs = `
INSERT INTO local_sidecar_ids(file_id, relpath, sidecar_id)
SELECT sc.file_id, sc.relpath, ROW_NUMBER() OVER (PARTITION BY sc.file_id ORDER BY sc.relpath) - 1
FROM local_sidecars sc WHERE ` + textSidecarSQL + ` ON CONFLICT DO NOTHING;
`

const sidecarIdentitySchema = `
CREATE TABLE local_sidecar_ids (
	file_id BIGINT NOT NULL,
	relpath TEXT NOT NULL,
	sidecar_id BIGINT NOT NULL,
	PRIMARY KEY (file_id, sidecar_id),
	UNIQUE (file_id, relpath)
);
` + backfillSidecarIDs
