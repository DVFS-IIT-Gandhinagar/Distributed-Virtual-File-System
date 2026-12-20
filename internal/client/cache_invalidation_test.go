package client

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fspb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/fileserver"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
)

// muteWatch stops change notices while the client still believes its stream is open.
func muteWatch(c *Client) {
	c.stopWatch()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.live, c.reloadDir, c.invalid = true, false, nil
}

// setupMutedClient returns a client in its root, which holds docs/ and a cached notes.txt.
// Real notices are muted, so each test decides which ones arrive.
func setupMutedClient(t *testing.T) (*CacheHandler, *Client) {
	t.Helper()
	t.Cleanup(withTempWorkingDir(t))
	h, c, cleanup := setupCacheHandlerTest(t)
	t.Cleanup(cleanup)
	c.AttachCacheHandler(h)
	muteWatch(c)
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

func deliver(c *Client, fid *domain.FID, event fspb.WatchEventType) {
	c.handleEvent(&fspb.WatchEvent{Type: event, Fid: fid.ToProto()})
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

// Notices only cover the current directory, so a copy cached before leaving it cannot be trusted.
func TestReadAfterReturningToDirectoryIsFresh(t *testing.T) {
	for _, back := range []string{"..", "/"} {
		t.Run("cd "+back, func(t *testing.T) {
			h, c := setupMutedClient(t)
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

func TestReadAfterRefreshIsFreshWhenNoticeWasMissed(t *testing.T) {
	h, c := setupMutedClient(t)
	remoteWrite(t, c, "notes.txt", "modified payload")
	if err := h.Refresh(); err != nil {
		t.Fatal(err)
	}
	requireRead(t, h, "notes.txt", "modified payload")
}

func TestListingFollowsNoticesWithoutRefresh(t *testing.T) {
	h, c := setupMutedClient(t)

	remoteWrite(t, c, "new.txt", "new")
	deliver(c, c.rootFID, fspb.WatchEventType_WATCH_ENTRY_ADDED)
	if !listed(t, h, "new.txt") {
		t.Fatal("new.txt is missing after its notice")
	}

	resp, err := c.serverConn.DeleteFile(context.Background(), &fspb.DeleteFileRequest{
		Fid: h.curr.children["notes.txt"].fid.ToProto(), RootUser: "alice",
	})
	if err != nil || !resp.Success {
		t.Fatalf("remote delete failed: resp=%+v err=%v", resp, err)
	}
	deliver(c, c.rootFID, fspb.WatchEventType_WATCH_ENTRY_REMOVED)
	if _, err := h.ReadFile("notes.txt"); err == nil {
		t.Fatal("a deleted file is still readable from the cache")
	}
	if listed(t, h, "notes.txt") {
		t.Fatal("notes.txt is still listed after its notice")
	}
}

// A recreated file has a new FID, so its update notice does not match the cached entry.
func TestReadAfterRemoteDeleteAndRecreateIsFresh(t *testing.T) {
	h, c := setupMutedClient(t)
	resp, err := c.serverConn.DeleteFile(context.Background(), &fspb.DeleteFileRequest{
		Fid: h.curr.children["notes.txt"].fid.ToProto(), RootUser: "alice",
	})
	if err != nil || !resp.Success {
		t.Fatalf("remote delete failed: resp=%+v err=%v", resp, err)
	}
	fid := remoteWrite(t, c, "notes.txt", "recreated payload")
	deliver(c, c.rootFID, fspb.WatchEventType_WATCH_ENTRY_REMOVED)
	deliver(c, c.rootFID, fspb.WatchEventType_WATCH_ENTRY_ADDED)
	deliver(c, fid, fspb.WatchEventType_WATCH_FILE_UPDATED)
	requireRead(t, h, "notes.txt", "recreated payload")
}

// Resolving the path must not move where the fileserver thinks the client is.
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
	other := connectTestClient(t, "alice", "alice", fsAddr)
	t.Cleanup(other.Disconnect)
	remoteWrite(t, other, "late.txt", "late")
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

// Run with -race: notices arrive on another goroutine while the shell walks the same tree.
func TestNoticesDuringCommands(t *testing.T) {
	h, c := setupMutedClient(t)
	c.SetNotifyWriter(io.Discard)
	fid := h.curr.children["notes.txt"].fid
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			deliver(c, fid, fspb.WatchEventType_WATCH_FILE_UPDATED)
		}
	}()
	for i := 0; i < 20; i++ {
		requireRead(t, h, "notes.txt", "original payload")
	}
	<-done
}
