package client

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cbpb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/callback"
	fspb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/fileserver"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
)

// setupUnreachableClient returns a client in its root, which holds docs/ and a cached notes.txt.
// Its callback listener is down, so each test decides which invalidations arrive.
func setupUnreachableClient(t *testing.T) (*CacheHandler, *Client) {
	t.Helper()
	t.Cleanup(withTempWorkingDir(t))
	h, c, cleanup := setupCacheHandlerTest(t)
	t.Cleanup(cleanup)
	c.AttachCacheHandler(h)
	_ = c.stopCallback()
	c.stopCallback = nil
	requireRead(t, h, "notes.txt", "original payload")
	return h, c
}

func requireRead(t *testing.T, h *CacheHandler, name, want string) {
	t.Helper()
	got, err := h.ReadFile(name)
	if err != nil {
		t.Fatalf("ReadFile(%s) failed: %v", name, err)
	}
	if string(got) != want {
		t.Fatalf("ReadFile(%s) = %q; want %q", name, got, want)
	}
}

// remoteWrite changes a file in the root without going through the client's cache.
func remoteWrite(t *testing.T, c *Client, name, data string) *domain.FID {
	t.Helper()
	ctx, root := context.Background(), c.rootFID.ToProto()
	created, err := c.serverConn.CreateFile(ctx, &fspb.CreateFileRequest{
		Name: name, RootUser: "alice", Fid: root, Type: fspb.InodeType_FILE,
	})
	if err != nil || !created.Success {
		t.Fatalf("remote create failed: resp=%+v err=%v", created, err)
	}
	written, err := c.serverConn.WriteFile(ctx, &fspb.WriteFileRequest{ParentFid: root, Name: name, Data: []byte(data)})
	if err != nil || !written.Success {
		t.Fatalf("remote write failed: resp=%+v err=%v", written, err)
	}
	return domain.FIDFromProto(created.Fid)
}

func deliver(t *testing.T, c *Client, fid *domain.FID, event uint64) {
	t.Helper()
	resp, err := (&callbackServer{client: c}).Invalidate(context.Background(),
		&cbpb.InvalidateRequest{Fid: fid.ToProto(), NewVersion: event})
	if err != nil || !resp.Success {
		t.Fatalf("Invalidate failed: resp=%+v err=%v", resp, err)
	}
}

func listed(t *testing.T, h *CacheHandler, name string) bool {
	t.Helper()
	files, err := h.ListFiles()
	if err != nil {
		t.Fatalf("ListFiles failed: %v", err)
	}
	for _, f := range files {
		if f.Name == name {
			return true
		}
	}
	return false
}

// Callbacks only cover the current directory, so a copy cached before leaving it cannot be trusted.
func TestReadAfterReturningToDirectoryIsFresh(t *testing.T) {
	for _, back := range []string{"..", "/"} {
		t.Run("cd "+back, func(t *testing.T) {
			h, c := setupUnreachableClient(t)
			if err := h.ChangeDirectory("docs"); err != nil {
				t.Fatal(err)
			}
			remoteWrite(t, c, "notes.txt", "modified payload")
			if err := h.ChangeDirectory(back); err != nil {
				t.Fatal(err)
			}
			requireRead(t, h, "notes.txt", "modified payload")
		})
	}
}

func TestReadAfterRefreshIsFreshWhenCallbackWasMissed(t *testing.T) {
	h, c := setupUnreachableClient(t)
	remoteWrite(t, c, "notes.txt", "modified payload")
	if err := h.Refresh(); err != nil {
		t.Fatal(err)
	}
	requireRead(t, h, "notes.txt", "modified payload")
}

func TestListingFollowsCallbacksWithoutRefresh(t *testing.T) {
	h, c := setupUnreachableClient(t)

	remoteWrite(t, c, "new.txt", "new")
	deliver(t, c, c.rootFID, callbackEventDirNewFile)
	if !listed(t, h, "new.txt") {
		t.Fatal("new.txt is missing after its callback")
	}

	resp, err := c.serverConn.DeleteFile(context.Background(), &fspb.DeleteFileRequest{
		Fid: h.curr.children["notes.txt"].fid.ToProto(), RootUser: "alice",
	})
	if err != nil || !resp.Success {
		t.Fatalf("remote delete failed: resp=%+v err=%v", resp, err)
	}
	deliver(t, c, c.rootFID, callbackEventFileDeleted)
	if _, err := h.ReadFile("notes.txt"); err == nil {
		t.Fatal("a deleted file is still readable from the cache")
	}
	if listed(t, h, "notes.txt") {
		t.Fatal("notes.txt is still listed after its callback")
	}
}

// A recreated file has a new FID, so its update callback does not match the cached entry.
func TestReadAfterRemoteDeleteAndRecreateIsFresh(t *testing.T) {
	h, c := setupUnreachableClient(t)
	resp, err := c.serverConn.DeleteFile(context.Background(), &fspb.DeleteFileRequest{
		Fid: h.curr.children["notes.txt"].fid.ToProto(), RootUser: "alice",
	})
	if err != nil || !resp.Success {
		t.Fatalf("remote delete failed: resp=%+v err=%v", resp, err)
	}
	fid := remoteWrite(t, c, "notes.txt", "recreated payload")
	deliver(t, c, c.rootFID, callbackEventFileDeleted)
	deliver(t, c, c.rootFID, callbackEventDirNewFile)
	deliver(t, c, fid, callbackEventFileUpdated)
	requireRead(t, h, "notes.txt", "recreated payload")
}

// The path is resolved with ChangeDir, which also moves where the fileserver thinks the client is.
func TestDownloadByPathKeepsCurrentDirectoryNotifications(t *testing.T) {
	t.Cleanup(withTempWorkingDir(t))
	fsAddr, _, cleanup := startTestFileServerGRPC(t, "")
	t.Cleanup(cleanup)
	alice := connectTestClient(t, "alice", "alice", fsAddr)
	t.Cleanup(alice.Disconnect)
	if _, err := alice.CreateDirectory("docs"); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(t.TempDir(), "docs")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.Upload(local); err != nil {
		t.Fatal(err)
	}

	notices := make(chan string, 8)
	alice.SetNotifyWriter(chanWriter(notices))
	if err := alice.Download("docs/a.txt"); err != nil {
		t.Fatal(err)
	}
	remoteWrite(t, alice, "late.txt", "late")
	select {
	case got := <-notices:
		if !strings.Contains(got, "[NOTIFY]") {
			t.Fatalf("unexpected notice %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no notice for a change in the current directory after downloading docs/a.txt")
	}
}

type chanWriter chan string

func (w chanWriter) Write(p []byte) (int, error) {
	w <- string(p)
	return len(p), nil
}

// Run with -race: callbacks arrive on gRPC goroutines while the shell walks the same tree.
func TestCallbacksDuringCommands(t *testing.T) {
	h, c := setupUnreachableClient(t)
	c.SetNotifyWriter(io.Discard)
	s := &callbackServer{client: c}
	req := &cbpb.InvalidateRequest{Fid: h.curr.children["notes.txt"].fid.ToProto(), NewVersion: callbackEventFileUpdated}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			_, _ = s.Invalidate(context.Background(), req)
		}
	}()
	for i := 0; i < 20; i++ {
		requireRead(t, h, "notes.txt", "original payload")
	}
	<-done
}
