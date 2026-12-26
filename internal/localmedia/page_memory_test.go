package localmedia

import (
	"fmt"
	"runtime"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A poll reads a page for every folder of the library. It takes memory for
// the files of the folder, not for the largest page.
func TestFolderPagesTakeMemoryForTheirFiles(t *testing.T) {
	ctx := t.Context()
	const folders, limit, most = 200, 512, 16 << 10
	perPage := func(read func(dir string) (int, error)) uint64 {
		t.Helper()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := range folders {
			if n, err := read(fmt.Sprint("Show ", i)); err != nil || n != 1 {
				t.Fatalf("folder %d: %d files, %v", i, n, err)
			}
		}
		runtime.ReadMemStats(&after)
		return (after.TotalAlloc - before.TotalAlloc) / folders
	}

	idx, err := newArrScanIndex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.close()
	for i := range folders {
		if _, err := idx.db.ExecContext(ctx, `INSERT INTO files VALUES(?,?,?,1,'','','',x'',0)`,
			fmt.Sprintf("Show %d/1.mkv", i), fmt.Sprint("Show ", i), fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	if got := perPage(func(dir string) (int, error) { p, err := idx.Page(ctx, dir, "", limit); return len(p), err }); got > most {
		t.Errorf("the scan index takes %d bytes for a folder with one file, want at most %d", got, most)
	}

	svc, err := New(store.OpenTest(t), Options{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := svc.CreateRoot(ctx, core.LibraryID(1), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := range folders {
		if _, err := svc.db.ExecContext(ctx, `INSERT INTO local_files(id,root_id,relpath,dir,created_at,updated_at) VALUES(?,?,?,?,1,1)`,
			i+1, root.ID, fmt.Sprintf("Show %d/1.mkv", i), fmt.Sprint("Show ", i)); err != nil {
			t.Fatal(err)
		}
	}
	state := scanStateAdapter{r: NewRunner(svc, RunnerOptions{})}
	id := strconv.FormatInt(root.ID, 10)
	if got := perPage(func(dir string) (int, error) { p, err := state.IndexedFilePage(id, dir, "", limit); return len(p), err }); got > most {
		t.Errorf("the stored files take %d bytes for a folder with one file, want at most %d", got, most)
	}
}
