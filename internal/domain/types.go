package domain

import (
	"fmt"

	pb "github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/api/fileserver"
)

// FID represents a File Identifier
type FID struct {
	FileServerID     string
	InodeID          uint64
	GenerationNumber uint64
}

// String returns string representation of FID
func (f *FID) String() string {
	return fmt.Sprintf("%s_%d_%d", f.FileServerID, f.InodeID, f.GenerationNumber)
}

// ToProto converts domain FID to protobuf FID
func (f *FID) ToProto() *pb.FID {
	return &pb.FID{
		FileServerId:     f.FileServerID,
		InodeId:          f.InodeID,
		GenerationNumber: f.GenerationNumber,
	}
}

// FIDFromProto creates domain FID from protobuf FID
func FIDFromProto(pbFID *pb.FID) *FID {
	if pbFID == nil {
		return nil
	}
	return &FID{
		FileServerID:     pbFID.FileServerId,
		InodeID:          pbFID.InodeId,
		GenerationNumber: pbFID.GenerationNumber,
	}
}

// InodeType represents file or directory
type InodeType int

const (
	InodeTypeFile InodeType = iota
	InodeTypeDirectory
)

// String returns string representation
func (t InodeType) String() string {
	switch t {
	case InodeTypeFile:
		return "file"
	case InodeTypeDirectory:
		return "directory"
	default:
		return "unknown"
	}
}

// ToProto converts to protobuf type
func (t InodeType) ToProto() pb.InodeType {
	switch t {
	case InodeTypeFile:
		return pb.InodeType_FILE
	case InodeTypeDirectory:
		return pb.InodeType_DIRECTORY
	default:
		return pb.InodeType_FILE
	}
}

// InodeTypeFromProto converts from protobuf type
func InodeTypeFromProto(pbType pb.InodeType) InodeType {
	switch pbType {
	case pb.InodeType_FILE:
		return InodeTypeFile
	case pb.InodeType_DIRECTORY:
		return InodeTypeDirectory
	default:
		return InodeTypeFile
	}
}

// Inode represents a file or directory
type Inode struct {
	FID      *FID
	Type     InodeType
	Name     string
	OSPath   string
	ACL      ACL
	Children []*FID // for directories
	Size     uint64 // for files
	Parent   *Inode

	// Placeholder marks a file that CreateFile just made: nothing is stored in it and nobody has asked
	// for it since. Only such a file may be removed when its upload fails. Not persisted.
	Placeholder bool
}

// Access Control List
type ACL struct {
	Owner  string // user who owns this root
	Shared []string
	// Read  []string // users with read-only access
	// Write []string // users with full access
}

// func (a *ACL) CanRead(user string) bool {
//     if a.Owner == user { return true }
//     for _, u := range a.Read  { if u == user { return true } }
//     for _, u := range a.Write { if u == user { return true } } // write ⊃ read
//     return false
// }

// func (a *ACL) CanWrite(user string) bool {
//     if a.Owner == user { return true }
//     for _, u := range a.Write { if u == user { return true } }
//     return false
// }

// Represents a fileserver stores add and usercount
const (
	FileServerStatusHealthy = "healthy"
	FileServerStatusStale   = "stale"
)

type FileServerInfo struct {
	// NodeID is the stable operator-assigned identity from the fileserver's
	// -id flag (e.g. "fs1"). It, not Address, is the node's primary key.
	NodeID            string `json:"node_id,omitempty"`
	Address           string `json:"address"`
	UserCount         int    `json:"user_count"`
	LastHeartbeatUnix int64  `json:"last_heartbeat_unix,omitempty"`
	Status            string `json:"status,omitempty"`
}
