package client

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	fspb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/fileserver"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func setupCacheHandlerTest(t *testing.T) (*CacheHandler, *Client, func()) {
	t.Helper()

	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	c := connectTestClient(t, "alice", "alice", fsAddr)

	if _, err := c.CreateDirectory("docs"); err != nil {
		cleanupFS()
		t.Fatalf("CreateDirectory docs failed: %v", err)
	}
	if _, err := c.CreateFile("notes.txt"); err != nil {
		cleanupFS()
		t.Fatalf("CreateFile notes.txt failed: %v", err)
	}
	if err := c.WriteFile("notes.txt", []byte("original payload")); err != nil {
		cleanupFS()
		t.Fatalf("WriteFile notes.txt failed: %v", err)
	}

	h := NewCacheHandler(c, c.rootFID)
	if h == nil {
		cleanupFS()
		t.Fatalf("NewCacheHandler returned nil")
	}

	cleanup := func() {
		h.ClearCache()
		cleanupFS()
	}

	return h, c, cleanup
}

func withTempWorkingDir(t *testing.T) func() {
	t.Helper()

	originalWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd failed: %v", err)
	}
	tempWD := t.TempDir()
	if err := os.Chdir(tempWD); err != nil {
		t.Fatalf("Chdir failed: %v", err)
	}
	if err := os.MkdirAll(CacheDir, 0755); err != nil {
		t.Fatalf("failed to create cache dir: %v", err)
	}

	return func() {
		_ = os.Chdir(originalWD)
	}
}

func TestNewCacheHandlerPopulatesRootChildren(t *testing.T) {
	h, _, cleanup := setupCacheHandlerTest(t)
	defer cleanup()

	if h.root == nil || h.curr == nil {
		t.Fatalf("expected root and current nodes to be initialized")
	}
	if h.root.Name != "mydrive" {
		t.Fatalf("unexpected root name: got=%q", h.root.Name)
	}

	if _, ok := h.root.children["docs"]; !ok {
		t.Fatalf("expected docs directory in cache root children")
	}
	if _, ok := h.root.children["notes.txt"]; !ok {
		t.Fatalf("expected notes.txt in cache root children")
	}
}

func TestCacheHandlerReadFileMissThenHit(t *testing.T) {
	restoreWD := withTempWorkingDir(t)
	defer restoreWD()

	h, c, cleanup := setupCacheHandlerTest(t)
	defer cleanup()

	// Without its callback the change below stays unannounced, so only a cache hit returns the old content.
	_ = c.stopCallback()
	c.stopCallback = nil

	firstRead, err := h.ReadFile("notes.txt")
	if err != nil {
		t.Fatalf("ReadFile miss failed: %v", err)
	}
	if got, want := string(firstRead), "original payload"; got != want {
		t.Fatalf("first read mismatch: got=%q want=%q", got, want)
	}

	node := h.curr.children["notes.txt"]
	if node == nil || !node.contentCached || node.contentUID == "" {
		t.Fatalf("expected notes.txt node to be cached with contentUID")
	}

	if err := c.WriteFile("notes.txt", []byte("new remote payload")); err != nil {
		t.Fatalf("WriteFile to mutate remote content failed: %v", err)
	}

	secondRead, err := h.ReadFile("notes.txt")
	if err != nil {
		t.Fatalf("ReadFile hit failed: %v", err)
	}
	if got, want := string(secondRead), "original payload"; got != want {
		t.Fatalf("expected cached read to return original cached content: got=%q want=%q", got, want)
	}
}

func TestCacheHandlerNavigationAndPath(t *testing.T) {
	h, _, cleanup := setupCacheHandlerTest(t)
	defer cleanup()

	if err := h.ChangeDirectory(".trash"); err == nil {
		t.Fatalf("expected cd into .trash to fail")
	}

	if err := h.ChangeDirectory("docs"); err != nil {
		t.Fatalf("ChangeDirectory docs failed: %v", err)
	}
	if h.curr.Name != "docs" {
		t.Fatalf("unexpected current dir after cd docs: got=%q", h.curr.Name)
	}

	path, err := h.Path()
	if err != nil {
		t.Fatalf("Path failed: %v", err)
	}
	if !strings.Contains(path, "/docs") {
		t.Fatalf("unexpected cache path: %q", path)
	}

	if err := h.ChangeDirectory(".."); err != nil {
		t.Fatalf("ChangeDirectory .. failed: %v", err)
	}
	if h.curr != h.root {
		t.Fatalf("expected to return to root after cd ..")
	}

	if err := h.ChangeDirectory("/"); err != nil {
		t.Fatalf("ChangeDirectory / failed: %v", err)
	}

	if err := h.ChangeDirectory("missing"); err == nil {
		t.Fatalf("expected cd into missing directory to fail")
	}
}

func TestCacheHandlerShowTrash(t *testing.T) {
	h, _, cleanup := setupCacheHandlerTest(t)
	defer cleanup()

	if _, err := h.TrashFile("notes.txt", false); err != nil {
		t.Fatalf("TrashFile failed: %v", err)
	}

	entries, err := h.ShowTrash()
	if err != nil {
		t.Fatalf("ShowTrash failed: %v", err)
	}

	found := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name, "notes.txt") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected trashed file in show trash output")
	}
}

func TestCacheHandlerClearTrash(t *testing.T) {
	h, _, cleanup := setupCacheHandlerTest(t)
	defer cleanup()

	if _, err := h.TrashFile("notes.txt", false); err != nil {
		t.Fatalf("TrashFile failed: %v", err)
	}

	deleted, err := h.ClearTrash()
	if err != nil {
		t.Fatalf("ClearTrash failed: %v", err)
	}
	if deleted == 0 {
		t.Fatalf("expected ClearTrash to delete at least one entry")
	}

	entries, err := h.ShowTrash()
	if err != nil {
		t.Fatalf("ShowTrash failed: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty trash after clear, got=%d", len(entries))
	}
}

func TestCacheHandlerDeleteFromTrash(t *testing.T) {
	h, _, cleanup := setupCacheHandlerTest(t)
	defer cleanup()

	if _, err := h.TrashFile("notes.txt", false); err != nil {
		t.Fatalf("TrashFile failed: %v", err)
	}

	if err := h.DeleteFromTrash("notes.txt"); err != nil {
		t.Fatalf("DeleteFromTrash failed: %v", err)
	}

	entries, err := h.ShowTrash()
	if err != nil {
		t.Fatalf("ShowTrash failed: %v", err)
	}
	for _, e := range entries {
		if e.Name == "notes.txt" {
			t.Fatalf("expected notes.txt to be permanently removed from trash")
		}
	}
}

func TestCacheHandlerUploadTrashRestoreDeleteFlow(t *testing.T) {
	restoreWD := withTempWorkingDir(t)
	defer restoreWD()

	h, _, cleanup := setupCacheHandlerTest(t)
	defer cleanup()

	localPath := filepath.Join(".", "upload.txt")
	if err := os.WriteFile(localPath, []byte("from local disk"), 0644); err != nil {
		t.Fatalf("failed to create local upload file: %v", err)
	}

	if err := h.Upload(localPath, filepath.Base(localPath)); err != nil {
		t.Fatalf("Upload failed: %v", err)
	}

	uploaded := h.curr.children["upload.txt"]
	if uploaded == nil || uploaded.fid == nil || uploaded.Type != domain.InodeTypeFile {
		t.Fatalf("uploaded file not reflected properly in cache: %+v", uploaded)
	}

	if _, err := h.TrashFile("upload.txt", false); err != nil {
		t.Fatalf("TrashFile failed: %v", err)
	}
	if _, ok := h.curr.children["upload.txt"]; ok {
		t.Fatalf("expected upload.txt removed from current cache after trash")
	}

	if _, err := h.RestoreFile("upload.txt"); err != nil {
		t.Fatalf("RestoreFile failed: %v", err)
	}
	if _, ok := h.root.children["upload.txt"]; !ok {
		t.Fatalf("expected upload.txt to reappear in root cache after restore")
	}

	if err := h.DeleteFile("upload.txt", false); err != nil {
		t.Fatalf("DeleteFile failed: %v", err)
	}
	if _, ok := h.root.children["upload.txt"]; ok {
		t.Fatalf("expected upload.txt removed from cache after delete")
	}
}

func TestCacheHandlerClearCacheRemovesCachedFiles(t *testing.T) {
	restoreWD := withTempWorkingDir(t)
	defer restoreWD()

	h, _, cleanup := setupCacheHandlerTest(t)
	defer cleanup()

	f1 := filepath.Join(CacheDir, "a.bin")
	f2 := filepath.Join(CacheDir, "b.bin")
	_ = os.WriteFile(f1, []byte("a"), 0644)
	_ = os.WriteFile(f2, []byte("b"), 0644)

	h.ClearCache()

	entries, err := os.ReadDir(CacheDir)
	if err != nil {
		t.Fatalf("ReadDir(cache) failed: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected cache directory to be empty after ClearCache, got=%d entries", len(entries))
	}
}

// uploadCacheTest starts a server that refuses the data of files named failName and, while
// *failListing is set, every folder listing.
func uploadCacheTest(t *testing.T, failName string, failListing *atomic.Bool) *CacheHandler {
	t.Helper()
	restoreWD := withTempWorkingDir(t)
	t.Cleanup(restoreWD)
	failData := grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		return handler(srv, failNamedStream{ss, failName})
	})
	listing := grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if failListing != nil && failListing.Load() && strings.HasSuffix(info.FullMethod, "/ListDir") {
			return nil, status.Error(codes.Unavailable, "listing failed")
		}
		return handler(ctx, req)
	})
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "", failData, listing)
	t.Cleanup(cleanupFS)
	c := connectTestClient(t, "alice", "alice", fsAddr)
	// Users get no notice of their own changes; without a session this test server would send them.
	_ = c.stopCallback()
	c.stopCallback = nil
	h := NewCacheHandler(c, c.rootFID)
	t.Cleanup(h.ClearCache)
	return h
}

type failNamedStream struct {
	grpc.ServerStream
	name string
}

func (s failNamedStream) RecvMsg(m any) error {
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	if req, ok := m.(*fspb.UploadFileRequest); ok && req.Name == s.name && len(req.Chunk) > 0 {
		return status.Error(codes.Unavailable, "connection lost")
	}
	return nil
}

func writeLocalFolder(t *testing.T, files map[string]int) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "photos")
	for name, size := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, size), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// ls must show what the server holds after a folder upload, also one cut off halfway.
func TestCacheHandlerListsUploadedFolder(t *testing.T) {
	files := map[string]int{"a.jpg": 5000, "c.jpg": 2000, filepath.Join("sub", "b.jpg"): 3000}
	tests := []struct {
		name     string
		failName string
		want     uint64
	}{
		{"complete", "", 10000},
		{"cut off", "c.jpg", 5000}, // a.jpg arrives before c.jpg fails
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := uploadCacheTest(t, tt.failName, nil)
			err := h.Upload(writeLocalFolder(t, files), "photos")
			if (err != nil) != (tt.failName != "") {
				t.Fatalf("Upload returned %v", err)
			}

			listed, err := h.ListFiles()
			if err != nil {
				t.Fatalf("ListFiles failed: %v", err)
			}
			for _, f := range listed {
				if f.Name == "photos" {
					if f.Size != tt.want {
						t.Fatalf("ls shows photos with %d bytes, the server holds %d", f.Size, tt.want)
					}
					return
				}
			}
			t.Fatalf("ls does not show photos: %+v", listed)
		})
	}
}

func TestCacheHandlerUploadAfterFailedListing(t *testing.T) {
	var failListing atomic.Bool
	h := uploadCacheTest(t, "", &failListing)
	if err := h.Upload(writeLocalFolder(t, map[string]int{"a.jpg": 10}), "photos"); err != nil {
		t.Fatalf("Upload failed: %v", err)
	}

	failListing.Store(true)
	if err := h.ChangeDirectory("photos"); err != nil {
		t.Fatalf("ChangeDirectory failed: %v", err)
	}
	local := filepath.Join(t.TempDir(), "b.jpg")
	if err := os.WriteFile(local, []byte("jpeg"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := h.Upload(local, "b.jpg"); err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
}
