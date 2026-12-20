package client

import (
	"context"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	fspb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/fileserver"
	mspb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/metaserver"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/fileserver"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/metaserver"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/storage/memory"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func startTestFileServerGRPC(t *testing.T, msAddr string, opts ...grpc.ServerOption) (addr string, fs *fileserver.FileServer, cleanup func()) {
	t.Helper()

	rootDir := t.TempDir()
	fs, err := fileserver.NewFileServer("fs-test", rootDir, msAddr)
	if err != nil {
		t.Fatalf("NewFileServer failed: %v", err)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen for file server: %v", err)
	}

	grpcServer := grpc.NewServer(opts...)
	fspb.RegisterFileServerServer(grpcServer, fileserver.NewGRPCHandler(fs))

	go func() {
		_ = grpcServer.Serve(lis)
	}()

	cleanup = func() {
		grpcServer.Stop()
		_ = lis.Close()
	}

	return lis.Addr().String(), fs, cleanup
}

func startTestMetaServerGRPC(t *testing.T) (addr string, ms *metaserver.MetaServer, cleanup func()) {
	t.Helper()

	ms, err := metaserver.NewMetaServer(context.Background(), memory.New())
	if err != nil {
		t.Fatalf("NewMetaServer failed: %v", err)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen for metaserver: %v", err)
	}

	grpcServer := grpc.NewServer()
	mspb.RegisterMetaServerServer(grpcServer, metaserver.NewGRPCHandler(ms))

	go func() {
		_ = grpcServer.Serve(lis)
	}()

	cleanup = func() {
		grpcServer.Stop()
		_ = lis.Close()
	}

	return lis.Addr().String(), ms, cleanup
}

func connectTestClient(t *testing.T, username, rootUser, fsAddr string) *Client {
	t.Helper()

	c := NewClient(username, WithInsecure())
	c.SetRootUser(rootUser)
	c.SetRootPath("mydrive", rootUser)
	if _, err := c.Connect(fsAddr); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	return c
}

func TestClientConnectAndCRUDFlow(t *testing.T) {
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()

	c := connectTestClient(t, "alice", "alice", fsAddr)

	if _, err := c.CreateDirectory("docs"); err != nil {
		t.Fatalf("CreateDirectory failed: %v", err)
	}

	if _, err := c.ChangeDirectory("docs"); err != nil {
		t.Fatalf("ChangeDirectory failed: %v", err)
	}

	if _, err := c.CreateFile("hello.txt"); err != nil {
		t.Fatalf("CreateFile failed: %v", err)
	}

	if err := c.WriteFile("hello.txt", []byte("hello world")); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	data, err := c.ReadFile("hello.txt")
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if got, want := string(data), "hello world"; got != want {
		t.Fatalf("ReadFile content mismatch: got=%q want=%q", got, want)
	}

	path, err := c.Path()
	if err != nil {
		t.Fatalf("Path failed: %v", err)
	}
	if !strings.Contains(strings.ToLower(path), "mydrive") {
		t.Fatalf("unexpected client path: %q", path)
	}
}

func TestClientUploadAndDownloadFile(t *testing.T) {
	originalWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd failed: %v", err)
	}
	tempWD := t.TempDir()
	if err := os.Chdir(tempWD); err != nil {
		t.Fatalf("Chdir failed: %v", err)
	}
	defer func() { _ = os.Chdir(originalWD) }()

	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()

	c := connectTestClient(t, "alice", "alice", fsAddr)

	localFile := filepath.Join(tempWD, "upload-me.txt")
	if err := os.WriteFile(localFile, []byte("payload from local"), 0644); err != nil {
		t.Fatalf("failed to create local upload file: %v", err)
	}

	if _, err := c.Upload(localFile); err != nil {
		t.Fatalf("Upload failed: %v", err)
	}

	if err := c.Download("upload-me.txt"); err != nil {
		t.Fatalf("Download failed: %v", err)
	}

	downloadedPath := filepath.Join(tempWD, "Download", "upload-me.txt")
	data, err := os.ReadFile(downloadedPath)
	if err != nil {
		t.Fatalf("failed to read downloaded file: %v", err)
	}
	if got, want := string(data), "payload from local"; got != want {
		t.Fatalf("downloaded content mismatch: got=%q want=%q", got, want)
	}
}

// An empty file has no chunks, so the client must still tell the server which file it means.
func TestClientUploadEmptyFile(t *testing.T) {
	for _, previous := range []string{"", "old content"} {
		t.Run("over "+strconv.Quote(previous), func(t *testing.T) {
			fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
			defer cleanupFS()
			c := connectTestClient(t, "alice", "alice", fsAddr)

			local := filepath.Join(t.TempDir(), "empty.txt")
			for _, content := range []string{previous, ""} {
				if err := os.WriteFile(local, []byte(content), 0644); err != nil {
					t.Fatal(err)
				}
				if _, err := c.Upload(local); err != nil {
					t.Fatalf("Upload of %q failed: %v", content, err)
				}
			}

			files, err := c.ListFiles()
			if err != nil {
				t.Fatalf("ListFiles failed: %v", err)
			}
			for _, f := range files {
				if f.Name == "empty.txt" && f.Size == 0 {
					return
				}
			}
			t.Fatalf("expected empty.txt with 0 bytes, got %+v", files)
		})
	}
}

// dropDataStream makes the server lose the connection as soon as file data arrives.
type dropDataStream struct{ grpc.ServerStream }

func (s dropDataStream) RecvMsg(m any) error {
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	if req, ok := m.(*fspb.UploadFileRequest); ok && len(req.Chunk) > 0 {
		return status.Error(codes.Unavailable, "connection lost")
	}
	return nil
}

// Most files fit in one chunk, so the connection can break before the server has seen any of it.
func TestClientUploadBrokenInFirstChunkLeavesNoFile(t *testing.T) {
	drop := grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		return handler(srv, dropDataStream{ss})
	})
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "", drop)
	defer cleanupFS()
	c := connectTestClient(t, "alice", "alice", fsAddr)

	local := filepath.Join(t.TempDir(), "photo.jpg")
	if err := os.WriteFile(local, []byte("jpeg bytes"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Upload(local); err == nil {
		t.Fatal("expected the upload to fail")
	}

	files, err := c.ListFiles()
	if err != nil {
		t.Fatalf("ListFiles failed: %v", err)
	}
	for _, f := range files {
		if f.Name == "photo.jpg" {
			t.Fatalf("failed upload left %s with %d bytes", f.Name, f.Size)
		}
	}
}

// Python's venv and node_modules hold links. They are skipped, and must not stop the upload.
func TestClientUploadFolderWithLinks(t *testing.T) {
	local := filepath.Join(t.TempDir(), "venv")
	if err := os.MkdirAll(filepath.Join(local, "lib"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"python": "interpreter", filepath.Join("lib", "site.py"): "module"} {
		if err := os.WriteFile(filepath.Join(local, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("lib", filepath.Join(local, "lib64")); err != nil {
		t.Skipf("cannot create links here: %v", err)
	}
	if err := os.Symlink("python", filepath.Join(local, "python3")); err != nil {
		t.Fatal(err)
	}

	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()
	c := connectTestClient(t, "alice", "alice", fsAddr)
	c.SetNotifyWriter(io.Discard)
	dir, err := c.Upload(local)
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}

	files, err := c.ListFilesAt(dir)
	if err != nil {
		t.Fatalf("ListFilesAt failed: %v", err)
	}
	got := map[string]uint64{}
	for _, f := range files {
		got[f.Name] = f.Size
	}
	want := map[string]uint64{"lib": uint64(len("module")), "python": uint64(len("interpreter"))}
	if !maps.Equal(got, want) {
		t.Fatalf("uploaded folder holds %v, want %v", got, want)
	}
}

// A name the server can't store must not stop a folder upload, and the user must learn which file.
func TestClientUploadFolderWithNamesTheServerRefuses(t *testing.T) {
	local := filepath.Join(t.TempDir(), "photos")
	if err := os.MkdirAll(local, 0755); err != nil {
		t.Fatal(err)
	}
	bad := []string{`back\slash.jpg`, "caf\xe9.jpg", ".acl", ".Trash"}
	for _, name := range append([]string{"a.jpg", "z.jpg"}, bad...) {
		_ = os.WriteFile(filepath.Join(local, name), []byte("jpeg"), 0644)
	}
	// Windows refuses a backslash and stores bytes that are not UTF-8 under another name.
	stored, err := os.ReadDir(local)
	if err != nil {
		t.Fatal(err)
	}
	var refused []string
	for _, e := range stored {
		if slices.Contains(bad, e.Name()) {
			refused = append(refused, filepath.Join(local, e.Name()))
		} else if e.Name() != "a.jpg" && e.Name() != "z.jpg" {
			_ = os.Remove(filepath.Join(local, e.Name()))
		}
	}

	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()
	c := connectTestClient(t, "alice", "alice", fsAddr)
	var notes strings.Builder
	c.SetNotifyWriter(&notes)
	dir, err := c.Upload(local)
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}

	files, err := c.ListFilesAt(dir)
	if err != nil {
		t.Fatalf("ListFilesAt failed: %v", err)
	}
	var got []string
	for _, f := range files {
		got = append(got, f.Name)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"a.jpg", "z.jpg"}) {
		t.Fatalf("uploaded folder holds %q, want a.jpg and z.jpg", got)
	}
	for _, path := range refused {
		if !strings.Contains(notes.String(), path) {
			t.Errorf("no note names %q; notes:\n%s", path, notes.String())
		}
	}
}

// Any other failure inside a folder must say which file it was.
func TestClientUploadFolderErrorNamesTheFile(t *testing.T) {
	failData := grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		return handler(srv, failNamedStream{ss, "b.jpg"})
	})
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "", failData)
	defer cleanupFS()
	c := connectTestClient(t, "alice", "alice", fsAddr)

	local := filepath.Join(t.TempDir(), "photos")
	broken := filepath.Join(local, "sub", "b.jpg")
	if err := os.MkdirAll(filepath.Dir(broken), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(broken, []byte("jpeg"), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := c.Upload(local)
	if err == nil || !strings.Contains(err.Error(), broken) {
		t.Fatalf("expected an error naming %s, got %v", broken, err)
	}
}

func TestClientDeleteTrashRestoreFlow(t *testing.T) {
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()

	c := connectTestClient(t, "alice", "alice", fsAddr)

	if _, err := c.CreateFile("delete-me.txt"); err != nil {
		t.Fatalf("CreateFile failed: %v", err)
	}

	if _, err := c.TrashFile("delete-me.txt", false); err != nil {
		t.Fatalf("TrashFile failed: %v", err)
	}

	if _, err := c.RestoreFile("delete-me.txt"); err != nil {
		t.Fatalf("RestoreFile failed: %v", err)
	}

	if err := c.DeleteFile("delete-me.txt", false); err != nil {
		t.Fatalf("DeleteFile failed: %v", err)
	}
}

func TestClientShowTrash(t *testing.T) {
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()

	c := connectTestClient(t, "alice", "alice", fsAddr)

	if _, err := c.CreateFile("to-trash.txt"); err != nil {
		t.Fatalf("CreateFile failed: %v", err)
	}
	if _, err := c.TrashFile("to-trash.txt", false); err != nil {
		t.Fatalf("TrashFile failed: %v", err)
	}

	entries, err := c.ShowTrash()
	if err != nil {
		t.Fatalf("ShowTrash failed: %v", err)
	}

	found := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name, "to-trash.txt") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected trashed file to appear in show_trash output")
	}
}

func TestClientRejectsTrashPathNavigation(t *testing.T) {
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()

	c := connectTestClient(t, "alice", "alice", fsAddr)

	if _, err := c.GetFIDForPath(".trash"); err == nil {
		t.Fatalf("expected GetFIDForPath to reject .trash path")
	}

	if err := c.Download(".trash/any.txt"); err == nil {
		t.Fatalf("expected Download to reject .trash path")
	}
}

func TestClientClearTrash(t *testing.T) {
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()

	c := connectTestClient(t, "alice", "alice", fsAddr)

	if _, err := c.CreateFile("wipe-me.txt"); err != nil {
		t.Fatalf("CreateFile failed: %v", err)
	}
	if _, err := c.TrashFile("wipe-me.txt", false); err != nil {
		t.Fatalf("TrashFile failed: %v", err)
	}

	deleted, err := c.ClearTrash()
	if err != nil {
		t.Fatalf("ClearTrash failed: %v", err)
	}
	if deleted == 0 {
		t.Fatalf("expected ClearTrash to delete at least one entry")
	}

	entries, err := c.ShowTrash()
	if err != nil {
		t.Fatalf("ShowTrash failed: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected trash to be empty after clear_trash, got %d entries", len(entries))
	}
}

func TestClientDeleteFromTrash(t *testing.T) {
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()

	c := connectTestClient(t, "alice", "alice", fsAddr)

	if _, err := c.CreateDirectory("trash-dir"); err != nil {
		t.Fatalf("CreateDirectory failed: %v", err)
	}
	if _, err := c.TrashFile("trash-dir", true); err != nil {
		t.Fatalf("TrashFile failed: %v", err)
	}

	if err := c.DeleteFromTrash("trash-dir"); err != nil {
		t.Fatalf("DeleteFromTrash failed: %v", err)
	}

	entries, err := c.ShowTrash()
	if err != nil {
		t.Fatalf("ShowTrash failed: %v", err)
	}
	for _, e := range entries {
		if e.Name == "trash-dir" {
			t.Fatalf("expected trash-dir to be permanently removed from trash")
		}
	}
}

func TestClientMetaServerRootsAndNavigation(t *testing.T) {
	mdsAddr, _, cleanupMDS := startTestMetaServerGRPC(t)
	defer cleanupMDS()

	fsAddr, fs, cleanupFS := startTestFileServerGRPC(t, mdsAddr)
	defer cleanupFS()

	if err := fs.RegisterWithMetaServer(fsAddr); err != nil {
		t.Fatalf("RegisterWithMetaServer failed: %v", err)
	}

	c := NewClient("alice", WithInsecure())

	roots, err := c.GetRoots(mdsAddr)
	if err != nil {
		t.Fatalf("GetRoots failed: %v", err)
	}
	if len(roots) == 0 || roots[0].DisplayName != "mydrive" || roots[0].Owner != "alice" || roots[0].Path != "alice" {
		t.Fatalf("unexpected roots response: %v", roots)
	}
	c.SetRootPath(roots[0].DisplayName, roots[0].Path)
	c.SetRootUser(roots[0].Owner)

	navAddr, err := c.NavigateToFileServer(mdsAddr)
	if err != nil {
		t.Fatalf("NavigateToFileServer failed: %v", err)
	}
	if navAddr != fsAddr {
		t.Fatalf("navigated address mismatch: got=%s want=%s", navAddr, fsAddr)
	}

	if _, err := c.Connect(navAddr); err != nil {
		t.Fatalf("Connect after navigation failed: %v", err)
	}
}

func TestClientEdgeCases(t *testing.T) {
	t.Run("connect invalid address", func(t *testing.T) {
		c := NewClient("alice", WithInsecure())
		if _, err := c.Connect("127.0.0.1:1"); err == nil {
			t.Fatalf("expected Connect to invalid address to fail")
		}
	})

	t.Run("delete missing file", func(t *testing.T) {
		fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
		defer cleanupFS()

		c := connectTestClient(t, "alice", "alice", fsAddr)
		if err := c.DeleteFile("missing.txt", false); err == nil {
			t.Fatalf("expected deleting missing file to fail")
		}
	})

	t.Run("trash empty name", func(t *testing.T) {
		fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
		defer cleanupFS()

		c := connectTestClient(t, "alice", "alice", fsAddr)
		if _, err := c.TrashFile("", false); err == nil {
			t.Fatalf("expected empty-name trash to fail")
		}
	})

	t.Run("restore missing file in trash", func(t *testing.T) {
		fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
		defer cleanupFS()

		c := connectTestClient(t, "alice", "alice", fsAddr)
		if _, err := c.RestoreFile("missing.txt"); err == nil {
			t.Fatalf("expected restoring missing trash entry to fail")
		}
	})

	t.Run("GetRoots and Navigate no-op for empty msAddr", func(t *testing.T) {
		c := NewClient("alice", WithInsecure())
		roots, err := c.GetRoots("")
		if err != nil {
			t.Fatalf("GetRoots with empty msAddr should not fail: %v", err)
		}
		if len(roots) != 0 {
			t.Fatalf("expected empty roots for empty msAddr, got=%v", roots)
		}

		addr, err := c.NavigateToFileServer("")
		if err != nil {
			t.Fatalf("NavigateToFileServer with empty msAddr should not fail: %v", err)
		}
		if addr != "" {
			t.Fatalf("expected empty address for empty msAddr, got=%q", addr)
		}
	})
}

func TestClientSharedRootSelectionFlow(t *testing.T) {
	mdsAddr, _, cleanupMDS := startTestMetaServerGRPC(t)
	defer cleanupMDS()

	fsAddr, fs, cleanupFS := startTestFileServerGRPC(t, mdsAddr)
	defer cleanupFS()

	if err := fs.RegisterWithMetaServer(fsAddr); err != nil {
		t.Fatalf("RegisterWithMetaServer failed: %v", err)
	}

	alice := NewClient("alice", WithInsecure())
	bob := NewClient("bob", WithInsecure())

	// Ensure both users are assigned in metaserver.
	if _, err := alice.GetRoots(mdsAddr); err != nil {
		t.Fatalf("alice GetRoots failed: %v", err)
	}
	if _, err := bob.GetRoots(mdsAddr); err != nil {
		t.Fatalf("bob GetRoots failed: %v", err)
	}

	aliceMyDrive, err := alice.GetRoots(mdsAddr)
	if err != nil {
		t.Fatalf("alice GetRoots (second call) failed: %v", err)
	}
	alice.SetRootUser(aliceMyDrive[0].Owner)
	alice.SetRootPath(aliceMyDrive[0].DisplayName, aliceMyDrive[0].Path)

	aliceFS, err := alice.NavigateToFileServer(mdsAddr)
	if err != nil {
		t.Fatalf("alice NavigateToFileServer failed: %v", err)
	}
	if _, err := alice.Connect(aliceFS); err != nil {
		t.Fatalf("alice Connect failed: %v", err)
	}

	if _, err := alice.CreateDirectory("team"); err != nil {
		t.Fatalf("alice CreateDirectory(team) failed: %v", err)
	}
	if _, err := alice.ChangeDirectory("team"); err != nil {
		t.Fatalf("alice ChangeDirectory(team) failed: %v", err)
	}
	if _, err := alice.CreateFile("shared.txt"); err != nil {
		t.Fatalf("alice CreateFile(shared.txt) failed: %v", err)
	}
	if err := alice.WriteFile("shared.txt", []byte("shared-from-team")); err != nil {
		t.Fatalf("alice WriteFile(shared.txt) failed: %v", err)
	}
	if err := alice.Share("bob"); err != nil {
		t.Fatalf("alice Share(bob) failed: %v", err)
	}

	bobRoots, err := bob.GetRoots(mdsAddr)
	if err != nil {
		t.Fatalf("bob GetRoots after share failed: %v", err)
	}

	var sharedRoot SharedRoot
	found := false
	for _, r := range bobRoots {
		if r.Owner == "alice" && r.DisplayName == "team" {
			sharedRoot = r
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected shared root from alice/team in bob roots: %+v", bobRoots)
	}

	bob.SetRootUser(sharedRoot.Owner)
	bob.SetRootPath(sharedRoot.DisplayName, sharedRoot.Path)
	bobFS, err := bob.NavigateToFileServer(mdsAddr)
	if err != nil {
		t.Fatalf("bob NavigateToFileServer(shared root) failed: %v", err)
	}
	if _, err := bob.Connect(bobFS); err != nil {
		t.Fatalf("bob Connect(shared root) failed: %v", err)
	}

	data, err := bob.ReadFile("shared.txt")
	if err != nil {
		t.Fatalf("bob ReadFile(shared.txt) failed: %v", err)
	}
	if got, want := string(data), "shared-from-team"; got != want {
		t.Fatalf("shared read mismatch: got=%q want=%q", got, want)
	}
}

func TestClientShareUnshareWithRealServer(t *testing.T) {
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()

	alice := connectTestClient(t, "alice", "alice", fsAddr)
	bob := connectTestClient(t, "bob", "bob", fsAddr)

	_ = bob // ensure bob exists on server as a user root.

	if err := alice.Share("bob"); err != nil {
		t.Fatalf("Share failed: %v", err)
	}

	if err := alice.Unshare("bob"); err != nil {
		t.Fatalf("Unshare failed: %v", err)
	}
}

func TestClientGetFIDForPath(t *testing.T) {
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()

	c := connectTestClient(t, "alice", "alice", fsAddr)

	if _, err := c.CreateDirectory("docs"); err != nil {
		t.Fatalf("CreateDirectory failed: %v", err)
	}

	fid, err := c.GetFIDForPath("docs")
	if err != nil {
		t.Fatalf("GetFIDForPath valid path failed: %v", err)
	}
	if fid == nil {
		t.Fatalf("GetFIDForPath returned nil FID")
	}

	if _, err := c.GetFIDForPath("docs/missing"); err == nil {
		t.Fatalf("expected invalid GetFIDForPath to fail")
	}
}

func TestClientDownloadMissingPath(t *testing.T) {
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()

	c := connectTestClient(t, "alice", "alice", fsAddr)

	if err := c.Download("nope.txt"); err == nil {
		t.Fatalf("expected Download on missing path to fail")
	}
}

func TestClientListFilesAtNilFID(t *testing.T) {
	c := NewClient("alice", WithInsecure())
	if _, err := c.ListFilesAt(nil); err == nil {
		t.Fatalf("expected ListFilesAt(nil) to fail")
	}
}

func TestClientCanReconnectAndKeepWorking(t *testing.T) {
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()

	c := NewClient("alice", WithInsecure())
	c.SetRootUser("alice")
	c.SetRootPath("mydrive", "alice")
	if _, err := c.Connect(fsAddr); err != nil {
		t.Fatalf("first connect failed: %v", err)
	}
	if _, err := c.Connect(fsAddr); err != nil {
		t.Fatalf("second connect failed: %v", err)
	}

	if _, err := c.CreateFile("after-reconnect.txt"); err != nil {
		t.Fatalf("CreateFile after reconnect failed: %v", err)
	}
}

func TestClientContextDoesNotLeakOnSimpleRPCs(t *testing.T) {
	fsAddr, _, cleanupFS := startTestFileServerGRPC(t, "")
	defer cleanupFS()

	c := connectTestClient(t, "alice", "alice", fsAddr)

	// Smoke check repeated simple calls to ensure connection/client stays usable.
	for i := 0; i < 3; i++ {
		if _, err := c.GetFileInfo(); err != nil {
			t.Fatalf("GetFileInfo iteration %d failed: %v", i, err)
		}
		if _, err := c.ListFiles(); err != nil {
			t.Fatalf("ListFiles iteration %d failed: %v", i, err)
		}
	}

}
