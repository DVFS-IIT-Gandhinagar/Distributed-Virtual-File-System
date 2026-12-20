package fileserver

import (
	"context"
	"log"
	"time"

	cbpb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/callback"
	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
	"google.golang.org/grpc"
)

type clientSession struct {
	username            string
	callbackAddress     string
	rootFID             string
	currentDirFID       string
	lastSeenAt          time.Time
	consecutiveFailures int
}

const activeSessionTTL = 45 * time.Second
const callbackTimeout = 3 * time.Second
const maxCallbackFailures = 3
const callbackEventFileUpdated uint64 = 1
const callbackEventDirNewFile uint64 = 2
const callbackEventFileDeleted uint64 = 3

// RemoveClientSession removes a client session when the client explicitly disconnects.
func (fs *FileServer) RemoveClientSession(username string) {
	if username == "" {
		return
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()

	delete(fs.sessions, username)
}

// UpsertClientSession records callback address and activity metadata for a user.
func (fs *FileServer) UpsertClientSession(username, callbackAddress string, rootFID *domain.FID) {
	if username == "" {
		return
	}

	now := time.Now()
	fs.mu.Lock()
	defer fs.mu.Unlock()

	session, ok := fs.sessions[username]
	if !ok {
		session = &clientSession{username: username}
		fs.sessions[username] = session
	}

	if callbackAddress != "" {
		session.callbackAddress = callbackAddress
	}
	if rootFID != nil {
		session.rootFID = rootFID.String()
		session.currentDirFID = rootFID.String()
	}
	session.lastSeenAt = now
	session.consecutiveFailures = 0
}

// TouchClientActivity updates the last-seen timestamp for a user.
func (fs *FileServer) TouchClientActivity(username string) {
	if username == "" {
		return
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()

	if session, ok := fs.sessions[username]; ok {
		session.lastSeenAt = time.Now()
	}
}

// TouchClientActivityByRootFID updates activity for sessions mapped to this root.
func (fs *FileServer) TouchClientActivityByRootFID(rootFID *domain.FID) {
	if rootFID == nil {
		return
	}

	rootFIDStr := rootFID.String()
	now := time.Now()

	fs.mu.Lock()
	defer fs.mu.Unlock()

	for _, session := range fs.sessions {
		if session.rootFID == rootFIDStr {
			session.lastSeenAt = now
		}
	}
}

// UpdateClientCurrentDirByRootFID updates current directory for sessions on this root.
func (fs *FileServer) UpdateClientCurrentDirByRootFID(rootFID, currentDirFID *domain.FID) {
	if rootFID == nil || currentDirFID == nil {
		return
	}

	rootFIDStr := rootFID.String()
	currentDirFIDStr := currentDirFID.String()
	now := time.Now()

	fs.mu.Lock()
	defer fs.mu.Unlock()

	for _, session := range fs.sessions {
		if session.rootFID == rootFIDStr {
			session.currentDirFID = currentDirFIDStr
			session.lastSeenAt = now
		}
	}
}

// TrackClientDir records the directory one user is in. It re-adds a session that was pruned
// after failed callbacks, so notices resume when the user comes back.
func (fs *FileServer) TrackClientDir(username, callbackAddress string, rootFID, currentDirFID *domain.FID) {
	if username == "" || rootFID == nil || currentDirFID == nil {
		return
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()

	session, ok := fs.sessions[username]
	if !ok {
		session = &clientSession{username: username, callbackAddress: callbackAddress}
		fs.sessions[username] = session
	}
	session.rootFID = rootFID.String()
	session.currentDirFID = currentDirFID.String()
	session.lastSeenAt = time.Now()
}

func (fs *FileServer) isSessionActiveLocked(session *clientSession, now time.Time) bool {
	if session == nil || session.lastSeenAt.IsZero() {
		return false
	}
	return now.Sub(session.lastSeenAt) <= activeSessionTTL
}

// Idle sessions are included: ls and cached reads never reach the fileserver, so a user who is
// still looking at the directory can seem idle. Dead clients are pruned by recordCallbackResult.
func (fs *FileServer) snapshotNotifyTargetsForDirLocked(currentDirFID, originUsername string) []clientSession {
	targets := make([]clientSession, 0)

	for _, session := range fs.sessions {
		if session == nil || session.callbackAddress == "" {
			continue
		}
		if session.username == originUsername {
			continue
		}
		if session.currentDirFID != currentDirFID {
			continue
		}
		targets = append(targets, *session)
	}

	return targets
}

func (fs *FileServer) recordCallbackResult(username string, success bool) {
	if username == "" {
		return
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()

	session, ok := fs.sessions[username]
	if !ok {
		return
	}

	if success {
		session.consecutiveFailures = 0
		return
	}

	session.consecutiveFailures++
	if session.consecutiveFailures >= maxCallbackFailures {
		log.Printf("Callback: pruning inactive/unreachable session for user=%s", username)
		delete(fs.sessions, username)
	}
}

func (fs *FileServer) sendInvalidate(target clientSession, changedFID *domain.FID, eventType uint64) {
	if target.callbackAddress == "" || changedFID == nil {
		return
	}

	// Callbacks are lightweight invalidation pulses; dial over plaintext (Option A)
	opts := []grpc.DialOption{grpc.WithInsecure()}

	conn, err := grpc.NewClient(target.callbackAddress, opts...)
	if err != nil {
		log.Printf("Callback: dial failed for user=%s addr=%s err=%v", target.username, target.callbackAddress, err)
		fs.recordCallbackResult(target.username, false)
		return
	}
	defer conn.Close()

	client := cbpb.NewClientCallbackClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), callbackTimeout)
	defer cancel()

	_, err = client.Invalidate(ctx, &cbpb.InvalidateRequest{
		Fid:        changedFID.ToProto(),
		NewVersion: eventType,
	})
	if err != nil {
		log.Printf("Callback: invalidate failed for user=%s addr=%s err=%v", target.username, target.callbackAddress, err)
		fs.recordCallbackResult(target.username, false)
		return
	}

	fs.recordCallbackResult(target.username, true)
}

// parentAndName returns a copy of the inode's parent FID and its name, or (nil, "") if unknown.
func (fs *FileServer) parentAndName(fid *domain.FID) (*domain.FID, string) {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	inode, err := fs.GetInode(fid)
	if err != nil || inode.Parent == nil || inode.Parent.FID == nil {
		return nil, ""
	}
	parent := *inode.Parent.FID
	return &parent, inode.Name
}

// NotifyFileUpdated notifies active users in the same current directory about file changes.
func (fs *FileServer) NotifyFileUpdated(parentFID *domain.FID, name, originUsername string) {
	if parentFID == nil || name == "" {
		return
	}

	fs.mu.RLock()
	parentInode, err := fs.GetInode(parentFID)
	if err != nil {
		fs.mu.RUnlock()
		log.Printf("NotifyFileUpdated: parent inode lookup failed: %v", err)
		return
	}

	changedInode, err := fs.GetChildInodeByName(parentInode, name)
	if err != nil {
		fs.mu.RUnlock()
		log.Printf("NotifyFileUpdated: changed inode lookup failed: %v", err)
		return
	}
	if changedInode.FID == nil {
		fs.mu.RUnlock()
		return
	}

	changedFID := &domain.FID{
		FileServerID:     changedInode.FID.FileServerID,
		InodeID:          changedInode.FID.InodeID,
		GenerationNumber: changedInode.FID.GenerationNumber,
	}
	targets := fs.snapshotNotifyTargetsForDirLocked(parentFID.String(), originUsername)
	fs.mu.RUnlock()

	for _, target := range targets {
		targetCopy := target
		go fs.sendInvalidate(targetCopy, changedFID, callbackEventFileUpdated)
	}
}

// NotifyNewFileInDir notifies active users in the same directory that a file or folder was added.
func (fs *FileServer) NotifyNewFileInDir(parentFID *domain.FID, name, originUsername string) {
	if parentFID == nil || name == "" {
		return
	}

	parentFIDCopy := &domain.FID{
		FileServerID:     parentFID.FileServerID,
		InodeID:          parentFID.InodeID,
		GenerationNumber: parentFID.GenerationNumber,
	}

	fs.mu.RLock()
	targets := fs.snapshotNotifyTargetsForDirLocked(parentFID.String(), originUsername)
	fs.mu.RUnlock()

	for _, target := range targets {
		targetCopy := target
		go fs.sendInvalidate(targetCopy, parentFIDCopy, callbackEventDirNewFile)
	}
}

// NotifyFileDeletedInDir notifies active users in the same directory that a file or folder was removed.
func (fs *FileServer) NotifyFileDeletedInDir(parentFID *domain.FID, name, originUsername string) {
	if parentFID == nil || name == "" {
		return
	}

	parentFIDCopy := &domain.FID{
		FileServerID:     parentFID.FileServerID,
		InodeID:          parentFID.InodeID,
		GenerationNumber: parentFID.GenerationNumber,
	}

	fs.mu.RLock()
	targets := fs.snapshotNotifyTargetsForDirLocked(parentFID.String(), originUsername)
	fs.mu.RUnlock()

	for _, target := range targets {
		targetCopy := target
		go fs.sendInvalidate(targetCopy, parentFIDCopy, callbackEventFileDeleted)
	}
}
