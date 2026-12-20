package fileserver

import (
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
)

// stagingDirName holds uploads in progress. It sits beside the user folders, where the scanner
// skips dot-directories, so an upload cut off by a crash never shows up as a user's file.
const stagingDirName = ".dvfs_uploads"

// stagedUpload collects one upload in a file of its own. The file it replaces stays whole and
// readable until commit swaps the two.
type stagedUpload struct {
	fs        *FileServer
	parentFID *domain.FID
	fid       *domain.FID
	file      *os.File
	size      uint64
}

// resetStaging drops uploads that a previous run did not finish.
func (fs *FileServer) resetStaging() error {
	dir := filepath.Join(fs.rootDir, stagingDirName)
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("Warning: failed to remove unfinished uploads: %v", err)
	}
	return os.MkdirAll(dir, 0755)
}

// beginUpload starts an upload to a file that CreateFile has already made.
func (fs *FileServer) beginUpload(parentFID *domain.FID, name string) (*stagedUpload, error) {
	fs.mu.RLock()
	inode, err := fs.childFileLocked(parentFID, name)
	fs.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	// Same mode as os.Create gives the files that CreateFile makes.
	f, err := os.OpenFile(filepath.Join(fs.rootDir, stagingDirName, rand.Text()), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return nil, fmt.Errorf("failed to stage upload: %w", err)
	}
	return &stagedUpload{fs: fs, parentFID: parentFID, fid: inode.FID, file: f}, nil
}

// write appends a chunk. Clients send chunks in order.
func (u *stagedUpload) write(offset uint64, chunk []byte) error {
	if offset != u.size {
		return fmt.Errorf("upload chunk starts at byte %d, expected %d", offset, u.size)
	}
	n := uint64(len(chunk))
	u.fs.mu.RLock()
	_, err := u.targetLocked(u.size + n)
	u.fs.mu.RUnlock()
	if err != nil {
		return err
	}
	if err := u.fs.checkDiskSpace(n); err != nil {
		return err
	}
	if _, err := u.file.Write(chunk); err != nil {
		return fmt.Errorf("write failed: %w", err)
	}
	u.size += n
	return nil
}

// targetLocked returns the file being replaced if it may still become size bytes long.
// The FID is compared, not the name: the name may by now belong to another file.
func (u *stagedUpload) targetLocked(size uint64) (*domain.Inode, error) {
	inode, ok := u.fs.inodes[u.fid.String()]
	if !ok || inode.Parent.FID.String() != u.parentFID.String() || u.fs.isUnderRootTrashLocked(inode, rootOf(inode).FID) {
		return nil, errors.New("file was deleted or moved during the upload")
	}
	if err := u.fs.checkQuotaLocked(inode, size-min(size, inode.Size)); err != nil {
		return nil, err
	}
	return inode, nil
}

// commit swaps the upload into place. The inode stays, and with it the FID and the ACL.
func (u *stagedUpload) commit() error {
	u.fs.mu.RLock()
	inode, err := u.targetLocked(u.size)
	replaces := err == nil && inode.Size > 0
	u.fs.mu.RUnlock()
	if err != nil {
		return err
	}
	// Without the sync, a power cut after the swap could lose the new version as well as the old.
	// A new file has no old version to lose, and syncing takes longer than storing a small file.
	if replaces {
		if err := u.file.Sync(); err != nil {
			return fmt.Errorf("failed to store upload: %w", err)
		}
	}
	if err := u.file.Close(); err != nil {
		return fmt.Errorf("failed to store upload: %w", err)
	}
	u.fs.mu.Lock()
	defer u.fs.mu.Unlock()
	inode, err = u.targetLocked(u.size) // again: other uploads may have used the quota since
	if err != nil {
		return err
	}
	target, err := filepath.Rel(u.fs.rootDir, inode.OSPath)
	if err != nil {
		return err
	}
	// os.Rename fails on Windows while a download has the target open; os.Root's Rename does not.
	root, err := os.OpenRoot(u.fs.rootDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Rename(filepath.Join(stagingDirName, filepath.Base(u.file.Name())), target); err != nil {
		return fmt.Errorf("failed to replace file: %w", err)
	}
	resizeLocked(inode, u.size)
	inode.Placeholder = false
	return nil
}

// discard drops whatever commit did not move into place. It does nothing after a commit.
func (u *stagedUpload) discard() {
	u.file.Close()
	os.Remove(u.file.Name())
}

// removePlaceholder removes the empty file CreateFile made for an upload that then failed, and
// returns where it was. It removes nothing if the file has been used for anything else.
func (fs *FileServer) removePlaceholder(fid *domain.FID) (parentFID *domain.FID, name string, ok bool) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	inode, found := fs.inodes[fid.String()]
	if !found || !inode.Placeholder || inode.Parent == nil {
		return nil, "", false
	}
	if err := os.Remove(inode.OSPath); err != nil {
		log.Printf("Warning: failed to remove '%s' after a failed upload: %v", inode.Name, err)
		return nil, "", false
	}
	delete(fs.inodes, inode.FID.String())
	if relPath, err := filepath.Rel(fs.rootDir, inode.OSPath); err == nil {
		fs.inodeStore.Remove(relPath)
		_ = fs.inodeStore.Save()
	}
	if err := fs.removeFromParent(inode); err != nil {
		log.Printf("Warning: failed to remove from parent: %v", err)
	}
	return inode.Parent.FID, inode.Name, true
}
