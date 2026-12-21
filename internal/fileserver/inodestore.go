package fileserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
)

const inodeIndexFilename = domain.InodeIndexFilename

// restartIDGap is how many IDs each start skips. A power cut can lose the last seconds of the index,
// and an ID given out in them must never come to mean another file.
const restartIDGap = 1_000_000

// fullWriteSlack is how many more changes than files the index may collect before Save writes it in
// full again, so that a small index is not rewritten after every few uploads.
const fullWriteSlack = 1000

// InodeIndexData represents the persistent inode mapping. The index file starts with one of these,
// followed by an indexChange for each path that changed since it was written.
type InodeIndexData struct {
	NextInodeID uint64            `json:"next_inode_id"`
	PathToID    map[string]uint64 `json:"path_to_id"`
}

type indexChange struct {
	Path    string `json:"path"`
	ID      uint64 `json:"id,omitempty"`
	Removed bool   `json:"removed,omitempty"`
}

// InodeStore provides thread-safe persistent mapping between filesystem relative paths
// and deterministic Inode IDs.
type InodeStore struct {
	rootDir   string
	indexPath string
	data      InodeIndexData
	mu        sync.Mutex

	canAppend             bool         // the index file is whole and holds everything but unsaved
	unsaved               bytes.Buffer // indexChanges since the last Save
	changesSinceFullWrite int          // indexChanges since the index was last written in full
}

// normalizePath converts OS-specific path separators to forward slashes
// and cleans up relative prefixes across all platforms.
func normalizePath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	clean := filepath.ToSlash(filepath.Clean(p))
	clean = strings.TrimPrefix(clean, "./")
	clean = strings.TrimPrefix(clean, "/")
	return clean
}

// NewInodeStore creates or loads an InodeStore for rootDir.
func NewInodeStore(rootDir string) (*InodeStore, error) {
	store := &InodeStore{
		rootDir:   rootDir,
		indexPath: filepath.Join(rootDir, inodeIndexFilename),
		data: InodeIndexData{
			NextInodeID: 0,
			PathToID:    make(map[string]uint64),
		},
	}

	if err := store.load(); err != nil {
		return nil, err
	}

	return store, nil
}

func unreadableIndexError(path string, err error) error {
	return fmt.Errorf("inode index %s is unreadable (%v): it holds the numbers clients use for every "+
		"file and folder, so the server will not start without it. Restore it from a backup, or "+
		"delete it to number everything again, which breaks clients' links and saved folders", path, err)
}

// load reads the index file from disk if it exists.
func (s *InodeStore) load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.indexPath)
	if err != nil {
		if os.IsNotExist(err) {
			// No existing index, start fresh
			return nil
		}
		return fmt.Errorf("failed to read inode index %s: %w", s.indexPath, err)
	}

	// A crash can cut off only the last appended change. The object before the changes is written
	// in one step, so if it is unreadable the file was damaged or emptied by hand. Starting from 0
	// again would point clients at the wrong files, so only an admin may decide.
	var indexData InodeIndexData
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&indexData); err != nil {
		return unreadableIndexError(s.indexPath, err)
	}

	if indexData.PathToID == nil {
		indexData.PathToID = make(map[string]uint64)
	}

	for {
		var c indexChange
		if err := dec.Decode(&c); err != nil {
			if !errors.Is(err, io.EOF) { // a kill or a power cut during the last Save
				log.Printf("Warning: inode index %s ends in an unfinished change (%v), skipping it", s.indexPath, err)
			}
			break
		}
		if c.Removed {
			delete(indexData.PathToID, c.Path)
		} else {
			indexData.PathToID[c.Path] = c.ID
			indexData.NextInodeID = max(indexData.NextInodeID, c.ID+1)
		}
	}

	indexData.NextInodeID += restartIDGap
	s.data = indexData
	log.Printf("[INODESTORE] Loaded persistent inode index from %s with %d entries (nextInodeID: %d)",
		s.indexPath, len(s.data.PathToID), s.data.NextInodeID)
	return nil
}

func (s *InodeStore) setLocked(path string, id uint64) {
	s.data.PathToID[path] = id
	s.recordLocked(indexChange{Path: path, ID: id})
}

func (s *InodeStore) removeLocked(path string) {
	delete(s.data.PathToID, path)
	s.recordLocked(indexChange{Path: path, Removed: true})
}

func (s *InodeStore) recordLocked(c indexChange) {
	if s.canAppend { // otherwise the next Save writes everything anyway
		_ = json.NewEncoder(&s.unsaved).Encode(c) // cannot fail: a Buffer, and only plain fields
		s.changesSinceFullWrite++
	}
}

// GetOrAssign retrieves an existing InodeID for the relative path,
// or allocates and returns a new InodeID.
func (s *InodeStore) GetOrAssign(relPath string) uint64 {
	norm := normalizePath(relPath)

	s.mu.Lock()
	defer s.mu.Unlock()

	if id, exists := s.data.PathToID[norm]; exists {
		return id
	}

	id := s.data.NextInodeID
	s.data.NextInodeID++
	s.setLocked(norm, id)
	return id
}

// Get retrieves an existing InodeID without allocating a new one.
func (s *InodeStore) Get(relPath string) (uint64, bool) {
	norm := normalizePath(relPath)

	s.mu.Lock()
	defer s.mu.Unlock()

	id, exists := s.data.PathToID[norm]
	return id, exists
}

// Remove removes the relative path from the inode store (used upon permanent deletion).
// It does not decrement NextInodeID, ensuring old IDs are never recycled.
func (s *InodeStore) Remove(relPath string) {
	norm := normalizePath(relPath)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.removeLocked(norm)
}

// RenamePrefix renames all path keys matching oldPrefix to newPrefix.
// Used when moving or restoring subtrees (e.g. into or out of .trash).
func (s *InodeStore) RenamePrefix(oldPrefix, newPrefix string) {
	normOld := normalizePath(oldPrefix)
	normNew := normalizePath(newPrefix)

	if normOld == "" || normNew == "" || normOld == normNew {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	oldPrefixSlash := normOld + "/"

	for path, id := range s.data.PathToID {
		if path == normOld {
			s.removeLocked(path)
			s.setLocked(normNew, id)
		} else if strings.HasPrefix(path, oldPrefixSlash) {
			suffix := strings.TrimPrefix(path, oldPrefixSlash)
			s.removeLocked(path)
			s.setLocked(normNew+"/"+suffix, id)
		}
	}
}

// NextInodeID returns the current nextInodeID value.
func (s *InodeStore) NextInodeID() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.NextInodeID
}

// Save brings the index file up to date. It appends what changed, because it runs for every new file
// and the whole index can be large. It writes the index in full at startup, after a failed append,
// and once the changes outnumber the files.
func (s *InodeStore) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.canAppend && s.changesSinceFullWrite <= len(s.data.PathToID)+fullWriteSlack {
		err := s.appendLocked()
		if err == nil {
			return nil
		}
		log.Printf("Warning: failed to append to inode index %s (%v), writing it in full", s.indexPath, err)
	}
	s.canAppend = false // until it is written in full: a failed append may have left half a change
	return s.writeLocked()
}

func (s *InodeStore) appendLocked() error {
	f, err := os.OpenFile(s.indexPath, os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	_, err = f.Write(s.unsaved.Bytes())
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	s.unsaved.Reset()
	return nil
}

func (s *InodeStore) writeLocked() error {
	data, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal inode index: %w", err)
	}

	tmpPath := s.indexPath + ".tmp"
	if err := writeSynced(tmpPath, append(data, '\n')); err != nil {
		return fmt.Errorf("failed to write tmp inode index: %w", err)
	}

	// This replaces the old index in one step, on Windows too. Never remove it first: a server
	// killed in between would start without an index and give every file a new ID.
	if err := os.Rename(tmpPath, s.indexPath); err != nil {
		return fmt.Errorf("failed to atomic-rename inode index: %w", err)
	}

	s.canAppend = true
	s.unsaved.Reset()
	s.changesSinceFullWrite = 0
	return nil
}

// writeSynced writes data to path and waits until it is on the disk. Without the sync, a power cut
// can store the rename that follows before the data, leaving an empty index that stops the server.
func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}
