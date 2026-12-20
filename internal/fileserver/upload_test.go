package fileserver

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	pb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/fileserver"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// upload does what the client does: CreateFile, then one UploadFile stream of chunks.
// A non-nil dropErr breaks the stream after the last chunk instead of ending it.
func upload(t *testing.T, h *GRPCHandler, dir *domain.FID, name string, dropErr error, chunks ...[]byte) (*pb.UploadFileResponse, error) {
	t.Helper()
	created, err := h.CreateFile(context.Background(), &pb.CreateFileRequest{
		Name: name, RootUser: alice, Fid: dir.ToProto(), Type: pb.InodeType_FILE,
	})
	require.NoError(t, err)
	require.True(t, created.Success, created.Error)

	stream := &mockUploadServer{endErr: dropErr}
	offset := uint64(0)
	for _, c := range chunks {
		stream.requests = append(stream.requests, &pb.UploadFileRequest{
			ParentFid: dir.ToProto(), Name: name, User: alice, Offset: offset, Chunk: c,
		})
		offset += uint64(len(c))
	}
	err = h.UploadFile(stream)
	return stream.response, err
}

func newUploadTest(t *testing.T) (*FileServer, *GRPCHandler, *domain.FID) {
	t.Helper()
	fs := newTestFileServer(t)
	dir, err := fs.GetUserRoot(alice, alice)
	require.NoError(t, err)
	return fs, NewGRPCHandler(fs), dir
}

func child(t *testing.T, fs *FileServer, dir *domain.FID, name string) *domain.Inode {
	t.Helper()
	parent, err := fs.GetInode(dir)
	require.NoError(t, err)
	inode, err := fs.GetChildInodeByName(parent, name)
	require.NoError(t, err, "%s is gone from the folder", name)
	return inode
}

func requireStored(t *testing.T, fs *FileServer, dir *domain.FID, name string, want []byte) {
	t.Helper()
	onDisk, err := os.ReadFile(child(t, fs, dir, name).OSPath)
	require.NoError(t, err)
	require.Equal(t, string(want), string(onDisk))
	root, err := fs.GetInode(dir)
	require.NoError(t, err)
	assert.Equal(t, uint64(len(want)), root.Size, "folder size used for the quota")
}

func TestUploadFile_ShorterVersionReplacesLonger(t *testing.T) {
	fs, h, dir := newUploadTest(t)
	for _, content := range []string{"long first version", "short"} {
		resp, err := upload(t, h, dir, "note.txt", nil, []byte(content))
		require.NoError(t, err)
		require.True(t, resp.Success, resp.Error)
	}
	requireStored(t, fs, dir, "note.txt", []byte("short"))
}

func TestUploadFile_FailedReplaceKeepsOriginal(t *testing.T) {
	original := []byte("the only copy")
	drop := errors.New("connection dropped")
	tests := []struct {
		name    string
		quota   uint64
		dropErr error
		chunks  [][]byte
	}{
		{"connection drops", 1 << 20, drop, [][]byte{[]byte("new ")}},
		{"quota runs out", 64, nil, [][]byte{[]byte("new "), bytes.Repeat([]byte("x"), 100)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs, h, dir := newUploadTest(t)
			require.NoError(t, fs.SetUserQuota(alice, tt.quota))
			_, err := upload(t, h, dir, "thesis.txt", nil, original)
			require.NoError(t, err)
			before := child(t, fs, dir, "thesis.txt").FID.String()

			resp, err := upload(t, h, dir, "thesis.txt", tt.dropErr, tt.chunks...)
			if tt.dropErr != nil {
				require.ErrorIs(t, err, tt.dropErr)
			} else {
				require.NoError(t, err)
				require.False(t, resp.Success)
			}
			requireStored(t, fs, dir, "thesis.txt", original)
			assert.Equal(t, before, child(t, fs, dir, "thesis.txt").FID.String())
		})
	}
}

func TestUploadFile_StreamWithoutMessagesIsRefused(t *testing.T) {
	_, h, _ := newUploadTest(t)
	stream := &mockUploadServer{}
	require.NotPanics(t, func() { _ = h.UploadFile(stream) })
	require.NotNil(t, stream.response)
	assert.False(t, stream.response.Success)
	assert.NotEmpty(t, stream.response.Error)
}

func TestUploadFile_FailedNewUploadLeavesNothing(t *testing.T) {
	fs, h, dir := newUploadTest(t)
	root, err := fs.GetInode(dir)
	require.NoError(t, err)
	root.ACL.Shared = append(root.ACL.Shared, bob)

	// Bob does not own the folder, and only owners may delete.
	ctx := contextWithUser(bob)
	created, err := h.CreateFile(ctx, &pb.CreateFileRequest{
		Name: "new.txt", RootUser: alice, Fid: dir.ToProto(), Type: pb.InodeType_FILE,
	})
	require.NoError(t, err)
	require.True(t, created.Success, created.Error)
	drop := errors.New("connection dropped")
	require.ErrorIs(t, h.UploadFile(&mockUploadServer{ctx: ctx, endErr: drop, requests: []*pb.UploadFileRequest{
		{ParentFid: dir.ToProto(), Name: "new.txt", User: bob, Chunk: []byte("part")},
	}}), drop)

	_, err = fs.GetChildInodeByName(root, "new.txt")
	assert.Error(t, err)
	assert.NoFileExists(t, filepath.Join(root.OSPath, "new.txt"))
	assert.Zero(t, root.Size)
	staged, err := os.ReadDir(filepath.Join(fs.rootDir, stagingDirName))
	require.NoError(t, err)
	assert.Empty(t, staged)
}

func TestUploadFile_FailedUploadKeepsExistingEmptyFile(t *testing.T) {
	fs, h, dir := newUploadTest(t)
	_, err := fs.CreateFile(dir, "empty.txt", alice, domain.InodeTypeFile)
	require.NoError(t, err)

	_, err = upload(t, h, dir, "empty.txt", errors.New("connection dropped"), []byte("part"))
	require.Error(t, err)
	requireStored(t, fs, dir, "empty.txt", nil)
}

// A dead upload can end long after the user deleted its empty file and started again.
func TestUploadFile_DeadUploadKeepsTheRetrysFile(t *testing.T) {
	fs, h, dir := newUploadTest(t)
	_, err := fs.CreateFile(dir, "photo.jpg", alice, domain.InodeTypeFile)
	require.NoError(t, err)

	var retry *domain.FID
	dead := &mockUploadServer{endErr: errors.New("connection dropped"), requests: []*pb.UploadFileRequest{
		{ParentFid: dir.ToProto(), Name: "photo.jpg", User: alice, Chunk: []byte("part")},
	}}
	dead.onRecv = func(idx int) {
		if idx == 1 {
			require.NoError(t, fs.DeleteFile(child(t, fs, dir, "photo.jpg").FID, alice, false))
			retry, err = fs.CreateFile(dir, "photo.jpg", alice, domain.InodeTypeFile)
			require.NoError(t, err)
		}
	}
	require.Error(t, h.UploadFile(dead))

	assert.Equal(t, retry.String(), child(t, fs, dir, "photo.jpg").FID.String())
}

func TestUploadFile_DuringDownloadOfTheSameFile(t *testing.T) {
	fs, h, dir := newUploadTest(t)
	old := bytes.Repeat([]byte("old "), chunkSize/4+1) // two chunks, so the swap happens between them
	_, err := upload(t, h, dir, "v.bin", nil, old)
	require.NoError(t, err)

	var got []byte
	download := &mockDownloadServer{onChunk: func(res *pb.DownloadFileResponse) {
		if len(got) == 0 {
			resp, err := upload(t, h, dir, "v.bin", nil, []byte("new"))
			require.NoError(t, err)
			require.True(t, resp.Success, resp.Error)
		}
		got = append(got, res.Chunk...)
	}}
	require.NoError(t, h.DownloadFile(&pb.DownloadFileRequest{ParentFid: dir.ToProto(), Name: "v.bin"}, download))

	assert.True(t, bytes.Equal(old, got), "the download must not mix two versions")
	requireStored(t, fs, dir, "v.bin", []byte("new"))
}

func TestUploadFile_TargetTrashedMeanwhile(t *testing.T) {
	for _, what := range []string{"file", "folder"} {
		t.Run(what, func(t *testing.T) {
			fs, h, root := newUploadTest(t)
			dir, err := fs.CreateFile(root, "docs", alice, domain.InodeTypeDirectory)
			require.NoError(t, err)
			_, err = upload(t, h, dir, "a.txt", nil, []byte("original"))
			require.NoError(t, err)
			inode := child(t, fs, dir, "a.txt")
			trash := map[string]*domain.FID{"file": inode.FID, "folder": dir}[what]

			stream := &mockUploadServer{requests: []*pb.UploadFileRequest{
				{ParentFid: dir.ToProto(), Name: "a.txt", User: alice, Chunk: []byte("replacement")},
			}}
			stream.onRecv = func(idx int) {
				if idx == 1 {
					_, err := fs.TrashFile(trash, alice, true)
					require.NoError(t, err)
				}
			}
			require.NoError(t, h.UploadFile(stream))
			assert.False(t, stream.response.Success)
			trashed, err := os.ReadFile(inode.OSPath)
			require.NoError(t, err)
			assert.Equal(t, "original", string(trashed))
		})
	}
}

// Only the first message's folder is authorized, so later messages must not redirect the upload.
func TestUploadFile_LaterMessagesCannotChangeTheFolder(t *testing.T) {
	fs, h, dir := newUploadTest(t)
	victimDir, err := fs.GetUserRoot(bob, bob)
	require.NoError(t, err)
	for _, d := range []*domain.FID{dir, victimDir} {
		_, err := fs.CreateFile(d, "a.txt", alice, domain.InodeTypeFile)
		require.NoError(t, err)
	}
	require.NoError(t, h.UploadFile(&mockUploadServer{ctx: contextWithUser(alice), requests: []*pb.UploadFileRequest{
		{ParentFid: dir.ToProto(), Name: "a.txt", Chunk: []byte("one ")},
		{ParentFid: victimDir.ToProto(), Name: "a.txt", Offset: 4, Chunk: []byte("two")},
	}}))
	requireStored(t, fs, dir, "a.txt", []byte("one two"))
	requireStored(t, fs, victimDir, "a.txt", nil)
}

func TestNewFileServer_DropsUploadsCutOffByACrash(t *testing.T) {
	fs, h, dir := newUploadTest(t)
	_, err := upload(t, h, dir, "a.txt", nil, []byte("original"))
	require.NoError(t, err)
	up, err := fs.beginUpload(dir, "a.txt")
	require.NoError(t, err)
	require.NoError(t, up.write(0, []byte("half of the new ver")))
	require.NoError(t, up.file.Close()) // what the OS does for a dead process

	restarted, err := NewFileServer("fs-test", fs.rootDir, "")
	require.NoError(t, err)
	assert.NoFileExists(t, up.file.Name())
	assert.Equal(t, len(fs.inodes), len(restarted.inodes))
	requireStored(t, restarted, dir, "a.txt", []byte("original"))
}

func TestCreateFile_ReplacingIsChargedForGrowthOnly(t *testing.T) {
	tests := []struct {
		name  string
		quota uint64
		file  string
		size  int
		want  bool
	}{
		{"same size", 100, "old.bin", 60, true},
		{"smaller", 100, "old.bin", 10, true},
		{"grows to exactly the quota", 100, "old.bin", 100, true},
		{"grows past the quota", 100, "old.bin", 101, false},
		{"new file beside it", 100, "new.bin", 41, false},
		// An admin can set a quota below what is already stored. Then nothing changes until space is freed.
		{"over quota, smaller", 50, "old.bin", 55, false},
		{"over quota, small enough to fit", 50, "old.bin", 10, false},
		{"over quota, larger", 50, "old.bin", 61, false},
		{"over quota, new file", 50, "new.bin", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs, h, dir := newUploadTest(t)
			original := bytes.Repeat([]byte("o"), 60)
			_, err := upload(t, h, dir, "old.bin", nil, original)
			require.NoError(t, err)
			require.NoError(t, fs.SetUserQuota(alice, tt.quota))

			resp, err := h.CreateFile(context.Background(), &pb.CreateFileRequest{
				Name: tt.file, RootUser: alice, Fid: dir.ToProto(), Type: pb.InodeType_FILE, Size: uint64(tt.size),
			})
			require.NoError(t, err)
			require.Equal(t, tt.want, resp.Success, resp.Error)
			if !tt.want {
				assert.Contains(t, resp.Error, "storage quota exceeded")
				requireStored(t, fs, dir, "old.bin", original)
				return
			}
			content := bytes.Repeat([]byte("n"), tt.size)
			up, err := upload(t, h, dir, tt.file, nil, content)
			require.NoError(t, err)
			require.True(t, up.Success, up.Error)
			requireStored(t, fs, dir, tt.file, content)
		})
	}
}

// The quota error tells how much room is left, so it must not be shown to people without access.
func TestCreateFile_ChecksAccessBeforeQuota(t *testing.T) {
	fs, h, dir := newUploadTest(t)
	require.NoError(t, fs.SetUserQuota(alice, 10))
	resp, err := h.CreateFile(contextWithUser(bob), &pb.CreateFileRequest{
		Name: "x", RootUser: alice, Fid: dir.ToProto(), Type: pb.InodeType_FILE, Size: 11,
	})
	require.NoError(t, err)
	require.False(t, resp.Success)
	assert.Contains(t, resp.Error, "permission denied")
}

func TestOverQuota_ChangesWaitUntilSpaceIsFreed(t *testing.T) {
	fs, h, dir := newUploadTest(t)
	for _, name := range []string{"keep.bin", "spare.bin"} {
		_, err := upload(t, h, dir, name, nil, bytes.Repeat([]byte("o"), 40))
		require.NoError(t, err)
	}
	folder, err := fs.CreateFile(dir, "folder", alice, domain.InodeTypeDirectory)
	require.NoError(t, err)

	replace := func() *pb.UploadFileResponse {
		stream := &mockUploadServer{requests: []*pb.UploadFileRequest{
			{ParentFid: dir.ToProto(), Name: "keep.bin", User: alice, Chunk: []byte("new")},
		}}
		require.NoError(t, h.UploadFile(stream))
		return stream.response
	}
	mergeFolder := func() *pb.CreateFileResponse {
		resp, err := h.CreateFile(context.Background(), &pb.CreateFileRequest{
			Name: "folder", RootUser: alice, Fid: dir.ToProto(), Type: pb.InodeType_DIRECTORY,
		})
		require.NoError(t, err)
		return resp
	}

	require.NoError(t, fs.SetUserQuota(alice, 50)) // 80 bytes are stored
	// Not only CreateFile: the quota can be lowered while an upload is running.
	assert.Contains(t, replace().Error, "clear_trash")
	assert.Contains(t, mergeFolder().Error, "clear_trash")
	assert.ErrorContains(t, fs.WriteFile(dir, "keep.bin", 0, []byte("new")), "clear_trash")
	_, err = fs.ReadFile(dir, "keep.bin", 0, 0)
	require.NoError(t, err, "reading must keep working")

	spare := child(t, fs, dir, "spare.bin")
	_, err = fs.TrashFile(spare.FID, alice, false)
	require.NoError(t, err)
	assert.False(t, replace().Success, "the trash still counts")
	require.NoError(t, fs.DeleteFile(spare.FID, alice, false))

	assert.True(t, replace().Success)
	resp := mergeFolder()
	assert.True(t, resp.Success, resp.Error)
	assert.Equal(t, folder.String(), domain.FIDFromProto(resp.Fid).String())
	requireStored(t, fs, dir, "keep.bin", []byte("new"))
}

// The server keeps a folder's permissions in a file inside that folder.
func TestCreateFile_CannotTouchAFoldersPermissions(t *testing.T) {
	// Windows ignores case and trailing dots and spaces, so there .ACL and ".acl." are .acl too.
	for _, name := range []string{aclFileName, aclFileName + ".tmp", ".ACL", ".Acl.TMP", ".acl.", ".acl "} {
		t.Run(name, func(t *testing.T) {
			fs, h, root := newUploadTest(t)
			docs, err := fs.CreateFile(root, "docs", alice, domain.InodeTypeDirectory)
			require.NoError(t, err)
			require.NoError(t, fs.Share(alice, bob, docs))

			asBob := contextWithUser(bob)
			created, err := h.CreateFile(asBob, &pb.CreateFileRequest{
				Name: name, RootUser: alice, Fid: docs.ToProto(), Type: pb.InodeType_FILE,
			})
			require.NoError(t, err)
			assert.False(t, created.Success, "the name must be refused")
			require.NoError(t, h.UploadFile(&mockUploadServer{ctx: asBob, requests: []*pb.UploadFileRequest{{
				ParentFid: docs.ToProto(), Name: name, Chunk: []byte(`{"owner":"` + bob + `","shared":[]}`),
			}}}))

			restarted, err := NewFileServer("fs-test", fs.rootDir, "")
			require.NoError(t, err)
			_, _, err = restarted.Authorize(contextWithUser(alice), docs, PermDelete)
			assert.NoError(t, err, "alice still owns her folder")
			_, _, err = restarted.Authorize(asBob, docs, PermDelete)
			assert.Error(t, err, "bob must not own it")
			_, _, err = restarted.Authorize(asBob, docs, PermRead)
			assert.NoError(t, err, "bob still has the folder that was shared with him")
		})
	}
}

// Merging a folder into a file of the same name, or uploading a file over a folder, must fail.
func TestCreateFile_NameTakenByTheOtherType(t *testing.T) {
	for _, existing := range []domain.InodeType{domain.InodeTypeFile, domain.InodeTypeDirectory} {
		t.Run(existing.String(), func(t *testing.T) {
			fs, _, dir := newUploadTest(t)
			_, err := fs.CreateFile(dir, "report", alice, existing)
			require.NoError(t, err)
			other := map[domain.InodeType]domain.InodeType{
				domain.InodeTypeFile:      domain.InodeTypeDirectory,
				domain.InodeTypeDirectory: domain.InodeTypeFile,
			}[existing]

			_, err = fs.CreateFile(dir, "report", alice, other)
			assert.Error(t, err)
			assert.Equal(t, existing, child(t, fs, dir, "report").Type)
		})
	}
}

// Someone the folder is shared with creates as themselves, so the owner's trash must still count.
func TestCreateFile_SharedUserCannotAddToTrashedFolder(t *testing.T) {
	fs, _, root := newUploadTest(t)
	_, err := fs.GetUserRoot(bob, bob)
	require.NoError(t, err)
	docs, err := fs.CreateFile(root, "docs", alice, domain.InodeTypeDirectory)
	require.NoError(t, err)
	_, err = fs.TrashFile(docs, alice, true)
	require.NoError(t, err)

	_, err = fs.CreateFile(docs, "new.txt", bob, domain.InodeTypeFile)
	assert.Error(t, err)
}
