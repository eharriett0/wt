//go:build !unix

package cli

import "os"

// fileID has no device and inode to read here: the resolved path is the key
// (windowKey).
func fileID(os.FileInfo) (string, bool) { return "", false }
