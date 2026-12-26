// Package livestat reads the size and modification time of a file that
// another handle may hold open and be writing, such as a SQLite database,
// its WAL or its shared memory.
//
// On Windows a stat by path (os.Stat, GetFileAttributesEx) reads the NTFS
// directory entry, which is brought up to date only when the writer's handle
// closes or is flushed. A WAL that SQLite holds open reads as 0 bytes there,
// however large it is, and a database file keeps the size and time it had
// when it was opened. Stat asks the file itself through a handle instead,
// which is always current. Elsewhere it is os.Stat.
package livestat

import "io/fs"

// Stat is os.Stat with the current size and modification time of a file
// that is open elsewhere. It follows symbolic links, as os.Stat does.
func Stat(path string) (fs.FileInfo, error) { return stat(path) }

// Size is the current size of the file at path.
func Size(path string) (int64, error) {
	st, err := stat(path)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}
