package fileserver

import (
	"context"
	"log"
	"sync"
	"time"

	pb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/fileserver"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/fileserver/session"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// watchBuffer is how many unsent notices a client may have before it is disconnected.
// It reloads its directory when it reconnects, so nothing is lost.
const watchBuffer = 256

// defaultWatchCheck is how often an open stream confirms that its login and access still hold.
const defaultWatchCheck = time.Minute

// watcher is one running client with its change stream open.
type watcher struct {
	username string
	dir      *domain.FID // directory the client is in; guarded by FileServer.mu
	events   chan *pb.WatchEvent
	closed   chan struct{}
	once     sync.Once
}

func (w *watcher) close() { w.once.Do(func() { close(w.closed) }) }

// KeepaliveOptions makes the server ping quiet connections, which keeps NAT mappings open and
// removes clients that vanished. It also permits the matching pings from clients.
func KeepaliveOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 20 * time.Second, Timeout: 15 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
	}
}

// clientIDFromContext returns the calling client's ID, or "" if unknown. With authentication
// the ID comes from the session, so a client cannot act as another one.
func clientIDFromContext(ctx context.Context) string {
	if sess, ok := session.FromContext(ctx); ok {
		return sess.ClientID
	}
	if ids := metadata.ValueFromIncomingContext(ctx, domain.ClientIDHeader); len(ids) > 0 {
		return ids[0]
	}
	return ""
}

func (fs *FileServer) addWatcher(clientID, username string, dir *domain.FID) (*watcher, error) {
	w := &watcher{
		username: username,
		dir:      dir,
		events:   make(chan *pb.WatchEvent, watchBuffer),
		closed:   make(chan struct{}),
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	// A client can reconnect before the server notices that its old stream died.
	if old, ok := fs.watchers[clientID]; ok {
		if old.username != username {
			return nil, status.Error(codes.PermissionDenied, "client ID belongs to another user")
		}
		old.close()
	}
	fs.watchers[clientID] = w
	return w, nil
}

func (fs *FileServer) removeWatcher(clientID string, w *watcher) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.watchers[clientID] == w {
		delete(fs.watchers, clientID)
	}
}

// closeWatcher ends the stream of a client that signed off.
func (fs *FileServer) closeWatcher(clientID, username string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if w, ok := fs.watchers[clientID]; ok && w.username == username {
		w.close()
		delete(fs.watchers, clientID)
	}
}

func (fs *FileServer) moveWatcher(clientID string, dir *domain.FID) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if w, ok := fs.watchers[clientID]; ok {
		w.dir = dir
	}
}

// notify queues an event for every client in dir except the one that made the change.
func (fs *FileServer) notify(dir *domain.FID, originClientID string, ev *pb.WatchEvent) {
	if dir == nil {
		return
	}
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	for id, w := range fs.watchers {
		if (id == originClientID && id != "") || w.dir.String() != dir.String() {
			continue
		}
		select {
		case w.events <- ev:
		default:
			log.Printf("Watch: client %s is too slow, closing its stream", id)
			w.close()
		}
	}
}

func (fs *FileServer) notifyEntryAdded(dir *domain.FID, originClientID string) {
	if dir != nil {
		fs.notify(dir, originClientID, &pb.WatchEvent{Type: pb.WatchEventType_WATCH_ENTRY_ADDED, Fid: dir.ToProto()})
	}
}

func (fs *FileServer) notifyEntryRemoved(dir *domain.FID, originClientID string) {
	if dir != nil {
		fs.notify(dir, originClientID, &pb.WatchEvent{Type: pb.WatchEventType_WATCH_ENTRY_REMOVED, Fid: dir.ToProto()})
	}
}

func (fs *FileServer) notifyFileUpdated(dir *domain.FID, name, originClientID string) {
	if dir == nil {
		return
	}
	fs.mu.RLock()
	var file *domain.Inode
	parent, err := fs.GetInode(dir)
	if err == nil {
		file, err = fs.GetChildInodeByName(parent, name)
	}
	fs.mu.RUnlock()
	if err != nil {
		log.Printf("Watch: cannot announce update of %s: %v", name, err)
		return
	}
	fs.notify(dir, originClientID, &pb.WatchEvent{Type: pb.WatchEventType_WATCH_FILE_UPDATED, Fid: file.FID.ToProto()})
}

// parentFID returns the directory that holds fid, or nil if unknown.
func (fs *FileServer) parentFID(fid *domain.FID) *domain.FID {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	inode, err := fs.GetInode(fid)
	if err != nil || inode.Parent == nil {
		return nil
	}
	return inode.Parent.FID
}

// WatchEvents pushes change notices to a client over a stream that the client opened.
func (h *GRPCHandler) WatchEvents(req *pb.WatchEventsRequest, stream pb.FileServer_WatchEventsServer) error {
	ctx := stream.Context()
	clientID := clientIDFromContext(ctx)
	if clientID == "" || req.CurrentDir == nil {
		return status.Error(codes.InvalidArgument, "client ID and current directory are required")
	}
	username := req.Username
	if caller, ok := session.UsernameFromContext(ctx); ok {
		username = caller
	}
	dir := domain.FIDFromProto(req.CurrentDir)
	if _, _, err := h.fileServer.Authorize(ctx, dir, PermRead); err != nil {
		return err
	}

	w, err := h.fileServer.addWatcher(clientID, username, dir)
	if err != nil {
		return err
	}
	defer h.fileServer.removeWatcher(clientID, w)
	if err := stream.Send(&pb.WatchEvent{Type: pb.WatchEventType_WATCH_READY}); err != nil {
		return err
	}

	ticker := time.NewTicker(h.fileServer.watchCheck)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-w.closed:
			return status.Error(codes.Aborted, "stream closed by the server, reconnect")
		case ev := <-w.events:
			// Access can be revoked while the stream is open.
			if err := h.authorizeWatcher(ctx, w); err != nil {
				return err
			}
			if err := stream.Send(ev); err != nil {
				return err
			}
		case <-ticker.C:
			// An open shell counts as activity, so the login does not time out under it.
			if _, ok := session.FromContext(ctx); ok && !h.fileServer.SessionStore().KeepAlive(clientID) {
				return status.Error(codes.Unauthenticated, "session has expired")
			}
			if err := h.authorizeWatcher(ctx, w); err != nil {
				return err
			}
		}
	}
}

func (h *GRPCHandler) authorizeWatcher(ctx context.Context, w *watcher) error {
	h.fileServer.mu.RLock()
	dir := w.dir
	h.fileServer.mu.RUnlock()
	_, _, err := h.fileServer.Authorize(ctx, dir, PermRead)
	return err
}
