# SQLite page 1 overwrite in Ether v0.3.34

## What the preserved file shows

The supplied first page decodes as a 4 KiB SQLite index leaf with 135
records. Each record contains `show`, integer zero, a real number, and a
64-bit rowid. The reals descend from 4.55 to 0.0, and 131 of the 135 are
exactly one decimal place. That pattern fits
`catalog_titles_type_browse_rating (type, browsable, rating DESC)`.
The similarly shaped popularity index is another possibility. A leaf page
by itself cannot identify its root index. The new accent-fold indexes
store folded text or text-derived keys and have different record shapes.
[Reported page dump](https://github.com/user-attachments/files/36202593/first-pages.txt).

The reporter found exactly one byte-for-byte match at offset 13,371,920,384
(SQLite page 3,264,630), surrounded by other index pages. The first-page
SHA-256 is `80440a32988e3a88e25259f0888a6076fe361456b4d28a1faf986cb900b9c810`.
This gives high confidence that the first page holds a misplaced index
page. The 9.2 GB snapshot was compacted by SQLite, so its size cannot date
allocation of the matching page in the live file. The first failed start
in the surviving logs likewise cannot date the original damage.
The scheduled backup worker needs a started database, so startup failure
can explain missed backups. The logs for the first missed backup are gone.
[Incident timeline and reporter's scan](https://github.com/braedonsaunders/ether/issues/1359).

## Write paths reviewed

| Path | What the release and beta code do |
| --- | --- |
| Startup and pre-upgrade copy | An empty or missing database gets a complete migrated image through an atomic file replacement. An existing database gets a pre-migration `VACUUM INTO` with a separate, exclusively created temporary file. The rename publishes the snapshot at the backup path. Startup permission changes affect metadata. |
| Schema changes and tier migration | The accent-fold indexes in the reported release run as SQLite index builds after startup. The tier migration gates its SQL work on a snapshot or backup and changes rows through SQLite. Both can generate many writes in the log. Ether supplies SQL and never supplies physical page offsets. |
| Backups and analysis | A scheduled or manual backup uses `VACUUM INTO` in a private staging directory and archives that result. Planner analysis attaches the live database read-only and builds statistics in a separate scratch database whose journaling and sync are disabled. The live database uses ordinary locking and WAL. |
| Restore and rollback | SQLite files are extracted to staging. Startup holds the data directory lock and moves whole files, including sidecars when present, before opening the replacement database. Rollback closes the database before moving the files back. |
| Maintenance and checkpoint | Incremental vacuum, in-place compaction, and checkpoints use SQLite's pager. The live pool uses WAL with `synchronous=NORMAL`, a background passive checkpoint, and a truncate checkpoint for specific lifecycle and bulk jobs. The main database mapping is read-only. The logged 16 GiB was a requested limit and SQLite caps the effective map below 2 GiB. |
| Docker | The release image's entrypoint creates directories and adjusts permissions and ownership. Image replacement keeps the bind-mounted data directory. The reported directory was on direct local XFS, without the Unraid user-share layer. |

The Linux amd64 release pins modernc SQLite v1.63.0 and libc v1.80.1.
The pager and WAL checkpoint widen the page index to 64 bits before
multiplying by the page size. The Unix VFS passes the 64-bit offset through
`pwrite64`. Even a hypothetical 32-bit byte offset wrap would land at
487,018,496, corresponding to SQLite page 118,902. The SQLite 3.54.1 engine
already includes the documented WAL-reset race fix.
[SQLite WAL-reset bug](https://sqlite.org/wal.html#walresetbug).

The checkpoint reads a frame payload using the frame number from the WAL
index and writes it using the associated database page number. A committed
frame that already labels this payload as page 1 could account for the
observed overwrite. So could an incorrect live WAL index mapping, even
with the frame labelled correctly, or a misdirected write outside the
checkpoint. WAL recovery validates frame headers and data with rolling
checksums, so simply changing the on-disk page number would normally cause
recovery to reject the frame. The surviving database contains no frame
metadata. The WAL from before the restore is unavailable, and the
reporter's current WAL belongs to the restored copy. Confidence in a
specific writer or trigger remains low. The incident has no verified
root-cause fix.
[SQLite WAL format](https://www.sqlite.org/fileformat.html#the_write_ahead_log).

## Beta safeguard

The existing integrity check can see a page from the WAL in place of the
main file's page. During startup with a migration recovery marker, Ether
now finishes the checkpoint and closes the startup pool before reading
the main file's header. This avoids dropping SQLite's process-wide POSIX
locks by closing a raw file descriptor while SQLite is open. Ether then
reopens the database and runs the existing integrity check. Failure leaves
the marker and snapshot in place. The extra checkpoint can add startup
time after a large upgrade. Normal starts without the marker skip it.
File-backed pools open in read/write mode so SQLite cannot recreate a file
that disappears after the startup check.
[SQLite's explanation of POSIX lock handling](https://www.sqlite.org/howtocorrupt.html#_posix_advisory_locks_canceled_by_a_separate_thread_doing_close_).
