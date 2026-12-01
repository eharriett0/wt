//go:build unix

package cli

import (
	"fmt"
	"os"
	"syscall"
)

// fileID is fi's device and inode, one directory's identity however its
// path is spelled (#258 round 7).
func fileID(fi os.FileInfo) (string, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), true
}
