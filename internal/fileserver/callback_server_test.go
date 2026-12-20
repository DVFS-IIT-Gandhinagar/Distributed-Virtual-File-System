package fileserver

import (
	"context"
	"net"
	"testing"
	"time"

	cbpb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/callback"
	pb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/fileserver"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/fileserver/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// callbackRecorder stands in for a client's callback listener and reports who was notified.
type callbackRecorder struct {
	cbpb.UnimplementedClientCallbackServer
	user     string
	notified chan<- string
}

func (r *callbackRecorder) Invalidate(context.Context, *cbpb.InvalidateRequest) (*cbpb.InvalidateResponse, error) {
	r.notified <- r.user
	return &cbpb.InvalidateResponse{Success: true}, nil
}

func startCallbackRecorder(t *testing.T, user string, notified chan<- string) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	cbpb.RegisterClientCallbackServer(srv, &callbackRecorder{user: user, notified: notified})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

func TestCreateFile_NotifiesOthersInDirButNotTheCreator(t *testing.T) {
	tests := []struct {
		name string
		ctx  context.Context
		want []string
	}{
		{"owner creates", contextWithUser(alice), []string{bob}},
		{"grantee creates in the owner's folder", contextWithUser(bob), []string{alice}},
		// Without a session the creator is unknown, so nobody may be skipped.
		{"unauthenticated", context.Background(), []string{alice, bob}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := newTestFileServer(t)
			dir, err := fs.GetUserRoot(alice, alice)
			require.NoError(t, err)
			inode, err := fs.GetInode(dir)
			require.NoError(t, err)
			inode.ACL.Shared = append(inode.ACL.Shared, bob)

			notified := make(chan string, 4)
			for _, user := range []string{alice, bob} {
				fs.UpsertClientSession(user, startCallbackRecorder(t, user, notified), dir)
			}

			resp, err := NewGRPCHandler(fs).CreateFile(tt.ctx, &pb.CreateFileRequest{
				Name:     "new.txt",
				RootUser: alice, // clients send the folder's owner, not the creator
				Fid:      dir.ToProto(),
				Type:     pb.InodeType_FILE,
			})
			require.NoError(t, err)
			require.True(t, resp.Success, resp.Error)

			var got []string
			for range tt.want {
				select {
				case user := <-notified:
					got = append(got, user)
				case <-time.After(5 * time.Second):
					t.Fatalf("notified only %v, want %v", got, tt.want)
				}
			}
			// Callbacks are sent concurrently; give an unwanted one time to arrive.
			select {
			case user := <-notified:
				got = append(got, user)
			case <-time.After(200 * time.Millisecond):
			}
			assert.ElementsMatch(t, tt.want, got)
		})
	}
}

const alice, bob = "alice@example.com", "bob@example.com"

// sharedDirWithBob returns alice's root, shared with bob, with bob viewing it.
func sharedDirWithBob(t *testing.T) (*FileServer, *GRPCHandler, *domain.FID, chan string) {
	t.Helper()
	fs := newTestFileServer(t)
	dir, err := fs.GetUserRoot(alice, alice)
	require.NoError(t, err)
	inode, err := fs.GetInode(dir)
	require.NoError(t, err)
	inode.ACL.Shared = append(inode.ACL.Shared, bob)
	notified := make(chan string, 8)
	fs.UpsertClientSession(bob, startCallbackRecorder(t, bob, notified), dir)
	return fs, NewGRPCHandler(fs), dir, notified
}

func requireNotified(t *testing.T, notified <-chan string, want string) {
	t.Helper()
	select {
	case got := <-notified:
		require.Equal(t, want, got)
	case <-time.After(3 * time.Second):
		t.Fatalf("%s was not notified", want)
	}
}

// ls and cached reads never contact the fileserver, so a quiet session still has a user behind it.
func TestNotify_ReachesIdleViewer(t *testing.T) {
	fs, _, dir, notified := sharedDirWithBob(t)
	fs.sessions[bob].lastSeenAt = time.Now().Add(-time.Hour)

	fs.NotifyNewFileInDir(dir, "new.txt", alice)
	requireNotified(t, notified, bob)
}

func TestNotify_EveryFolderChange(t *testing.T) {
	_, h, dir, notified := sharedDirWithBob(t)
	ctx := contextWithUser(alice)

	made, err := h.CreateFile(ctx, &pb.CreateFileRequest{
		Name: "sub", RootUser: alice, Fid: dir.ToProto(), Type: pb.InodeType_DIRECTORY,
	})
	require.NoError(t, err)
	require.True(t, made.Success, made.Error)

	steps := []struct {
		name string
		run  func()
	}{
		{"mkdir", func() {}},
		{"trash", func() {
			resp, err := h.TrashFile(ctx, &pb.TrashFileRequest{Fid: made.Fid, RootUser: alice})
			require.NoError(t, err)
			require.True(t, resp.Success, resp.Error)
		}},
		{"restore", func() {
			resp, err := h.RestoreFile(ctx, &pb.RestoreFileRequest{Fid: made.Fid, RootUser: alice, Username: alice})
			require.NoError(t, err)
			require.True(t, resp.Success, resp.Error)
		}},
		{"failed upload removed", func() {
			_, err := h.fileServer.CreateFile(dir, "partial.txt", alice, domain.InodeTypeFile)
			require.NoError(t, err)
			h.cleanupFailedUpload(dir, "partial.txt", alice)
		}},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			s.run()
			requireNotified(t, notified, bob)
		})
	}
}

func TestChangeDir_MovesOnlyTheCaller(t *testing.T) {
	fs, h, dir, notified := sharedDirWithBob(t)
	_, err := fs.CreateFile(dir, "sub", alice, domain.InodeTypeDirectory)
	require.NoError(t, err)
	fs.UpsertClientSession(alice, startCallbackRecorder(t, alice, notified), dir)

	resp, err := h.ChangeDir(contextWithUser(alice), &pb.ChangeDirRequest{
		Fid: dir.ToProto(), RootFid: dir.ToProto(), Path: "sub",
	})
	require.NoError(t, err)
	require.True(t, resp.Success, resp.Error)

	assert.Equal(t, domain.FIDFromProto(resp.NewFid).String(), fs.sessions[alice].currentDirFID)
	assert.Equal(t, dir.String(), fs.sessions[bob].currentDirFID, "alice's cd moved bob")
}

// A laptop that sleeps through three callbacks loses its session; cd must bring notices back.
func TestChangeDir_RestoresPrunedSession(t *testing.T) {
	fs, h, dir, notified := sharedDirWithBob(t)
	addr := fs.sessions[bob].callbackAddress
	fs.RemoveClientSession(bob)

	ctx := session.WithSession(context.Background(), &session.Session{Username: bob, CallbackAddr: addr})
	resp, err := h.ChangeDir(ctx, &pb.ChangeDirRequest{Fid: dir.ToProto(), RootFid: dir.ToProto(), Path: "."})
	require.NoError(t, err)
	require.True(t, resp.Success, resp.Error)

	fs.NotifyNewFileInDir(dir, "new.txt", alice)
	requireNotified(t, notified, bob)
}
