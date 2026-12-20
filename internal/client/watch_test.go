package client

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// flakyLink is a TCP proxy between a client and its fileserver that can fail.
type flakyLink struct {
	addr  string
	mu    sync.Mutex
	conns []net.Conn
	down  atomic.Bool // refuse new connections
	dead  atomic.Bool // open connections stay open but carry nothing, new ones work
}

func newFlakyLink(t *testing.T, target string) *flakyLink {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &flakyLink{addr: lis.Addr().String()}
	t.Cleanup(func() { _ = lis.Close(); l.cut() })
	go func() {
		for {
			a, err := lis.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", target)
			if err != nil || l.down.Load() {
				_ = a.Close()
				continue
			}
			l.mu.Lock()
			l.conns = append(l.conns, a, b)
			l.mu.Unlock()
			go l.copy(a, b)
			go l.copy(b, a)
		}
	}()
	return l
}

func (l *flakyLink) copy(dst, src net.Conn) {
	bornDead := l.dead.Load()
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if err != nil {
			_ = dst.Close()
			return
		}
		if l.dead.Load() && !bornDead {
			continue
		}
		if _, err := dst.Write(buf[:n]); err != nil {
			return
		}
	}
}

// cut drops every open connection.
func (l *flakyLink) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.conns = nil
}

func (c *Client) isLive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.live
}

func waitLive(t *testing.T, c *Client, want bool, timeout time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(timeout); c.isLive() != want; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("stream live=%v after %s; want %v", !want, timeout, want)
		}
	}
}

func waitNotice(t *testing.T, notices <-chan string) {
	t.Helper()
	select {
	case <-notices:
	case <-time.After(5 * time.Second):
		t.Fatal("no notice arrived")
	}
}

// sharedRoot returns alice's client on a root shared with bob, holding docs/ and notes.txt.
func sharedRoot(t *testing.T) (fsAddr string, alice *Client) {
	t.Helper()
	t.Cleanup(withTempWorkingDir(t))
	fsAddr, _, cleanup := startTestFileServerGRPC(t, "")
	t.Cleanup(cleanup)
	alice = connectTestClient(t, "alice", "alice", fsAddr)
	t.Cleanup(alice.Disconnect)
	if err := alice.Share("bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.CreateDirectory("docs"); err != nil {
		t.Fatal(err)
	}
	remoteWrite(t, alice, "notes.txt", "original payload")
	return fsAddr, alice
}

func connectBob(t *testing.T, addr string) (*Client, *CacheHandler, chan string) {
	t.Helper()
	bob := connectTestClient(t, "bob", "alice", addr)
	t.Cleanup(bob.Disconnect)
	notices := make(chan string, 64)
	bob.SetNotifyWriter(chanWriter(notices))
	h := NewCacheHandler(bob, bob.rootFID)
	if h == nil {
		t.Fatal("NewCacheHandler returned nil")
	}
	bob.AttachCacheHandler(h)
	return bob, h, notices
}

func TestWatch_OtherUsersChangesArrive(t *testing.T) {
	fsAddr, alice := sharedRoot(t)
	bob, h, notices := connectBob(t, fsAddr)
	if !bob.isLive() {
		t.Fatal("stream is not open after Connect")
	}
	requireRead(t, h, "notes.txt", "original payload")

	remoteWrite(t, alice, "notes.txt", "modified payload")
	waitNotice(t, notices) // create
	waitNotice(t, notices) // write
	requireRead(t, h, "notes.txt", "modified payload")
}

func TestWatch_DownThenReconnected(t *testing.T) {
	fsAddr, alice := sharedRoot(t)
	link := newFlakyLink(t, fsAddr)
	bob, h, notices := connectBob(t, link.addr)
	requireRead(t, h, "notes.txt", "original payload")
	if err := h.ChangeDirectory("docs"); err != nil {
		t.Fatal(err)
	}
	if err := h.ChangeDirectory(".."); err != nil {
		t.Fatal(err)
	}
	requireRead(t, h, "notes.txt", "original payload")

	link.down.Store(true)
	link.cut()
	waitLive(t, bob, false, 5*time.Second)
	remoteWrite(t, alice, "notes.txt", "modified payload")
	remoteWrite(t, alice, "missed.txt", "missed")
	if _, err := h.ReadFile("notes.txt"); err == nil {
		t.Fatal("read returned an unverified copy while the server was unreachable")
	}

	link.down.Store(false)
	waitLive(t, bob, true, 15*time.Second)
	requireRead(t, h, "notes.txt", "modified payload")
	if !listed(t, h, "missed.txt") {
		t.Fatal("a file added while the stream was down is not listed")
	}

	for len(notices) > 0 {
		<-notices
	}
	remoteWrite(t, alice, "later.txt", "later")
	waitNotice(t, notices)
}

// Without the stream, ls and read must ask the server every time.
func TestWatch_NoStreamStillFresh(t *testing.T) {
	fsAddr, alice := sharedRoot(t)
	bob, h, _ := connectBob(t, fsAddr)
	bob.stopWatch()
	for _, text := range []string{"changed payload1", "changed payload2"} {
		remoteWrite(t, alice, "notes.txt", text)
		remoteWrite(t, alice, text, "x")
		requireRead(t, h, "notes.txt", text)
		if !listed(t, h, text) {
			t.Fatalf("%q is not listed", text)
		}
	}
}

// A laptop that sleeps or changes networks leaves a connection that looks open but is not.
func TestWatch_NoticesSilentlyDeadConnection(t *testing.T) {
	oldTime, oldTimeout := pingInterval, pingTimeout
	pingInterval, pingTimeout = 10*time.Second, time.Second // gRPC allows no shorter interval
	defer func() { pingInterval, pingTimeout = oldTime, oldTimeout }()

	fsAddr, alice := sharedRoot(t)
	link := newFlakyLink(t, fsAddr)
	bob, h, _ := connectBob(t, link.addr)
	requireRead(t, h, "notes.txt", "original payload")

	link.dead.Store(true)
	remoteWrite(t, alice, "notes.txt", "modified payload")
	waitLive(t, bob, false, 15*time.Second)
	waitLive(t, bob, true, 15*time.Second)
	requireRead(t, h, "notes.txt", "modified payload")
}

func TestWatch_TwoClientsOfOneUser(t *testing.T) {
	fsAddr, alice := sharedRoot(t)
	_, _, inRoot := connectBob(t, fsAddr)
	second, h, _ := connectBob(t, fsAddr)
	if err := h.ChangeDirectory("docs"); err != nil {
		t.Fatal(err)
	}
	remoteWrite(t, alice, "a.txt", "a")
	waitNotice(t, inRoot)
	waitNotice(t, inRoot)

	// A change from bob's other client is news to this one.
	remoteWrite(t, second, "b.txt", "b")
	waitNotice(t, inRoot)
}
