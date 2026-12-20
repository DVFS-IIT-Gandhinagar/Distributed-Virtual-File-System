package domain

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Names the file server keeps for itself in users' folders.
const (
	TrashDirName       = ".trash"
	ACLFileName        = ".acl"
	InodeIndexFilename = ".dvfs_inodes_index.json"
	QuotaConfigFile    = "quota_config.json"
)

// CheckName reports why every file server refuses name for a file or folder, or nil if none
// does. The client checks names with it before uploading, so the two never disagree.
func CheckName(name string) error {
	switch {
	case !utf8.ValidString(name):
		return errors.New("the name is not valid UTF-8") // gRPC cannot even send it
	case name == "" || name == "." || name == "..":
		return fmt.Errorf("%q is not a file name", name)
	case strings.ContainsAny(name, "/\\\x00"):
		return errors.New(`names cannot contain / or \`) // Windows servers read both as separators
	}
	// Windows ignores case and trailing dots and spaces, so there .ACL and ".acl." name .acl too.
	reserved := strings.ToLower(strings.TrimRight(name, ". "))
	if reserved == TrashDirName || reserved == QuotaConfigFile || strings.HasPrefix(reserved, ".dvfs_") ||
		reserved == ACLFileName || reserved == ACLFileName+".tmp" { // SaveACL writes both
		return errors.New("the server keeps this name for itself")
	}
	return nil
}
