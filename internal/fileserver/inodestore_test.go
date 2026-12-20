package fileserver

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestInodeStorePersistence(t *testing.T) {
	dir := t.TempDir()

	store1, err := NewInodeStore(dir)
	if err != nil {
		t.Fatalf("NewInodeStore failed: %v", err)
	}

	id0 := store1.GetOrAssign("alice")
	id1 := store1.GetOrAssign("alice/.trash")
	id2 := store1.GetOrAssign("alice/docs")
	id3 := store1.GetOrAssign("alice/docs/report.pdf")
	id4 := store1.GetOrAssign("bob")

	if err := store1.Save(); err != nil {
		t.Fatalf("store1.Save() failed: %v", err)
	}

	// Create a second store instance on the same directory (simulating restart)
	store2, err := NewInodeStore(dir)
	if err != nil {
		t.Fatalf("NewInodeStore (reloaded) failed: %v", err)
	}

	if got := store2.GetOrAssign("alice"); got != id0 {
		t.Errorf("alice ID mismatch: got %d, want %d", got, id0)
	}
	if got := store2.GetOrAssign("alice/.trash"); got != id1 {
		t.Errorf("alice/.trash ID mismatch: got %d, want %d", got, id1)
	}
	if got := store2.GetOrAssign("alice/docs"); got != id2 {
		t.Errorf("alice/docs ID mismatch: got %d, want %d", got, id2)
	}
	if got := store2.GetOrAssign("alice/docs/report.pdf"); got != id3 {
		t.Errorf("alice/docs/report.pdf ID mismatch: got %d, want %d", got, id3)
	}
	if got := store2.GetOrAssign("bob"); got != id4 {
		t.Errorf("bob ID mismatch: got %d, want %d", got, id4)
	}

	// Verify next allocation starts from nextInodeID
	newID := store2.GetOrAssign("charlie")
	if newID <= id4 {
		t.Errorf("expected newID > id4 (%d), got %d", id4, newID)
	}
}

func TestInodeStoreDeterministicID(t *testing.T) {
	dir := t.TempDir()
	store, err := NewInodeStore(dir)
	if err != nil {
		t.Fatalf("NewInodeStore failed: %v", err)
	}

	idFirst := store.GetOrAssign("jassi/proj.c3p")
	for i := 0; i < 10; i++ {
		idSubsequent := store.GetOrAssign("jassi/proj.c3p")
		if idSubsequent != idFirst {
			t.Fatalf("iteration %d: expected deterministic ID %d, got %d", i, idFirst, idSubsequent)
		}
	}
}

func TestInodeStoreRenamePrefix(t *testing.T) {
	dir := t.TempDir()
	store, err := NewInodeStore(dir)
	if err != nil {
		t.Fatalf("NewInodeStore failed: %v", err)
	}

	dirID := store.GetOrAssign("jassi/folder")
	f1ID := store.GetOrAssign("jassi/folder/file1.txt")
	f2ID := store.GetOrAssign("jassi/folder/sub/file2.txt")
	otherID := store.GetOrAssign("jassi/other.txt")

	// Move jassi/folder -> jassi/.trash/folder
	store.RenamePrefix("jassi/folder", "jassi/.trash/folder")

	// Old paths should no longer exist in index
	if _, ok := store.Get("jassi/folder"); ok {
		t.Errorf("expected old dir path to be removed")
	}
	if _, ok := store.Get("jassi/folder/file1.txt"); ok {
		t.Errorf("expected old file1 path to be removed")
	}
	if _, ok := store.Get("jassi/folder/sub/file2.txt"); ok {
		t.Errorf("expected old file2 path to be removed")
	}

	// New paths should retain exact same IDs
	if id, ok := store.Get("jassi/.trash/folder"); !ok || id != dirID {
		t.Errorf("trashed folder ID mismatch: got %d, want %d", id, dirID)
	}
	if id, ok := store.Get("jassi/.trash/folder/file1.txt"); !ok || id != f1ID {
		t.Errorf("trashed file1 ID mismatch: got %d, want %d", id, f1ID)
	}
	if id, ok := store.Get("jassi/.trash/folder/sub/file2.txt"); !ok || id != f2ID {
		t.Errorf("trashed file2 ID mismatch: got %d, want %d", id, f2ID)
	}

	// Unrelated path untouched
	if id, ok := store.Get("jassi/other.txt"); !ok || id != otherID {
		t.Errorf("other path ID mismatch: got %d, want %d", id, otherID)
	}
}

func TestInodeStoreRemove(t *testing.T) {
	dir := t.TempDir()
	store, err := NewInodeStore(dir)
	if err != nil {
		t.Fatalf("NewInodeStore failed: %v", err)
	}

	id := store.GetOrAssign("temp.txt")
	store.Remove("temp.txt")

	if _, exists := store.Get("temp.txt"); exists {
		t.Errorf("expected temp.txt to be removed")
	}

	// Re-assigning should allocate a NEW ID, not reuse the removed one
	newID := store.GetOrAssign("temp.txt")
	if newID == id {
		t.Errorf("expected new Inode ID for re-created file, got recycled ID %d", id)
	}
}

func TestInodeStorePathNormalization(t *testing.T) {
	dir := t.TempDir()
	store, err := NewInodeStore(dir)
	if err != nil {
		t.Fatalf("NewInodeStore failed: %v", err)
	}

	id1 := store.GetOrAssign("alice/photos/cat.jpg")
	// Windows-style backslashes and redundant dots
	id2 := store.GetOrAssign(filepath.Join("alice", "photos", "cat.jpg"))
	id3 := store.GetOrAssign("./alice/photos/cat.jpg")

	if id1 != id2 || id1 != id3 {
		t.Errorf("path normalization failed: id1=%d, id2=%d, id3=%d", id1, id2, id3)
	}
}

// A server can be killed at any moment, and one that starts without its index numbers every
// folder again, so that clients upload into the wrong one.
func TestInodeStoreSaveNeverLeavesNoIndex(t *testing.T) {
	dir := t.TempDir()
	store, err := NewInodeStore(dir)
	if err != nil {
		t.Fatalf("NewInodeStore failed: %v", err)
	}
	if err := store.Save(); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	stop, missing := make(chan struct{}), make(chan int)
	go func() {
		n := 0
		for {
			select {
			case <-stop:
				missing <- n
				return
			default:
				if _, err := os.Stat(store.indexPath); os.IsNotExist(err) {
					n++
				}
			}
		}
	}()
	for i := range 300 {
		store.GetOrAssign(fmt.Sprintf("alice/f%d", i))
		store.canAppend = false // appending cannot lose the file, so write it in full every time
		_ = store.Save() // Windows may refuse while the file is being looked at; the old index stays then
	}
	close(stop)
	if n := <-missing; n > 0 {
		t.Errorf("the index was missing %d times while it was being saved", n)
	}
	if err := store.Save(); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	reloaded, err := NewInodeStore(dir)
	if err != nil {
		t.Fatalf("NewInodeStore failed: %v", err)
	}
	for i := range 300 {
		if _, ok := reloaded.Get(fmt.Sprintf("alice/f%d", i)); !ok {
			t.Fatalf("f%d is not in the saved index", i)
		}
	}
}

func openInodeStore(t *testing.T, dir string) *InodeStore {
	t.Helper()
	store, err := NewInodeStore(dir)
	if err != nil {
		t.Fatalf("NewInodeStore failed: %v", err)
	}
	return store
}

func saveInodeStore(t *testing.T, store *InodeStore) {
	t.Helper()
	if err := store.Save(); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
}

// Every uploaded file saves the index, so a save must not get slower as the server fills up.
// Allocations stand in for time here: rewriting the whole index takes some for every file in it.
func TestInodeStoreSaveCostDoesNotGrowWithTheServer(t *testing.T) {
	store := openInodeStore(t, t.TempDir())
	for i := range 20000 {
		store.GetOrAssign(fmt.Sprintf("alice/f%d", i))
	}
	saveInodeStore(t, store)

	i := 0
	allocs := testing.AllocsPerRun(20, func() {
		i++
		store.GetOrAssign(fmt.Sprintf("bob/f%d", i))
		saveInodeStore(t, store)
	})
	if allocs > 1000 {
		t.Errorf("saving one new file took %.0f allocations on a server with 20000 files", allocs)
	}
}

func TestInodeStoreChangesSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	// An index as earlier versions wrote it.
	old := "{\n  \"next_inode_id\": 9,\n  \"path_to_id\": {\n    \"alice\": 3,\n    \"alice/old\": 8\n  }\n}"
	if err := os.WriteFile(filepath.Join(dir, inodeIndexFilename), []byte(old), 0644); err != nil {
		t.Fatal(err)
	}

	store := openInodeStore(t, dir)
	want := map[string]uint64{"alice": 3}
	saveInodeStore(t, store)
	for _, p := range []string{"alice/docs", "alice/docs/a & b.txt", "alice/gone"} {
		want[p] = store.GetOrAssign(p)
		saveInodeStore(t, store)
	}
	store.Remove("alice/gone")
	delete(want, "alice/gone")
	saveInodeStore(t, store)
	store.RenamePrefix("alice/docs", "alice/.trash/docs")
	want["alice/.trash/docs"], want["alice/.trash/docs/a & b.txt"] = want["alice/docs"], want["alice/docs/a & b.txt"]
	delete(want, "alice/docs")
	delete(want, "alice/docs/a & b.txt")
	saveInodeStore(t, store)
	store.RenamePrefix("alice/old", "alice/new")
	want["alice/new"] = 8
	saveInodeStore(t, store)

	for range 2 { // the second start reads what the first one wrote
		restarted := openInodeStore(t, dir)
		if !maps.Equal(restarted.data.PathToID, want) {
			t.Fatalf("index after a restart is %v, want %v", restarted.data.PathToID, want)
		}
		if restarted.NextInodeID() < store.NextInodeID() {
			t.Fatalf("IDs would be given out again: next is %d, was %d", restarted.NextInodeID(), store.NextInodeID())
		}
		saveInodeStore(t, restarted)
	}
}

// A kill or a full disk can cut the file anywhere.
func TestInodeStoreSurvivesACutOffSave(t *testing.T) {
	dir := t.TempDir()
	store := openInodeStore(t, dir)
	want := store.GetOrAssign("alice")
	saveInodeStore(t, store)
	whole, err := os.Stat(store.indexPath)
	if err != nil {
		t.Fatal(err)
	}
	store.GetOrAssign("alice/docs")
	saveInodeStore(t, store)
	after, err := os.ReadFile(store.indexPath)
	if err != nil {
		t.Fatal(err)
	}

	for size := whole.Size(); size < int64(len(after)); size++ {
		if err := os.WriteFile(store.indexPath, after[:size], 0644); err != nil {
			t.Fatal(err)
		}
		restarted := openInodeStore(t, dir)
		if id, ok := restarted.Get("alice"); !ok || id != want {
			t.Fatalf("cut at byte %d of %d: alice is %d (known: %v), want %d", size, len(after), id, ok, want)
		}
		// What is saved from here on must be readable, too.
		saveInodeStore(t, restarted)
		id := restarted.GetOrAssign("alice/new")
		saveInodeStore(t, restarted)
		if got, ok := openInodeStore(t, dir).Get("alice/new"); !ok || got != id {
			t.Fatalf("cut at byte %d of %d: a later save was lost", size, len(after))
		}
	}
}

func TestInodeStoreSaveReplacesAMissingIndex(t *testing.T) {
	dir := t.TempDir()
	store := openInodeStore(t, dir)
	want := store.GetOrAssign("alice")
	saveInodeStore(t, store)
	if err := os.Remove(store.indexPath); err != nil {
		t.Fatal(err)
	}
	store.GetOrAssign("alice/docs")
	saveInodeStore(t, store)
	if id, ok := openInodeStore(t, dir).Get("alice"); !ok || id != want {
		t.Errorf("alice is %d (known: %v), want %d", id, ok, want)
	}
}

func TestInodeStoreFileStaysSmall(t *testing.T) {
	store := openInodeStore(t, t.TempDir())
	saveInodeStore(t, store)
	for range 5000 { // one file, uploaded and deleted over and over
		store.GetOrAssign("alice/report.pdf")
		store.Remove("alice/report.pdf")
		saveInodeStore(t, store)
	}
	info, err := os.Stat(store.indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 100_000 {
		t.Errorf("the index of an empty server is %d bytes", info.Size())
	}
}
