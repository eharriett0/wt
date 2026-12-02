package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// #261 (owner decision: say how to repair): worktree x commits line 5 and
// is moved by hand; worktree y is moved by hand onto x's old path and edits
// line 5 too. From inside that path, wt can't tell x from this checkout by
// path, so x is named with none of its edits compared, and the note asks
// for `git worktree repair` from the main checkout with each moved
// worktree's new path, naming none (reviews: every one-path command went
// wrong in some layout). Run so, wt reads each window as itself and the
// line 5 overlap blocks: here, after git's own repair inside (git may then
// name either window there, by directory order), in a chain of three moves,
// and for a copy of y (no command fits a copy: the note is the same, and
// the real y's collision is reported). Control: a worktree moved alone
// reads itself, and the overlap blocks with no note.
func TestScan_movedOntoSiblingsOldPath_repairAdvice(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	repo := func(t *testing.T, names ...string) (root, dirs string) {
		root, dirs = realDir(t, t.TempDir()), realDir(t, t.TempDir())
		gitT(t, root, "init", "-q", "-b", "main")
		gitT(t, root, "config", "user.email", "t@t.test")
		gitT(t, root, "config", "user.name", "t")
		writeT(t, root, "notes.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n")
		gitT(t, root, "add", "-A")
		gitT(t, root, "commit", "-qm", "base")
		for _, n := range names {
			gitT(t, root, "worktree", "add", "-q", "-b", n, filepath.Join(dirs, n), "main")
		}
		x := filepath.Join(dirs, "x")
		writeT(t, x, "notes.txt", "1\n2\n3\n4\nx 5\n6\n7\n8\n9\n")
		gitT(t, x, "commit", "-qam", "x")
		return root, dirs
	}
	mv := func(t *testing.T, from, to string) {
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	edit5 := func(t *testing.T, dir string) { writeT(t, dir, "notes.txt", "1\n2\n3\n4\ny 5\n6\n7\n8\n9\n") }
	blocksClean := func(t *testing.T, here, when string) {
		t.Helper()
		if code, out := checkFrom(t, here, "notes.txt"); code == 0 || strings.Contains(out, "could not be read") {
			t.Errorf("wt check notes.txt in %s %s: exit %d, want x's committed line 5 to block, nothing unread:\n%s", here, when, code, out)
		}
	}
	t.Run("moved onto x's old path", func(t *testing.T) {
		root, dirs := repo(t, "x", "y")
		x, y := filepath.Join(dirs, "x"), filepath.Join(dirs, "y")
		mv(t, x, x+"-new")
		mv(t, y, x)
		edit5(t, x)
		advice := "`git -C " + root + " worktree repair <each moved worktree's new path>` records them all; `git worktree prune` before that drops a moved worktree's record"
		code, out := checkFrom(t, x, "notes.txt")
		if code != 0 || !strings.Contains(out, "window x could not be read (git lists it at this checkout's path") || !strings.Contains(out, advice) {
			t.Fatalf("wt check notes.txt there before the repair: exit %d, want 0 with x named and %s:\n%s", code, advice, out)
		}
		gitT(t, root, "worktree", "repair", x+"-new", x) // x's and y's new paths
		blocksClean(t, x, "after the repair")
	})
	t.Run("after git's own repair inside", func(t *testing.T) {
		root, dirs := repo(t, "x", "y")
		x, y := filepath.Join(dirs, "x"), filepath.Join(dirs, "y")
		mv(t, x, x+"-new")
		mv(t, y, x)
		edit5(t, x)
		gitT(t, x, "worktree", "repair") // git lists x and y at x's old path
		advice := "`git -C " + root + " worktree repair <each moved worktree's new path>` records them all"
		if _, out := checkFrom(t, root, "notes.txt"); !strings.Contains(out, "could not be read") || !strings.Contains(out, advice) {
			t.Fatalf("wt check notes.txt from the main checkout, two windows listed at %s: want one named and %s:\n%s", x, advice, out)
		}
		gitT(t, root, "worktree", "repair", x+"-new", x)
		blocksClean(t, x, "after the repair")
	})
	t.Run("a chain of moves", func(t *testing.T) {
		root, dirs := repo(t, "x", "y", "z")
		x, y, z := filepath.Join(dirs, "x"), filepath.Join(dirs, "y"), filepath.Join(dirs, "z")
		mv(t, x, x+"-new")
		mv(t, z, x)
		mv(t, y, z)
		edit5(t, z)
		if _, out := checkFrom(t, z, "notes.txt"); !strings.Contains(out, "<each moved worktree's new path>") {
			t.Fatalf("wt check notes.txt in y (moved onto z's old path): want the repair advice:\n%s", out)
		}
		gitT(t, root, "worktree", "repair", x+"-new", x, z) // x's, z's and y's new paths
		blocksClean(t, z, "after the repair")
		if code, out := checkFrom(t, x, "notes.txt"); strings.Contains(out, "could not be read") {
			t.Errorf("wt check notes.txt in z (moved onto x's old path) after the repair: exit %d, want nothing unread:\n%s", code, out)
		}
	})
	t.Run("a copy of y at x's old path", func(t *testing.T) {
		_, dirs := repo(t, "x", "y")
		x, y := filepath.Join(dirs, "x"), filepath.Join(dirs, "y")
		mv(t, x, x+"-new")
		if out, err := exec.Command("cp", "-Rp", y, x).CombinedOutput(); err != nil {
			t.Fatalf("cp: %v\n%s", err, out)
		}
		edit5(t, y)
		edit5(t, x)
		code, out := checkFrom(t, x, "notes.txt")
		if code == 0 || !strings.Contains(out, "window x could not be read") || !strings.Contains(out, "<each moved worktree's new path>") {
			t.Errorf("wt check notes.txt in a copy of y at %s: exit %d, want the real y's line 5 to collide and x named with the advice:\n%s", x, code, out)
		}
	})
	t.Run("control: moved alone", func(t *testing.T) {
		_, dirs := repo(t, "x", "y")
		y := filepath.Join(dirs, "y")
		mv(t, y, y+"-new")
		edit5(t, y+"-new")
		if code, out := checkFrom(t, y+"-new", "notes.txt"); code == 0 || strings.Contains(out, "could not be read") || strings.Contains(out, "worktree repair") {
			t.Errorf("wt check notes.txt from a worktree moved alone: exit %d, want x's line 5 to block, nothing unread, no repair advice:\n%s", code, out)
		}
	})
}
