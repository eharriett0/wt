//go:build unix

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/eharriett0/wt/internal/collide"
	"github.com/eharriett0/wt/internal/config"
)

// #257 review: a FIFO named .git at a worktree's listed path. git refuses it
// as a gitfile; read without care, Scan (which every hook runs) waited for a
// writer forever.
func TestScan_fifoGitfileNeverBlocks(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	root, dirs := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	gitT(t, root, "init", "-q", "-b", "main")
	gitT(t, root, "config", "user.email", "t@t.test")
	gitT(t, root, "config", "user.name", "t")
	writeT(t, root, "notes.txt", "a\n")
	gitT(t, root, "add", "-A")
	gitT(t, root, "commit", "-qm", "base")
	p := filepath.Join(dirs, "fifo")
	gitT(t, root, "worktree", "add", "-q", "-b", "fifo", p, "main")
	if err := os.Rename(p, p+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(p, ".git"), 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	t.Chdir(root)
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan []collide.Window, 1)
	go func() {
		ws, _ := collide.Scan(c)
		done <- ws
	}()
	select {
	case ws := <-done:
		if w, ok := windowAt(ws, p); !ok || !strings.Contains(w.Unread, "no gitfile") || w.ReadAt == "" {
			t.Errorf("worktree whose .git is a FIFO: %+v (listed %v), want unread (no gitfile), read at its head", w, ok)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Scan still running after 30s: it blocked on a FIFO .git")
	}
}
