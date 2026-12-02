package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #261 (owner decision: say how to repair): worktree x commits line 5 and
// is moved by hand; worktree y is moved by hand onto x's old path and edits
// line 5 too. From inside that path, wt can't tell x from this checkout by
// path, so x is named with none of its edits compared, and the note gives
// the command that records both paths. Run as given, from wherever, wt
// then reads each window as itself and the line 5 overlap blocks. The same
// after git's own advice (`git worktree repair` inside alone), which leaves
// both listed at that path. Control: a worktree moved alone reads itself,
// and the overlap blocks with no note.
func TestScan_movedOntoSiblingsOldPath_repairAdvice(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	layout := func(t *testing.T, ontoX bool) (root, x, xNew, here string) {
		root, dirs := realDir(t, t.TempDir()), realDir(t, t.TempDir())
		gitT(t, root, "init", "-q", "-b", "main")
		gitT(t, root, "config", "user.email", "t@t.test")
		gitT(t, root, "config", "user.name", "t")
		writeT(t, root, "notes.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n")
		gitT(t, root, "add", "-A")
		gitT(t, root, "commit", "-qm", "base")
		x, y := filepath.Join(dirs, "x"), filepath.Join(dirs, "y")
		for _, n := range []string{"x", "y"} {
			gitT(t, root, "worktree", "add", "-q", "-b", n, filepath.Join(dirs, n), "main")
		}
		writeT(t, x, "notes.txt", "1\n2\n3\n4\nx 5\n6\n7\n8\n9\n")
		gitT(t, x, "commit", "-qam", "x")
		xNew, here = x, y+"-new"
		if ontoX {
			xNew, here = x+"-new", x
			if err := os.Rename(x, xNew); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Rename(y, here); err != nil {
			t.Fatal(err)
		}
		writeT(t, here, "notes.txt", "1\n2\n3\n4\ny 5\n6\n7\n8\n9\n")
		return root, x, xNew, here
	}
	t.Run("moved onto x's old path", func(t *testing.T) {
		root, x, xNew, here := layout(t, true)
		advice := "`git -C " + root + " worktree repair <its new path> " + x + "` records where it is"
		code, out := checkFrom(t, here, "notes.txt")
		if code != 0 || !strings.Contains(out, "window x could not be read") || !strings.Contains(out, advice) {
			t.Fatalf("wt check notes.txt there before the repair: exit %d, want 0 with x named and %s:\n%s", code, advice, out)
		}
		gitT(t, root, "worktree", "repair", xNew, x) // the advice, x's new path filled in
		if code, out := checkFrom(t, here, "notes.txt"); code == 0 || strings.Contains(out, "could not be read") {
			t.Errorf("wt check notes.txt there after the repair: exit %d, want x's committed line 5 to block, nothing unread:\n%s", code, out)
		}
	})
	t.Run("after git's own repair inside", func(t *testing.T) {
		root, x, xNew, here := layout(t, true)
		gitT(t, here, "worktree", "repair") // git lists x and this checkout at here
		advice := "`git -C " + root + " worktree repair <its new path>` records where it is"
		if _, out := checkFrom(t, root, "notes.txt"); !strings.Contains(out, "window x could not be read") || !strings.Contains(out, advice) {
			t.Fatalf("wt check notes.txt from the main checkout, two windows listed at %s: want x named and %s:\n%s", x, advice, out)
		}
		gitT(t, root, "worktree", "repair", xNew)
		if code, out := checkFrom(t, here, "notes.txt"); code == 0 || strings.Contains(out, "could not be read") {
			t.Errorf("wt check notes.txt there after the repair: exit %d, want x's committed line 5 to block, nothing unread:\n%s", code, out)
		}
	})
	t.Run("control: moved alone", func(t *testing.T) {
		_, _, _, here := layout(t, false)
		if code, out := checkFrom(t, here, "notes.txt"); code == 0 || strings.Contains(out, "could not be read") || strings.Contains(out, "worktree repair") {
			t.Errorf("wt check notes.txt from a worktree moved alone: exit %d, want x's line 5 to block, nothing unread, no repair advice:\n%s", code, out)
		}
	})
}
