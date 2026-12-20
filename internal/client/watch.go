package client

import (
	"context"
	"time"

	pb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/fileserver"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The client keeps one WatchEvents stream open to its fileserver, which reports changes in the
// current directory. While it is open the cache can be trusted. While it is down, every command
// asks the fileserver instead, and the stream is reopened in the background.

const (
	watchOpenTimeout = 10 * time.Second
	watchMinBackoff  = time.Second
	watchMaxBackoff  = 10 * time.Second
)

// A connection that died silently (sleep, network change) is closed once a ping goes unanswered,
// so a stale cache is trusted for at most 35 seconds.
var (
	pingInterval = 20 * time.Second
	pingTimeout  = 15 * time.Second
)

type watch struct {
	cancel context.CancelFunc
	done   chan struct{}
	retry  chan struct{} // skips the rest of a backoff
}

// startWatch opens the stream and waits for the first attempt to finish. A failure is not
// fatal, since the client works without the stream.
func (c *Client) startWatch() {
	ctx, cancel := context.WithCancel(context.Background())
	w := &watch{cancel: cancel, done: make(chan struct{}), retry: make(chan struct{}, 1)}
	c.watch = w
	tried := make(chan struct{})
	go c.runWatch(ctx, w, c.serverConn, tried)
	<-tried
}

func (c *Client) stopWatch() {
	if c.watch == nil {
		return
	}
	c.watch.cancel()
	<-c.watch.done
	c.watch = nil
}

// retryWatch reopens the stream now if it is down.
func (c *Client) retryWatch() {
	if c.watch == nil {
		return
	}
	select {
	case c.watch.retry <- struct{}{}:
	default:
	}
}

func (c *Client) runWatch(ctx context.Context, w *watch, conn pb.FileServerClient, tried chan struct{}) {
	defer close(w.done)
	backoff, failures := watchMinBackoff, 0
	for first := true; ; first = false {
		stream, err := c.openWatch(ctx, conn)
		if err == nil {
			c.setLive(true)
			if failures > 1 {
				c.Notify("\n[NOTIFY] Live updates are back.\n")
			}
			backoff, failures = watchMinBackoff, 0
		}
		if first {
			close(tried)
		}
		if err == nil {
			err = c.receiveEvents(stream)
			c.setLive(false)
		}
		if ctx.Err() != nil {
			return
		}

		failures++
		if failures == 2 {
			c.Notify("\n[NOTIFY] Live updates are paused (%s). Until they return, ls and read ask the server every time.\n", status.Code(err))
		}
		// The server restarted, the login expired, or this computer changed networks.
		if code := status.Code(err); code == codes.Unauthenticated || code == codes.PermissionDenied {
			rctx, cancel := context.WithTimeout(ctx, watchOpenTimeout)
			_, _ = c.register(rctx, conn)
			cancel()
		}
		select {
		case <-ctx.Done():
			return
		case <-w.retry:
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, watchMaxBackoff)
	}
}

// openWatch opens the stream and waits until the fileserver has registered it. It holds dirMu
// so that a cd cannot slip in between and leave the server with the old directory.
func (c *Client) openWatch(ctx context.Context, conn pb.FileServerClient) (pb.FileServer_WatchEventsClient, error) {
	c.dirMu.Lock()
	defer c.dirMu.Unlock()

	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(watchOpenTimeout, cancel)
	if c.grpcConn != nil {
		c.grpcConn.ResetConnectBackoff() // this loop has its own backoff
	}
	stream, err := conn.WatchEvents(ctx, &pb.WatchEventsRequest{
		Username:   c.username,
		CurrentDir: c.currentFID.ToProto(),
	})
	if err == nil {
		_, err = stream.Recv() // WATCH_READY
	}
	if !timer.Stop() && err == nil {
		err = status.Error(codes.DeadlineExceeded, "change stream opened too late")
	}
	if err != nil {
		cancel()
		return nil, err
	}
	return stream, nil
}

func (c *Client) receiveEvents(stream pb.FileServer_WatchEventsClient) error {
	for {
		ev, err := stream.Recv()
		if err != nil {
			return err
		}
		c.handleEvent(ev)
	}
}

// handleEvent records one change for the next command and tells the user.
func (c *Client) handleEvent(ev *pb.WatchEvent) {
	if ev.Fid == nil {
		return
	}
	c.markStale(false, domain.FIDFromProto(ev.Fid))
	switch ev.Type {
	case pb.WatchEventType_WATCH_ENTRY_ADDED:
		c.Notify("\n[NOTIFY] New file uploaded or folder added in your current directory. Run ls to see it.\n")
	case pb.WatchEventType_WATCH_ENTRY_REMOVED:
		c.Notify("\n[NOTIFY] A file or folder was deleted from your current directory. Run ls to see the change.\n")
	default:
		c.Notify("\n[NOTIFY] File updated by another user. The next read fetches the new version.\n")
	}
}

// setLive records whether the stream is open. Changes made while it was down were never
// reported, so the directory must be reloaded once it is back.
func (c *Client) setLive(live bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.live = live
	c.reloadDir = true
}

func (c *Client) markStale(all bool, fids ...*domain.FID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reloadDir = c.reloadDir || all
	c.invalid = append(c.invalid, fids...)
}

// takeStale returns what changed since the last call. all means anything may have changed.
func (c *Client) takeStale() (fids []*domain.FID, all bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fids, all = c.invalid, c.reloadDir || !c.live
	c.invalid, c.reloadDir = nil, false
	return fids, all
}
