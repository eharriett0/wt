package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// #261 (owner decisions: keep telling windows apart by path; facts in the
// note, steps in the README): worktree x commits line 5 and is moved by
// hand; worktree y is moved by hand onto x's old path and edits line 5
// too. From inside that path, x is named with none of its edits compared,
// and the note says what git's records show and points to the README. Its
// steps, followed, make wt read each window as itself and the line 5
// overlap grade HIGH: after one move, after git's own repair inside, after
// a chain of three moves, and with the sibling deleted (its record removed
// first). A copy gets the same note and keeps the real y's collision.
// Control: a worktree moved alone reads itself, with no note.
func TestScan_movedOntoSiblingsOldPath_readmeSteps(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	const pointer = `(see "A worktree moved by hand" in wt's README)`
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
	high := func(t *testing.T, here, when string) {
		t.Helper()
		if code, out := checkFrom(t, here, "notes.txt"); code != 3 || !strings.Contains(out, "HIGH") || strings.Contains(out, "could not be read") {
			t.Errorf("wt check notes.txt in %s %s: exit %d, want x's committed line 5 HIGH (exit 3), nothing unread:\n%s", here, when, code, out)
		}
	}
	t.Run("moved onto x's old path", func(t *testing.T) {
		root, dirs := repo(t, "x", "y")
		x, y := filepath.Join(dirs, "x"), filepath.Join(dirs, "y")
		mv(t, x, x+"-new")
		mv(t, y, x)
		edit5(t, x)
		code, out := checkFrom(t, x, "notes.txt")
		want := "window x could not be read (git lists it at this checkout's path, and this checkout's own record names " + y + " " + pointer + ")"
		if code != 0 || !strings.Contains(out, want) || strings.Contains(out, "worktree repair") {
			t.Fatalf("wt check notes.txt there: exit %d, want 0 with %s and no command:\n%s", code, want, out)
		}
		gitT(t, root, "worktree", "repair", x+"-new", x) // every moved worktree, absolute
		high(t, x, "after the README's repair")
	})
	t.Run("after git's own repair inside", func(t *testing.T) {
		root, dirs := repo(t, "x", "y")
		x, y := filepath.Join(dirs, "x"), filepath.Join(dirs, "y")
		mv(t, x, x+"-new")
		mv(t, y, x)
		edit5(t, x)
		gitT(t, x, "worktree", "repair") // git lists x and y at x's old path
		if _, out := checkFrom(t, root, "notes.txt"); !strings.Contains(out, "could not be read") || !strings.Contains(out, pointer) {
			t.Fatalf("wt check notes.txt from the main checkout, two windows listed at %s: want one named, pointing to the README:\n%s", x, out)
		}
		gitT(t, root, "worktree", "repair", x+"-new", x)
		high(t, x, "after the README's repair")
	})
	t.Run("a chain of moves", func(t *testing.T) {
		root, dirs := repo(t, "x", "y", "z")
		x, y, z := filepath.Join(dirs, "x"), filepath.Join(dirs, "y"), filepath.Join(dirs, "z")
		mv(t, x, x+"-new")
		mv(t, z, x)
		mv(t, y, z)
		edit5(t, z)
		if _, out := checkFrom(t, z, "notes.txt"); !strings.Contains(out, pointer) {
			t.Fatalf("wt check notes.txt in y (moved onto z's old path): want the README pointer:\n%s", out)
		}
		gitT(t, root, "worktree", "repair", x+"-new", x, z)
		high(t, z, "after the README's repair")
	})
	t.Run("the sibling deleted", func(t *testing.T) {
		root, dirs := repo(t, "x", "y")
		x, y := filepath.Join(dirs, "x"), filepath.Join(dirs, "y")
		mv(t, x, filepath.Join(t.TempDir(), "x-gone")) // x's directory deleted (out of this tree)
		mv(t, y, x)
		edit5(t, x)
		if _, out := checkFrom(t, x, "notes.txt"); !strings.Contains(out, "window x could not be read") || !strings.Contains(out, pointer) {
			t.Fatalf("wt check notes.txt in y (moved onto deleted x's path): want x named, pointing to the README:\n%s", out)
		}
		// The README: remove the deleted worktree's record (the directory under
		// <common>/worktrees whose gitdir file names that path), then repair.
		adm := filepath.Join(root, ".git", "worktrees", "x")
		if b, err := os.ReadFile(filepath.Join(adm, "gitdir")); err != nil || strings.TrimSpace(string(b)) != filepath.Join(x, ".git") {
			t.Fatalf("precondition: %s/gitdir names %s/.git: %q, %v", adm, x, b, err)
		}
		if err := os.RemoveAll(adm); err != nil {
			t.Fatal(err)
		}
		gitT(t, root, "worktree", "repair", x)
		if code, out := checkFrom(t, x, "notes.txt"); strings.Contains(out, "could not be read") || !strings.Contains(gitOut(t, x, "rev-parse", "--abbrev-ref", "HEAD"), "y") {
			t.Errorf("after the README's steps, y at %s: exit %d, want y read as itself, nothing unread:\n%s", x, code, out)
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
		if code != 3 || !strings.Contains(out, "window x could not be read") || !strings.Contains(out, "this checkout's own record names "+y) || !strings.Contains(out, pointer) {
			t.Errorf("wt check notes.txt in a copy of y at %s: exit %d, want the real y's line 5 HIGH and x named, the record %s and the pointer:\n%s", x, code, y, out)
		}
	})
	t.Run("control: moved alone", func(t *testing.T) {
		_, dirs := repo(t, "x", "y")
		y := filepath.Join(dirs, "y")
		mv(t, y, y+"-new")
		edit5(t, y+"-new")
		if _, out := checkFrom(t, y+"-new", "notes.txt"); strings.Contains(out, pointer) {
			t.Errorf("wt check notes.txt from a worktree moved alone: want no #261 note:\n%s", out)
		}
		high(t, y+"-new", "moved alone")
	})
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v in %s: %v", args, dir, err)
	}
	return string(out)
}
