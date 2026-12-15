package app

import (
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("vela_downloads", "auth", "safety")
	store.Register("vela_downloads", 1, `
CREATE TABLE vela_download_admission (id INTEGER PRIMARY KEY);
INSERT INTO vela_download_admission (id) VALUES (1);
CREATE TABLE vela_download_jobs (
	id TEXT PRIMARY KEY,
	viewer_id BIGINT NOT NULL `+auth.ViewerCascadeForeignKeySQL+`,
	device TEXT NOT NULL,
	request_key TEXT NOT NULL,
	digest TEXT NOT NULL,
	title BIGINT NOT NULL,
	node TEXT NOT NULL,
	boot TEXT NOT NULL,
	state TEXT NOT NULL,
	lease_until BIGINT NOT NULL,
	created BIGINT NOT NULL,
	changed BIGINT NOT NULL,
	expires BIGINT NOT NULL DEFAULT 0,
	payload TEXT NOT NULL,
	UNIQUE (viewer_id, device, request_key)
);
CREATE INDEX vela_download_jobs_state ON vela_download_jobs(state, viewer_id);
CREATE INDEX vela_download_jobs_title ON vela_download_jobs(title);
`)
	store.RegisterViewerTable("vela_downloads", "vela_download_jobs", "viewer_id", store.ViewerMergeDrop)
}
