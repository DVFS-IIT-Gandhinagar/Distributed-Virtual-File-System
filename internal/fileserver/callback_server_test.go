package fileserver

import (
	"context"
	"net"
	"testing"
	"time"

	cbpb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/callback"
	pb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/fileserver"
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
	const alice, bob = "alice@example.com", "bob@example.com"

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
