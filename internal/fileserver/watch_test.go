package fileserver

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	pb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/fileserver"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/fileserver/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const alice, bob = "alice@example.com", "bob@example.com"

type sessionStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *sessionStream) Context() context.Context { return s.ctx }

// watchEnv is a running fileserver with alice's root shared with bob. Its interceptors turn a
// token into a session, like the real ones do.
type watchEnv struct {
	t    *testing.T
	fs   *FileServer
	conn pb.FileServerClient
	root *domain.FID
	sub  *domain.FID
}

func newWatchEnv(t *testing.T, options ...func(*FileServer)) *watchEnv {
	t.Helper()
	fs := newTestFileServer(t)
	root, err := fs.GetUserRoot(alice, alice)
	require.NoError(t, err)
	inode, err := fs.GetInode(root)
	require.NoError(t, err)
	inode.ACL.Shared = append(inode.ACL.Shared, bob)
	sub, err := fs.CreateFile(root, "sub", alice, domain.InodeTypeDirectory)
	require.NoError(t, err)

	for _, option := range options {
		option(fs)
	}

	login := func(ctx context.Context) (context.Context, error) {
		token := metadata.ValueFromIncomingContext(ctx, "test-token")
		if len(token) == 0 {
			return ctx, nil // no authentication
		}
		sess, err := fs.SessionStore().ValidateSession(token[0], "")
		if err != nil {
			return nil, status.Error(codes.Unauthenticated, err.Error())
		}
		return session.WithSession(ctx, sess), nil
	}
	srv := grpc.NewServer(append(KeepaliveOptions(),
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			ctx, err := login(ctx)
			if err != nil {
				return nil, err
			}
			return next(ctx, req)
		}),
		grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
			ctx, err := login(ss.Context())
			if err != nil {
				return err
			}
			return next(srv, &sessionStream{ss, ctx})
		}),
	)...)
	pb.RegisterFileServerServer(srv, NewGRPCHandler(fs))
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return &watchEnv{t, fs, pb.NewFileServerClient(conn), root, sub}
}

// as returns the context of one logged-in client of user.
func (e *watchEnv) as(user, clientID string) context.Context {
	e.t.Helper()
	token := "token-" + clientID
	_, err := e.fs.SessionStore().CreateSession(token, user, clientID, "", "", time.Now().Add(time.Hour))
	require.NoError(e.t, err)
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(cancel)
	return metadata.AppendToOutgoingContext(ctx, "test-token", token)
}

type watching struct {
	t      *testing.T
	events chan *pb.WatchEvent
	err    chan error
}

func (e *watchEnv) watch(ctx context.Context, dir *domain.FID) *watching {
	e.t.Helper()
	stream, err := e.conn.WatchEvents(ctx, &pb.WatchEventsRequest{CurrentDir: dir.ToProto()})
	require.NoError(e.t, err)
	ready, err := stream.Recv()
	require.NoError(e.t, err)
	require.Equal(e.t, pb.WatchEventType_WATCH_READY, ready.Type)
	w := &watching{e.t, make(chan *pb.WatchEvent, 2*watchBuffer), make(chan error, 1)}
	go func() {
		for {
			ev, err := stream.Recv()
			if err != nil {
				w.err <- err
				return
			}
			w.events <- ev
		}
	}()
	return w
}

func (w *watching) requireEvent(want pb.WatchEventType) {
	w.t.Helper()
	select {
	case ev := <-w.events:
		require.Equal(w.t, want, ev.Type)
	case <-time.After(3 * time.Second):
		w.t.Fatalf("no %v event", want)
	}
}

func (w *watching) requireSilence() {
	w.t.Helper()
	select {
	case ev := <-w.events:
		w.t.Fatalf("unexpected event %v", ev)
	case <-time.After(200 * time.Millisecond):
	}
}

func (w *watching) requireEnd(want codes.Code) {
	w.t.Helper()
	select {
	case err := <-w.err:
		require.Equal(w.t, want, status.Code(err), err)
	case <-time.After(3 * time.Second):
		w.t.Fatal("stream is still open")
	}
}

func (e *watchEnv) create(ctx context.Context, name string, typ pb.InodeType) *pb.FID {
	e.t.Helper()
	resp, err := e.conn.CreateFile(ctx, &pb.CreateFileRequest{Name: name, RootUser: alice, Fid: e.root.ToProto(), Type: typ})
	require.NoError(e.t, err)
	require.True(e.t, resp.Success, resp.Error)
	return resp.Fid
}

func (e *watchEnv) upload(ctx context.Context, name string) {
	e.t.Helper()
	e.create(ctx, name, pb.InodeType_FILE)
	stream, err := e.conn.UploadFile(ctx)
	require.NoError(e.t, err)
	require.NoError(e.t, stream.Send(&pb.UploadFileRequest{Name: name, ParentFid: e.root.ToProto(), Chunk: []byte("data")}))
	resp, err := stream.CloseAndRecv()
	require.NoError(e.t, err)
	require.True(e.t, resp.Success, resp.Error)
}

func TestWatch_EveryFolderChange(t *testing.T) {
	e := newWatchEnv(t)
	ctx := e.as(alice, "alice-1")
	w := e.watch(e.as(bob, "bob-1"), e.root)

	e.upload(ctx, "up.txt")
	w.requireEvent(pb.WatchEventType_WATCH_ENTRY_ADDED)
	w.requireEvent(pb.WatchEventType_WATCH_FILE_UPDATED)

	dir := e.create(ctx, "made", pb.InodeType_DIRECTORY)
	w.requireEvent(pb.WatchEventType_WATCH_ENTRY_ADDED)

	trash, err := e.conn.TrashFile(ctx, &pb.TrashFileRequest{Fid: dir, RootUser: alice})
	require.NoError(t, err)
	require.True(t, trash.Success, trash.Error)
	w.requireEvent(pb.WatchEventType_WATCH_ENTRY_REMOVED)

	restore, err := e.conn.RestoreFile(ctx, &pb.RestoreFileRequest{Fid: dir, RootUser: alice, Username: alice})
	require.NoError(t, err)
	require.True(t, restore.Success, restore.Error)
	w.requireEvent(pb.WatchEventType_WATCH_ENTRY_ADDED)

	del, err := e.conn.DeleteFile(ctx, &pb.DeleteFileRequest{Fid: dir, RootUser: alice})
	require.NoError(t, err)
	require.True(t, del.Success, del.Error)
	w.requireEvent(pb.WatchEventType_WATCH_ENTRY_REMOVED)

	_, err = e.fs.CreateFile(e.root, "partial.txt", alice, domain.InodeTypeFile)
	require.NoError(t, err)
	NewGRPCHandler(e.fs).cleanupFailedUpload(e.root, "partial.txt", alice, "alice-1")
	w.requireEvent(pb.WatchEventType_WATCH_ENTRY_REMOVED)
}

// The client that made a change already knows, but the same user's other client does not.
func TestWatch_SkipsOnlyTheOriginatingClient(t *testing.T) {
	for _, auth := range []bool{true, false} {
		t.Run(fmt.Sprintf("authenticated=%v", auth), func(t *testing.T) {
			e := newWatchEnv(t)
			as := e.as
			if !auth {
				as = func(_, id string) context.Context {
					ctx, cancel := context.WithCancel(context.Background())
					t.Cleanup(cancel)
					return metadata.AppendToOutgoingContext(ctx, domain.ClientIDHeader, id)
				}
			}
			laptop, phone := as(bob, "bob-laptop"), as(bob, "bob-phone")
			onLaptop, onPhone := e.watch(laptop, e.root), e.watch(phone, e.root)
			e.upload(laptop, "up.txt")
			onPhone.requireEvent(pb.WatchEventType_WATCH_ENTRY_ADDED)
			onPhone.requireEvent(pb.WatchEventType_WATCH_FILE_UPDATED)
			onLaptop.requireSilence()
		})
	}
}

func TestWatch_ChangeDirMovesOnlyTheCaller(t *testing.T) {
	e := newWatchEnv(t)
	laptop := e.as(bob, "bob-laptop")
	onLaptop, onPhone := e.watch(laptop, e.root), e.watch(e.as(bob, "bob-phone"), e.root)
	cd := func(resolveOnly bool) {
		resp, err := e.conn.ChangeDir(laptop, &pb.ChangeDirRequest{
			Fid: e.root.ToProto(), RootFid: e.root.ToProto(), Path: "sub", ResolveOnly: resolveOnly,
		})
		require.NoError(t, err)
		require.True(t, resp.Success, resp.Error)
	}

	cd(true)
	e.fs.notifyEntryAdded(e.root, "")
	onLaptop.requireEvent(pb.WatchEventType_WATCH_ENTRY_ADDED)
	onPhone.requireEvent(pb.WatchEventType_WATCH_ENTRY_ADDED)

	cd(false)
	e.fs.notifyEntryAdded(e.root, "")
	onPhone.requireEvent(pb.WatchEventType_WATCH_ENTRY_ADDED)
	onLaptop.requireSilence()
	e.fs.notifyEntryRemoved(e.sub, "")
	onLaptop.requireEvent(pb.WatchEventType_WATCH_ENTRY_REMOVED)
}

func TestWatch_RequiresAccess(t *testing.T) {
	e := newWatchEnv(t)
	refused := func(ctx context.Context, want codes.Code) {
		t.Helper()
		stream, err := e.conn.WatchEvents(ctx, &pb.WatchEventsRequest{CurrentDir: e.root.ToProto()})
		require.NoError(t, err)
		_, err = stream.Recv()
		require.Equal(t, want, status.Code(err), err)
	}
	refused(e.as("eve@example.com", "eve-1"), codes.PermissionDenied)
	refused(context.Background(), codes.InvalidArgument) // no client ID

	// Without authentication the ID is only a claim, but it still cannot take over a stream.
	e.watch(e.as(bob, "bob-1"), e.root)
	refused(metadata.AppendToOutgoingContext(context.Background(), domain.ClientIDHeader, "bob-1"), codes.PermissionDenied)
}

func TestWatch_EndsWhenAccessIsRevoked(t *testing.T) {
	e := newWatchEnv(t)
	w := e.watch(e.as(bob, "bob-1"), e.root)
	e.fs.mu.Lock()
	e.fs.inodes[e.root.String()].ACL.Shared = nil
	e.fs.mu.Unlock()
	e.fs.notifyEntryAdded(e.root, "")
	w.requireEnd(codes.PermissionDenied)
	assert.Empty(t, w.events)
}

func TestWatch_KeepsLoginAliveUntilItEnds(t *testing.T) {
	e := newWatchEnv(t, func(fs *FileServer) { fs.watchCheck = 20 * time.Millisecond })
	ctx := e.as(bob, "bob-1")
	w := e.watch(ctx, e.root)

	sess, ok := e.fs.SessionStore().GetSessionByClientID("bob-1")
	require.True(t, ok)
	before := sess.CreatedAt
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, e.fs.SessionStore().RevokeByClientID("bob-1"))
	w.requireEnd(codes.Unauthenticated)
	assert.True(t, sess.LastSeenAt.After(before), "an open stream did not keep the login alive")
}

func TestWatch_ReconnectReplacesTheOldStream(t *testing.T) {
	e := newWatchEnv(t)
	ctx := e.as(bob, "bob-1")
	first := e.watch(ctx, e.root)
	second := e.watch(ctx, e.root)
	first.requireEnd(codes.Aborted)
	assert.Equal(t, 1, e.fs.CollectMetrics().ActiveConnections)
	e.fs.notifyEntryAdded(e.root, "")
	second.requireEvent(pb.WatchEventType_WATCH_ENTRY_ADDED)
}

func TestWatch_SlowClientIsDisconnected(t *testing.T) {
	fs := newTestFileServer(t)
	dir := &domain.FID{FileServerID: "fs", InodeID: 1, GenerationNumber: 1}
	w, err := fs.addWatcher("slow", bob, dir)
	require.NoError(t, err)
	for range watchBuffer {
		fs.notifyEntryAdded(dir, "")
	}
	select {
	case <-w.closed:
		t.Fatal("closed before the buffer was full")
	default:
	}
	fs.notifyEntryAdded(dir, "")
	<-w.closed
}

func TestWatch_Metrics(t *testing.T) {
	e := newWatchEnv(t)
	ctx, cancel := context.WithCancel(e.as(bob, "bob-laptop"))
	e.watch(ctx, e.root)
	e.watch(e.as(bob, "bob-phone"), e.root)
	m := e.fs.CollectMetrics()
	assert.Equal(t, 2, m.ActiveConnections)
	assert.Equal(t, []string{bob}, m.ActiveUsers)

	cancel()
	require.Eventually(t, func() bool { return e.fs.CollectMetrics().ActiveConnections == 1 }, 3*time.Second, 10*time.Millisecond)
}
