package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eharriett0/wt/internal/collide"
	"github.com/eharriett0/wt/internal/config"
)

func realDir(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func scanFrom(t *testing.T, dir string) []collide.Window {
	t.Helper()
	t.Chdir(dir)
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	ws, err := collide.Scan(c)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func windowAt(ws []collide.Window, worktree string) (collide.Window, bool) {
	for _, w := range ws {
		if w.Worktree == worktree {
			return w, true
		}
	}
	return collide.Window{}, false
}

func hasFile(files []string, f string) bool {
	for _, x := range files {
		if x == f {
			return true
		}
	}
	return false
}

func checkFrom(t *testing.T, dir string, paths ...string) (int, string) {
	t.Helper()
	t.Chdir(dir)
	var code int
	out, errOut := captureOutputForTest(t, func() { code = cmdCheck(paths) })
	return code, out + errOut
}

// listedAs reports whether git, run in dir, lists a worktree at p.
func listedAs(t *testing.T, dir, p string) bool {
	t.Helper()
	cmd := exec.Command("git", "worktree", "list", "--porcelain")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(string(out), "worktree "+p+"\n")
}

// #257: a main checkout whose .git is a symlink. git lists it by the
// directory holding the real .git, where git status reads every file as
// deleted. From the checkout itself, its own edit is no collision; from
// another window, the main window is named as not compared (its commits read
// at its head), never read as every file deleted. Controls: the same layout
// with a real .git directory, one whose visible files were deleted (a
// tracked hidden file is still there), one where `git rm -r .` deleted every
// file (#257 review: read as elsewhere, the modify/delete went unreported),
// a sparse checkout that leaves every file out, and a repository whose only
// commit is empty, all read as before. Every file deleted without git can't
// be told from the symlinked layout and is named the same way (unstaged).
// And a .git moved out of the checkout with core.worktree naming it, which
// git reads right from the directory it lists (round 2: read as elsewhere).
func TestScan_symlinkedMainGit(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	for _, layout := range []string{"real", "symlinked", "coreworktree", "deleted", "staged", "unstaged", "sparse", "empty"} {
		t.Run(layout, func(t *testing.T) {
			base := realDir(t, t.TempDir())
			m, store, w := filepath.Join(base, "m"), filepath.Join(base, "store", "m"), filepath.Join(base, "w")
			if err := os.MkdirAll(m, 0o755); err != nil {
				t.Fatal(err)
			}
			gitT(t, m, "init", "-q", "-b", "main")
			gitT(t, m, "config", "user.email", "t@t.test")
			gitT(t, m, "config", "user.name", "t")
			if layout == "empty" {
				gitT(t, m, "commit", "-q", "--allow-empty", "-m", "base")
			} else {
				writeT(t, m, ".gitignore", "*.log\n")
				writeT(t, m, "notes.txt", "a\nb\nc\n")
				writeT(t, m, "other.txt", "x\n")
				if err := os.Mkdir(filepath.Join(m, "sub"), 0o755); err != nil {
					t.Fatal(err)
				}
				writeT(t, m, "sub/inner.txt", "i\n")
				gitT(t, m, "add", "-A")
				gitT(t, m, "commit", "-qm", "base")
			}
			mainAt := m // where git lists the main checkout
			if layout == "symlinked" {
				if err := os.MkdirAll(store, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(m, ".git"), filepath.Join(store, ".git")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(store, ".git"), filepath.Join(m, ".git")); err != nil {
					t.Fatal(err)
				}
				writeT(t, store, ".DS_Store", "junk\n") // an untracked hidden name leaves it open
				mainAt = store
			}
			gitFrom := m
			if layout == "coreworktree" {
				if err := os.MkdirAll(store, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(m, ".git"), filepath.Join(store, ".git")); err != nil {
					t.Fatal(err)
				}
				gitT(t, store, "config", "core.worktree", m)
				mainAt, gitFrom = store, store
			}
			gitT(t, gitFrom, "worktree", "add", "-q", "-b", "w", w, "main")
			if !listedAs(t, w, mainAt) {
				t.Fatalf("precondition: git lists the main checkout at %s", mainAt)
			}
			switch layout {
			case "deleted": // every visible name, the tracked .gitignore left
				for _, f := range []string{"notes.txt", "other.txt", "sub"} {
					if err := os.RemoveAll(filepath.Join(m, f)); err != nil {
						t.Fatal(err)
					}
				}
			case "staged":
				gitT(t, m, "rm", "-rq", ".")
			case "unstaged":
				for _, f := range []string{".gitignore", "notes.txt", "other.txt", "sub"} {
					if err := os.RemoveAll(filepath.Join(m, f)); err != nil {
						t.Fatal(err)
					}
				}
			case "sparse":
				gitT(t, m, "sparse-checkout", "set", "--no-cone", "/none/")
				if es, _ := os.ReadDir(m); len(es) != 1 {
					t.Fatalf("precondition: the sparse checkout leaves only .git, has %d entries", len(es))
				}
			case "empty":
			default:
				writeT(t, m, "notes.txt", "a\nM\nc\n")
			}
			writeT(t, w, "other.txt", "w edit\n")

			fromW := scanFrom(t, w)
			mw, ok := windowAt(fromW, mainAt)
			switch layout {
			case "symlinked", "unstaged":
				if !ok || mw.Unread != collide.ErrMainElsewhere || len(mw.Touched) != 0 || mw.ReadAt == "" || mw.Branch != "main" || collide.NotCompared(mw) != "uncommitted" {
					t.Errorf("from w, the main checkout listed by its .git's directory: %+v (listed %v), want unread (%s), nothing attributed, read at its head", mw, ok, collide.ErrMainElsewhere)
				}
			case "real", "coreworktree":
				if !ok || mw.Unread != "" || !hasFile(mw.Touched, "notes.txt") {
					t.Errorf("from w, the main checkout (%s): %+v (listed %v), want read, with its edit", layout, mw, ok)
				}
			case "deleted", "staged":
				if !ok || mw.Unread != "" || !hasFile(mw.Touched, "other.txt") {
					t.Errorf("from w, the main checkout with its files deleted (%s): %+v (listed %v), want read, the deletions its edits", layout, mw, ok)
				}
			case "sparse", "empty":
				if !ok || mw.Unread != "" || len(mw.Touched) != 0 {
					t.Errorf("from w, the %s main checkout: %+v (listed %v), want read, no edits", layout, mw, ok)
				}
			}
			code, out := checkFrom(t, w, "other.txt")
			switch layout {
			case "symlinked", "unstaged":
				if code != 0 || !strings.Contains(out, "could not be read") || strings.Contains(out, "all clear") {
					t.Errorf("wt check other.txt from w: exit %d, want 0 with the main window named as not read:\n%s", code, out)
				}
			case "deleted", "staged":
				if code == 0 {
					t.Errorf("wt check other.txt from w, the main checkout deleted it: exit 0, want a collision:\n%s", out)
				}
			default:
				if code != 0 || strings.Contains(out, "could not be read") {
					t.Errorf("wt check other.txt from w: exit %d, want 0, every window read:\n%s", code, out)
				}
			}
			// The same from a subdirectory (round 3: the commit's top-level
			// names were read from the cwd, so from w/sub its directory read
			// every file as deleted again).
			if layout == "symlinked" {
				if mw, ok := windowAt(scanFrom(t, filepath.Join(w, "sub")), mainAt); !ok || mw.Unread != collide.ErrMainElsewhere {
					t.Errorf("from w/sub, the main checkout listed by its .git's directory: %+v (listed %v), want unread (%s)", mw, ok, collide.ErrMainElsewhere)
				}
			}

			// Every file deleted without git, seen from the checkout itself:
			// its own window, the deletions its edits, so w's edit of a file
			// it deleted collides (round 8: named unread to itself, the
			// banner dropped the overlap).
			if layout == "unstaged" {
				if mw, ok := windowAt(scanFrom(t, m), m); !ok || mw.Unread != "" || !hasFile(mw.Touched, "other.txt") {
					t.Errorf("from the checkout with every file deleted without git, its own window: %+v (listed %v), want read, the deletions its edits", mw, ok)
				}
				if code, out := checkFrom(t, m, "other.txt"); code == 0 {
					t.Errorf("wt check other.txt from the checkout that deleted it: exit 0, want w's edit to collide:\n%s", out)
				}
			}
			if layout != "real" && layout != "symlinked" {
				return
			}
			fromM := scanFrom(t, m)
			if _, ok := windowAt(fromM, store); ok {
				t.Errorf("from the checkout, a window is still listed by its .git's directory: %+v", fromM)
			}
			if mw, ok := windowAt(fromM, m); !ok || mw.Unread != "" || mw.ReadAt != "" || !hasFile(mw.Touched, "notes.txt") || hasFile(mw.Touched, "other.txt") {
				t.Errorf("from the checkout, its own window: %+v (listed %v), want read by its work tree, with only its edit", mw, ok)
			}
			if ww, ok := windowAt(fromM, w); !ok || ww.Unread != "" || !hasFile(ww.Touched, "other.txt") {
				t.Errorf("from the checkout, w: %+v (listed %v), want read, with its edit", ww, ok)
			}
			if code, out := checkFrom(t, m, "notes.txt"); code != 0 {
				t.Errorf("wt check notes.txt in the checkout: exit %d, want 0 (its own edit):\n%s", code, out)
			}
			if code, out := checkFrom(t, filepath.Join(m, "sub"), "../notes.txt"); code != 0 {
				t.Errorf("wt check ../notes.txt in the checkout's sub: exit %d, want 0 (its own edit):\n%s", code, out)
			}
		})
	}
}

// #257 (comment): a worktree directory moved away without `git worktree
// move`, and its old path taken by another checkout. git lists the worktree
// at the old path, and git there reads the other checkout's files. Each is
// named as no work tree of this repository, its commits read at its head:
// another repository's main checkout, another repository's linked worktree,
// a .git that is no gitfile, and a .git symlink loop; and, #257 review, two
// of this repository's own: a .git symlinked to a sibling's admin directory,
// and a sibling moved onto the old path. Controls, read as before: a healthy
// worktree, one whose .git is a symlink to its own admin directory, one
// whose gitfile names it by a relative path, one whose gitfile names it
// through a symlink, one whose gitfile spells it in another case (where the
// filesystem folds case), one whose gitfile ends in a slash, and the main
// checkout itself. From inside the moved worktree, it reads itself (#257
// review: it collided with itself).
func TestScan_reusedWorktreePath(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	root, dirs, other := realDir(t, t.TempDir()), realDir(t, t.TempDir()), realDir(t, t.TempDir())
	for _, d := range []string{root, other} {
		gitT(t, d, "init", "-q", "-b", "main")
		gitT(t, d, "config", "user.email", "t@t.test")
		gitT(t, d, "config", "user.name", "t")
		writeT(t, d, "notes.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n")
		gitT(t, d, "add", "-A")
		gitT(t, d, "commit", "-qm", "base")
	}
	at := func(n string) string { return filepath.Join(dirs, n) }
	for _, n := range []string{"ok", "selflink", "relative", "aliased", "cased", "slash", "adminlink", "repo", "linked", "garbage", "loop", "sibdot", "swapped", "symsib", "nonadmin", "intruder"} {
		gitT(t, root, "worktree", "add", "-q", "-b", n, at(n), "main")
	}
	writeT(t, at("ok"), "ok.txt", "ok's edit\n")
	writeT(t, at("selflink"), "self.txt", "selflink's edit\n")
	if err := os.Remove(filepath.Join(at("selflink"), ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, ".git", "worktrees", "selflink"), filepath.Join(at("selflink"), ".git")); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(at("relative"), filepath.Join(root, ".git", "worktrees", "relative"))
	if err != nil {
		t.Fatal(err)
	}
	writeT(t, at("relative"), ".git", "gitdir: "+rel+"\n")
	writeT(t, at("relative"), "rel.txt", "relative's edit\n")
	alias := filepath.Join(realDir(t, t.TempDir()), "alias")
	if err := os.Symlink(filepath.Join(root, ".git"), alias); err != nil {
		t.Fatal(err)
	}
	writeT(t, at("aliased"), ".git", "gitdir: "+filepath.Join(alias, "worktrees", "aliased")+"\n")
	writeT(t, at("aliased"), "alias.txt", "aliased's edit\n")
	upper := strings.ToUpper(root)
	folds := false
	if a, err := os.Stat(root); err == nil && upper != root {
		if b, err := os.Stat(upper); err == nil {
			folds = os.SameFile(a, b)
		}
	}
	if folds {
		writeT(t, at("cased"), ".git", "gitdir: "+filepath.Join(upper, ".git", "worktrees", "cased")+"\n")
	} else {
		t.Log("the filesystem doesn't fold case: the cased control reads its own gitfile")
	}
	writeT(t, at("slash"), ".git", "gitdir: "+filepath.Join(root, ".git", "worktrees", "slash")+"/\n")
	writeT(t, at("slash"), "slash.txt", "slash's edit\n")
	// A gitfile naming a symlink to its own admin dir (round 4).
	adminAlias := filepath.Join(realDir(t, t.TempDir()), "admin-alias")
	if err := os.Symlink(filepath.Join(root, ".git", "worktrees", "adminlink"), adminAlias); err != nil {
		t.Fatal(err)
	}
	writeT(t, at("adminlink"), ".git", "gitdir: "+adminAlias+"\n")
	writeT(t, at("adminlink"), "adminlink.txt", "adminlink's edit\n")
	writeT(t, at("cased"), "cased.txt", "cased's edit\n")
	// Each reused path's worktree committed line 5 of notes.txt, then moved
	// (sibdot stays, its .git then pointed at ok's admin directory).
	for _, n := range []string{"repo", "linked", "garbage", "loop", "sibdot", "swapped", "symsib", "nonadmin"} {
		writeT(t, at(n), "notes.txt", "1\n2\n3\n4\n"+n+" 5\n6\n7\n8\n9\n")
		gitT(t, at(n), "commit", "-qam", n)
		if n == "sibdot" || n == "nonadmin" {
			continue
		}
		if err := os.Rename(at(n), at(n+"-moved")); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(at("sibdot"), ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, ".git", "worktrees", "ok"), filepath.Join(at("sibdot"), ".git")); err != nil {
		t.Fatal(err)
	}
	// An old path left as a symlink to a sibling (round 4: read as it).
	if err := os.Symlink(at("ok"), at("symsib")); err != nil {
		t.Fatal(err)
	}
	// A gitfile into <common>/worktrees naming no admin dir (round 5).
	writeT(t, at("nonadmin"), ".git", "gitdir: "+filepath.Join(root, ".git", "worktrees", "no-such-admin")+"\n")
	writeT(t, at("intruder"), "theirs.txt", "the intruding worktree's file\n")
	if err := os.Rename(at("intruder"), at("swapped")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(at("repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, at("repo"), "init", "-q", "-b", "main")
	writeT(t, at("repo"), "theirs.txt", "another repository's file\n")
	gitT(t, other, "worktree", "add", "-q", "-b", "x", at("linked"), "main")
	writeT(t, at("linked"), "theirs.txt", "another repository's worktree's file\n")
	if err := os.Mkdir(at("garbage"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeT(t, at("garbage"), ".git", "not a gitfile\n")
	if err := os.Mkdir(at("loop"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git", filepath.Join(at("loop"), ".git")); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"repo", "linked", "garbage", "loop", "sibdot", "swapped", "symsib", "nonadmin"} {
		if !listedAs(t, root, at(n)) {
			t.Fatalf("precondition: git lists worktree %s at its old path", n)
		}
	}

	ws := scanFrom(t, root)
	if w, ok := windowAt(ws, at("ok")); !ok || w.Unread != "" || !hasFile(w.Touched, "ok.txt") {
		t.Errorf("healthy worktree: %+v (listed %v), want read, with its edit", w, ok)
	}
	for n, f := range map[string]string{"selflink": "self.txt", "relative": "rel.txt", "aliased": "alias.txt", "cased": "cased.txt", "slash": "slash.txt", "adminlink": "adminlink.txt"} {
		if w, ok := windowAt(ws, at(n)); !ok || w.Unread != "" || !hasFile(w.Touched, f) {
			t.Errorf("worktree %s, its .git a link into this repository: %+v (listed %v), want read, with its edit", n, w, ok)
		}
	}
	for n, why := range map[string]string{
		"repo":     "its .git is a directory",
		"linked":   "not into this repository's worktrees",
		"garbage":  "no gitfile",
		"loop":     "symlink loop",
		"sibdot":   "another worktree's admin directory",
		"swapped":  "another worktree's admin directory",
		"symsib":   "another worktree's admin directory",
		"nonadmin": "no worktree admin directory",
	} {
		w, ok := windowAt(ws, at(n))
		if !ok || !strings.Contains(w.Unread, why) || w.Branch != n || w.ReadAt == "" || hasFile(w.Touched, "theirs.txt") || hasFile(w.Touched, "ok.txt") || !hasFile(w.Touched, "notes.txt") || collide.NotCompared(w) != "uncommitted" {
			t.Errorf("worktree %s at a reused path: %+v (listed %v), want unread (%q), its own branch, its commit's notes.txt read at its head, nothing of the other checkout", n, w, ok, why)
		}
	}
	// Its commits are compared: the main checkout's edit to the line they
	// committed collides, and they are named.
	writeT(t, root, "notes.txt", "1\n2\n3\n4\nmain 5\n6\n7\n8\n9\n")
	if w, ok := windowAt(scanFrom(t, root), root); !ok || w.Unread != "" || !hasFile(w.Touched, "notes.txt") {
		t.Errorf("the main checkout itself: %+v (listed %v), want read, with its edit", w, ok)
	}
	code, out := checkFrom(t, root, "notes.txt")
	if code == 0 || !strings.Contains(out, "could not be read") {
		t.Errorf("wt check notes.txt from the main checkout: exit %d, want a collision with the reused paths' committed line 5, named:\n%s", code, out)
	}
	writeT(t, root, "notes.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n")
	if code, out := checkFrom(t, root, "theirs.txt"); code != 0 {
		t.Errorf("wt check theirs.txt from the main checkout: exit %d, want 0 (only the other checkouts have it):\n%s", code, out)
	}
	// From inside the moved worktree it is itself, read by its work tree,
	// never the entry at its old path read at its head (#257 review).
	moved := at("repo-moved")
	writeT(t, moved, "notes.txt", "1\n2\n3\n4\nrepo again 5\n6\n7\n8\n9\n")
	fromMoved := scanFrom(t, moved)
	if _, ok := windowAt(fromMoved, at("repo")); ok {
		t.Errorf("from the moved worktree, a window is still listed at its old path: %+v", fromMoved)
	}
	if w, ok := windowAt(fromMoved, moved); !ok || w.Unread != "" || w.ReadAt != "" || w.Branch != "repo" || !hasFile(w.Touched, "notes.txt") {
		t.Errorf("from the moved worktree, its own window: %+v (listed %v), want read by its work tree, with its edit", w, ok)
	}
	if _, out := checkFrom(t, moved, "notes.txt"); strings.Contains(out, "← repo [") {
		t.Errorf("wt check notes.txt inside the moved worktree lists itself:\n%s", out)
	}
	// From inside ok, the worktree whose old path is a symlink to ok is
	// another window: named, its committed line 5 compared (round 6: taken
	// for ok itself, it was dropped from ok's check, unnamed).
	writeT(t, at("ok"), "notes.txt", "1\n2\n3\n4\nok 5\n6\n7\n8\n9\n")
	if _, out := checkFrom(t, at("ok"), "notes.txt"); !strings.Contains(out, "← symsib [") || !strings.Contains(out, "symsib at "+at("symsib")) {
		t.Errorf("wt check notes.txt inside ok: want symsib named and its line 5 compared:\n%s", out)
	}
	// A path under a reused path is no repository path of ours: refused as
	// outside every worktree (round 7: read as notes.txt, it was HIGH).
	if code, out := checkFrom(t, root, filepath.Join(at("repo"), "notes.txt")); code != 64 {
		t.Errorf("wt check <reused path>/notes.txt: exit %d, want 64 (outside every worktree):\n%s", code, out)
	}
}

// #257 review: a checkout whose .git is a symlink to a HEALTHY checkout's
// .git, with its own copy of the files. git lists only the healthy one; from
// the other, that window is not this one (taken for it, its edits were
// replaced by this checkout's and an overlap read clear).
func TestScan_sharedGitIsNotTakenForAnother(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	base := realDir(t, t.TempDir())
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	for _, d := range []string{a, b} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitT(t, a, "init", "-q", "-b", "main")
	gitT(t, a, "config", "user.email", "t@t.test")
	gitT(t, a, "config", "user.name", "t")
	writeT(t, a, "notes.txt", "a\nb\nc\n")
	gitT(t, a, "add", "-A")
	gitT(t, a, "commit", "-qm", "base")
	if err := os.Symlink(filepath.Join(a, ".git"), filepath.Join(b, ".git")); err != nil {
		t.Fatal(err)
	}
	writeT(t, a, "notes.txt", "a\nA\nc\n")
	writeT(t, b, "notes.txt", "a\nB\nc\n")
	ws := scanFrom(t, b)
	if w, ok := windowAt(ws, a); !ok || w.Unread != "" || !hasFile(w.Touched, "notes.txt") {
		t.Errorf("from b, the checkout whose .git b shares: %+v (listed %v), want read as itself, with its edit", w, ok)
	}
	if code, out := checkFrom(t, b, "notes.txt"); code == 0 {
		t.Errorf("wt check notes.txt from b: exit 0, want a collision with a's edit of the same line:\n%s", out)
	}
}

// #257 review round 2: a copy of a healthy worktree (`cp -R`), its gitfile
// naming the original's admin directory. From the copy, the original's
// window stays the original's: taken for the copy's, its edits went unread
// and an overlap with them read clear.
func TestScan_copiedWorktreeIsNotTakenForIt(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	root, dirs := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	gitT(t, root, "init", "-q", "-b", "main")
	gitT(t, root, "config", "user.email", "t@t.test")
	gitT(t, root, "config", "user.name", "t")
	writeT(t, root, "notes.txt", "a\nb\nc\n")
	gitT(t, root, "add", "-A")
	gitT(t, root, "commit", "-qm", "base")
	a, c := filepath.Join(dirs, "a"), filepath.Join(dirs, "c")
	gitT(t, root, "worktree", "add", "-q", "-b", "a", a, "main")
	writeT(t, a, "notes.txt", "a\nA\nc\n")
	writeT(t, a, "only-a.txt", "a's file\n")
	if out, err := exec.Command("cp", "-R", a, c).CombinedOutput(); err != nil {
		t.Fatalf("cp -R: %v\n%s", err, out)
	}
	writeT(t, c, "notes.txt", "a\nC\nc\n")
	if w, ok := windowAt(scanFrom(t, c), a); !ok || w.Unread != "" || w.Branch != "a" || !hasFile(w.Touched, "only-a.txt") {
		t.Errorf("from the copy, the original worktree: %+v (listed %v), want read as itself, with its edits", w, ok)
	}
	if code, out := checkFrom(t, c, "notes.txt"); code == 0 {
		t.Errorf("wt check notes.txt from the copy: exit 0, want a collision with the original's edit of the same line:\n%s", out)
	}
	// Round 4: copies of a worktree that then lost its .git with its files
	// still there, and of a locked one whose volume is unmounted (an empty
	// mount point). Neither original is taken for its copy.
	for _, n := range []string{"b", "l"} {
		orig, cp := filepath.Join(dirs, n), filepath.Join(dirs, "c"+n)
		gitT(t, root, "worktree", "add", "-q", "-b", n, orig, "main")
		writeT(t, orig, "only-"+n+".txt", n+"'s file\n")
		if out, err := exec.Command("cp", "-R", orig, cp).CombinedOutput(); err != nil {
			t.Fatalf("cp -R: %v\n%s", err, out)
		}
	}
	if err := os.Remove(filepath.Join(dirs, "b", ".git")); err != nil {
		t.Fatal(err)
	}
	gitT(t, root, "worktree", "lock", filepath.Join(dirs, "l"))
	if err := os.Rename(filepath.Join(dirs, "l"), filepath.Join(dirs, "l-unmounted")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dirs, "l"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"b", "l"} {
		if w, ok := windowAt(scanFrom(t, filepath.Join(dirs, "c"+n)), filepath.Join(dirs, n)); !ok || w.Unread != collide.ErrNoGitLink || w.Branch != n {
			t.Errorf("from the copy of %s, the original: %+v (listed %v), want still listed, unread (%s)", n, w, ok, collide.ErrNoGitLink)
		}
	}
}

// #257 review round 2: a bare repository whose directory ends in a space.
// Its common dir read trimmed, the admin directory compared with didn't
// exist, and every worktree was named another repository's.
func TestScan_commonDirEndingInASpace(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	root, dirs := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	gitT(t, root, "init", "-q", "-b", "main")
	gitT(t, root, "config", "user.email", "t@t.test")
	gitT(t, root, "config", "user.name", "t")
	writeT(t, root, "notes.txt", "a\n")
	gitT(t, root, "add", "-A")
	gitT(t, root, "commit", "-qm", "base")
	bare := filepath.Join(realDir(t, t.TempDir()), "bare ")
	gitT(t, root, "clone", "-q", "--bare", root, bare)
	for _, n := range []string{"bw", "other", "reused"} {
		gitT(t, bare, "worktree", "add", "-q", "-b", n, filepath.Join(dirs, n), "main")
		writeT(t, filepath.Join(dirs, n), n+".txt", n+"'s edit\n")
	}
	// And a foreign checkout at a reused path, still caught (round 3: with
	// the common dir trimmed, the check was off and its files read).
	reused := filepath.Join(dirs, "reused")
	if err := os.Rename(reused, reused+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(reused, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, reused, "init", "-q", "-b", "main")
	writeT(t, reused, "theirs.txt", "another repository's file\n")
	ws := scanFrom(t, filepath.Join(dirs, "bw"))
	if w, ok := windowAt(ws, reused); !ok || !strings.Contains(w.Unread, "its .git is a directory") || hasFile(w.Touched, "theirs.txt") {
		t.Errorf("worktree at a reused path, bare repository at %q: %+v (listed %v), want unread, nothing of the other checkout", bare, w, ok)
	}
	for _, n := range []string{"bw", "other"} {
		if w, ok := windowAt(ws, filepath.Join(dirs, n)); !ok || w.Unread != "" || !hasFile(w.Touched, n+".txt") {
			t.Errorf("worktree %s of a bare repository at %q: %+v (listed %v), want read, with its edit", n, bare, w, ok)
		}
	}
}

// A worktree moved without `git worktree move` reads itself from inside it,
// with its branch and claim, whether its old path is gone or left as an
// empty directory or a file (#257 review round 3: the empty directory, a
// #255 entry, was read at its head and collided with this window; the gone
// one had no branch; round 4: a file there did the same; round 5: a folder
// holding only a .DS_Store, or one that can't be listed).
func TestScan_movedWorktreeReadsItself(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	for _, old := range []string{"gone", "empty", "file", "hidden", "unlistable", "branch"} {
		t.Run(old, func(t *testing.T) {
			root, dirs := realDir(t, t.TempDir()), realDir(t, t.TempDir())
			gitT(t, root, "init", "-q", "-b", "main")
			gitT(t, root, "config", "user.email", "t@t.test")
			gitT(t, root, "config", "user.name", "t")
			writeT(t, root, "notes.txt", "a\nb\nc\n")
			gitT(t, root, "add", "-A")
			gitT(t, root, "commit", "-qm", "base")
			n, moved := filepath.Join(dirs, "n"), filepath.Join(dirs, "n-moved")
			gitT(t, root, "worktree", "add", "-q", "-b", "n", n, "main")
			writeT(t, n, "notes.txt", "a\nN\nc\n")
			gitT(t, n, "commit", "-qam", "n")
			// Two claims on the branch: the one by the listed path wins, as
			// in Scan (round 4: the branch's overrode it).
			claims, want := "## #7 seven\n- Branch: `n`\n- Worktree: `"+n+"`\n\n## #9 nine\n- Branch: `n`\n- Worktree: `"+filepath.Join(dirs, "q")+"`\n", "7"
			if old == "branch" { // gone, claimed by branch only: the claim comes from this checkout's branch
				claims, want = "## #5 five\n- Branch: `n`\n", "5"
			}
			writeT(t, filepath.Join(root, ".git"), "wt-active-work.md", claims)
			if err := os.Rename(n, moved); err != nil {
				t.Fatal(err)
			}
			switch old {
			case "empty":
				if err := os.Mkdir(n, 0o755); err != nil {
					t.Fatal(err)
				}
			case "file": // round 4: its stat failed with ENOTDIR
				writeT(t, dirs, "n", "a file\n")
			case "hidden": // round 5: Finder's .DS_Store in the emptied folder
				if err := os.Mkdir(n, 0o755); err != nil {
					t.Fatal(err)
				}
				writeT(t, n, ".DS_Store", "junk\n")
			case "unlistable": // round 5: mode 0111, searchable, not listable
				if os.Geteuid() == 0 {
					t.Skip("root lists a mode-0111 directory")
				}
				if err := os.Mkdir(n, 0o111); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(n, 0o755) })
			}
			writeT(t, moved, "notes.txt", "a\nN again\nc\n")
			ws := scanFrom(t, moved)
			if _, ok := windowAt(ws, n); ok {
				t.Errorf("from the moved worktree, a window is still listed at its old path: %+v", ws)
			}
			if w, ok := windowAt(ws, moved); !ok || w.Unread != "" || w.ReadAt != "" || w.Branch != "n" || w.Issue != want || !hasFile(w.Touched, "notes.txt") {
				t.Errorf("from the moved worktree, its own window: %+v (listed %v), want read by its work tree, branch n, claim #%s, with its edit", w, ok, want)
			}
			if code, out := checkFrom(t, moved, "notes.txt"); code != 0 {
				t.Errorf("wt check notes.txt inside the moved worktree: exit %d, want 0 (its own edit):\n%s", code, out)
			}
		})
	}
}

// A worktree git lists in another case than its directory's on a volume that
// folds case (it keeps the case it was given): from inside it, the entry is
// this window, its own edit no collision (#257 review round 5; v0.1.43 too).
func TestScan_worktreeListedInAnotherCase(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	root, dirs := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	if err := os.Mkdir(filepath.Join(dirs, "Code"), 0o755); err != nil {
		t.Fatal(err)
	}
	if a, err := os.Stat(filepath.Join(dirs, "Code")); err != nil {
		t.Fatal(err)
	} else if b, err := os.Stat(filepath.Join(dirs, "code")); err != nil || !os.SameFile(a, b) {
		t.Skip("the filesystem doesn't fold case")
	}
	gitT(t, root, "init", "-q", "-b", "main")
	gitT(t, root, "config", "user.email", "t@t.test")
	gitT(t, root, "config", "user.name", "t")
	writeT(t, root, "notes.txt", "a\nb\nc\n")
	gitT(t, root, "add", "-A")
	gitT(t, root, "commit", "-qm", "base")
	gitT(t, root, "worktree", "add", "-q", "-b", "x", filepath.Join(dirs, "code", "x"), "main")
	if !listedAs(t, root, filepath.Join(dirs, "code", "x")) {
		t.Fatal("precondition: git lists the worktree as it was spelled")
	}
	x := filepath.Join(dirs, "Code", "x")
	// Its claim recorded under this spelling wins over another by branch
	// (round 6: the rename kept the branch's).
	writeT(t, filepath.Join(root, ".git"), "wt-active-work.md", "## #7 seven\n- Branch: `x`\n- Worktree: `"+x+"`\n\n## #9 nine\n- Branch: `x`\n- Worktree: `"+filepath.Join(dirs, "q")+"`\n")
	writeT(t, x, "notes.txt", "a\nX\nc\n")
	if w, ok := windowAt(scanFrom(t, x), x); !ok || w.Unread != "" || w.Issue != "7" || !hasFile(w.Touched, "notes.txt") {
		t.Errorf("from inside the worktree, its own window: %+v (listed %v), want read as this directory, claim #7, with its edit", w, ok)
	}
	if code, out := checkFrom(t, x, "notes.txt"); code != 0 {
		t.Errorf("wt check notes.txt inside the worktree: exit %d, want 0 (its own edit):\n%s", code, out)
	}
	// Partly unread, it is still this window (round 6: only a readable
	// entry was taken, and a partly unread one collided with itself).
	if os.Geteuid() != 0 {
		shut := filepath.Join(x, "shut")
		if err := os.Mkdir(shut, 0o755); err != nil {
			t.Fatal(err)
		}
		writeT(t, shut, "s.txt", "s\n")
		if err := os.Chmod(shut, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(shut, 0o755) })
		if w, ok := windowAt(scanFrom(t, x), x); !ok || !w.UnreadSome {
			t.Errorf("from inside the partly unread worktree, its own window: %+v (listed %v), want this directory, partly unread", w, ok)
		}
		if code, out := checkFrom(t, x, "notes.txt"); code != 0 {
			t.Errorf("wt check notes.txt inside the partly unread worktree: exit %d, want 0 (its own edit):\n%s", code, out)
		}
	}
}

// #261's layout: worktree x commits line 5 and is moved by hand; worktree y
// is moved by hand onto x's old path. From inside that path, x (listed
// there) is named with none of its edits compared, and is never conflated
// with this checkout (round 7: both windows at one path, this checkout's
// ranges were read at x's commit, a false HIGH). From the main checkout, x
// is read at its head as before.
func TestScan_movedOntoSiblingsOldPath(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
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
	if err := os.Rename(x, x+"-new"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(y, x); err != nil {
		t.Fatal(err)
	}
	writeT(t, x, "notes.txt", "1\n2\n3\n4\n5\n6\n7\n8\ny 9\n")
	ws := scanFrom(t, x)
	var atRoot []collide.Window
	for _, w := range ws {
		if w.Worktree == x {
			atRoot = append(atRoot, w)
		}
	}
	if len(atRoot) != 1 || atRoot[0].Branch != "x" || atRoot[0].Unread == "" || atRoot[0].ReadAt != "" || len(atRoot[0].Touched) != 0 || collide.NotCompared(atRoot[0]) != "all" {
		t.Errorf("from inside the moved-onto path, windows at it: %+v, want x alone, named, none of its edits compared", atRoot)
	}
	if code, out := checkFrom(t, x, "notes.txt"); code != 0 || !strings.Contains(out, "window x could not be read") {
		t.Errorf("wt check notes.txt there (line 9, x committed line 5): exit %d, want 0 with x named:\n%s", code, out)
	}
	// From the main checkout, x is read at its head: main's line 5 collides.
	writeT(t, root, "notes.txt", "1\n2\n3\n4\nmain 5\n6\n7\n8\n9\n")
	if w, ok := windowAt(scanFrom(t, root), x); !ok || w.ReadAt == "" || !hasFile(w.Touched, "notes.txt") {
		t.Errorf("from the main checkout, x: %+v (listed %v), want read at its head", w, ok)
	}
	if code, out := checkFrom(t, root, "notes.txt"); code == 0 {
		t.Errorf("wt check notes.txt from the main checkout: exit 0, want x's line 5 to collide:\n%s", out)
	}
	// Repaired from inside, as git advises: git now lists x AND y at that
	// path. Only y, whom the .git there leads to, is read there; x is
	// named with none of its edits compared, never read as y's files, and y
	// is listed once (round 8: x was hidden from every window).
	gitT(t, x, "worktree", "repair")
	if !listedAs(t, root, x) {
		t.Fatal("precondition: git lists the path")
	}
	// x's claim recorded at the path stays x's (round 9: y took it too).
	writeT(t, filepath.Join(root, ".git"), "wt-active-work.md", "## #11 eleven\n- Branch: `x`\n- Worktree: `"+x+"`\n")
	ws = scanFrom(t, root)
	var xs, ys []collide.Window
	for _, w := range ws {
		switch w.Branch {
		case "x":
			xs = append(xs, w)
		case "y":
			ys = append(ys, w)
		}
	}
	if len(xs) != 1 || xs[0].Unread == "" || xs[0].ReadAt != "" || len(xs[0].Touched) != 0 || xs[0].Issue != "11" {
		t.Errorf("after the repair, from the main checkout, x: %+v, want one window, named, none of its edits compared, its claim #11", xs)
	}
	if len(ys) != 1 || ys[0].Unread != "" || !hasFile(ys[0].Touched, "notes.txt") || ys[0].Issue != "" {
		t.Errorf("after the repair, from the main checkout, y: %+v, want one window, read, with its edit, no claim", ys)
	}
	// From x's new place, x reads itself (round 9: the repaired path linked
	// back for y, so x named itself unread).
	if w, ok := windowAt(scanFrom(t, x+"-new"), x+"-new"); !ok || w.Unread != "" || w.Branch != "x" {
		t.Errorf("after the repair, from x's new place, its own window: %+v (listed %v), want read as itself", w, ok)
	}
	if _, out := checkFrom(t, x+"-new", "notes.txt"); strings.Contains(out, "window x could not be read") || strings.Contains(out, "x at "+x) {
		t.Errorf("after the repair, wt check from x's new place names x itself:\n%s", out)
	}
	if _, out := checkFrom(t, root, "notes.txt"); !strings.Contains(out, "window #11 could not be read") {
		t.Errorf("after the repair, wt check notes.txt from the main checkout: want x named (by its claim, #11):\n%s", out)
	}
	// The shared path gone: nothing there to settle (round 9: both were
	// named for a .git that isn't there).
	if err := os.Rename(x, x+"-gone"); err != nil {
		t.Fatal(err)
	}
	claimed := 0
	for _, w := range scanFrom(t, root) {
		if strings.Contains(w.Unread, "git lists another worktree at its path") {
			t.Errorf("the shared path gone, a window is still named for it: %+v", w)
		}
		if w.Worktree == x && w.Issue == "11" {
			claimed++
		}
	}
	if claimed != 1 {
		t.Errorf("the shared path gone, windows there holding x's claim #11: %d, want 1 (round 10: both took it)", claimed)
	}
	// An empty directory there (a mount point) leads nowhere either: no git
	// runs there, and no window is named for a .git it doesn't hold (round 10).
	if err := os.Mkdir(x, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, w := range scanFrom(t, root) {
		if strings.Contains(w.Unread, "git lists another worktree at its path") {
			t.Errorf("an empty directory at the shared path, a window is named for it: %+v", w)
		}
	}
}

// #257 round 8: git lists the main checkout and a worktree at one path
// (the worktree's directory deleted by hand, the main checkout moved
// there). The worktree is named with none of its edits compared; the main
// checkout is read there, in place, never at the worktree's commit (keyed
// by path, main's line 5 edit was graded at it and read "low"). Control:
// the same edits read HIGH.
func TestScan_twoWindowsListedAtOnePath(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	for _, symHead := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "symlinked HEAD"}[symHead], func(t *testing.T) { twoWindowsAtOnePath(t, symHead) })
	}
}

// twoWindowsAtOnePath is TestScan_twoWindowsListedAtOnePath's layout; with
// symHead the main checkout's HEAD is a symlink to a packed ref (round 9:
// read from the file it said nothing, and main was named too).
func twoWindowsAtOnePath(t *testing.T, symHead bool) {
	base := realDir(t, t.TempDir())
	m, a, w := filepath.Join(base, "m"), filepath.Join(base, "A"), filepath.Join(base, "w")
	if err := os.Mkdir(m, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, m, "init", "-q", "-b", "main")
	gitT(t, m, "config", "user.email", "t@t.test")
	gitT(t, m, "config", "user.name", "t")
	writeT(t, m, "notes.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n")
	gitT(t, m, "add", "-A")
	gitT(t, m, "commit", "-qm", "base")
	gitT(t, m, "worktree", "add", "-q", "-b", "z", a, "main")
	writeT(t, a, "notes.txt", "1\n2\n3\n4\n5\n6\n7\n8\nz 9\n")
	gitT(t, a, "commit", "-qam", "z")
	gitT(t, m, "worktree", "add", "-q", "-b", "w", w, "main")
	if symHead {
		gitT(t, m, "-c", "core.preferSymlinkRefs=true", "symbolic-ref", "HEAD", "refs/heads/main")
		gitT(t, m, "pack-refs", "--all")
		if fi, err := os.Lstat(filepath.Join(m, ".git", "HEAD")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Skip("git didn't write HEAD as a symlink")
		}
	}
	if err := os.RemoveAll(a); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(m, a); err != nil {
		t.Fatal(err)
	}
	// What `git worktree repair` would write for w (it exits 1 here, on z's
	// entry, whose path now holds a .git directory).
	writeT(t, w, ".git", "gitdir: "+filepath.Join(a, ".git", "worktrees", "w")+"\n")
	if !listedAs(t, w, a) {
		t.Fatal("precondition: git lists the moved main checkout")
	}
	writeT(t, a, "notes.txt", "1\n2\n3\n4\nmain 5\n6\n7\n8\n9\n")
	writeT(t, w, "notes.txt", "1\n2\n3\n4\nw 5\n6\n7\n8\n9\n")
	ws := scanFrom(t, w)
	seen := 0
	for _, x := range ws {
		if x.Worktree == a {
			seen++
		}
		switch {
		case x.Worktree != a:
		case x.Branch == "main":
			if x.Unread != "" || x.ReadAt != "" || !hasFile(x.Touched, "notes.txt") {
				t.Errorf("the main checkout at the shared path: %+v, want read in place, with its edit", x)
			}
		case x.Branch == "z":
			if x.Unread == "" || x.ReadAt != "" || len(x.Touched) != 0 {
				t.Errorf("worktree z at the shared path: %+v, want named, none of its edits compared", x)
			}
		}
	}
	if seen != 2 {
		t.Errorf("windows listed at the shared path: %d, want main and z: %+v", seen, ws)
	}
	if code, out := checkFrom(t, w, "notes.txt"); code == 0 {
		t.Errorf("wt check notes.txt from w: exit 0, want main's line 5 to collide:\n%s", out)
	}
}

// #257 round 9: two windows at one path, the one there detached at the
// commit the other's branch is at. A detached HEAD's commit names only a
// window on no branch, and one window is read there: the other is named
// (both were read there, the moved one as the other's files).
func TestScan_sharedPathDetachedOwner(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	root, dirs := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	gitT(t, root, "init", "-q", "-b", "main")
	gitT(t, root, "config", "user.email", "t@t.test")
	gitT(t, root, "config", "user.name", "t")
	writeT(t, root, "notes.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n")
	gitT(t, root, "add", "-A")
	gitT(t, root, "commit", "-qm", "base")
	x, y := filepath.Join(dirs, "x"), filepath.Join(dirs, "y")
	gitT(t, root, "worktree", "add", "-q", "-b", "x", x, "main")
	gitT(t, root, "worktree", "add", "-q", "--detach", y, "main")
	if err := os.Rename(x, x+"-new"); err != nil {
		t.Fatal(err)
	}
	writeT(t, x+"-new", "notes.txt", "1\n2\n3\n4\nx 5\n6\n7\n8\n9\n")
	if err := os.Rename(y, x); err != nil {
		t.Fatal(err)
	}
	gitT(t, x, "worktree", "repair")
	writeT(t, x, "notes.txt", "1\n2\n3\n4\n5\n6\n7\n8\ny 9\n")
	// A claim recorded at the path on no branch is the detached window's,
	// the one read there (round 10: it lost the claim).
	writeT(t, filepath.Join(root, ".git"), "wt-active-work.md", "## #12 twelve\n- Branch: `HEAD`\n- Worktree: `"+x+"`\n")
	var read, named int
	for _, w := range scanFrom(t, root) {
		if w.Worktree != x {
			continue
		}
		if w.Unread == "" {
			read++
			if w.Issue != "12" {
				t.Errorf("the window read at the shared path: %+v, want its claim #12", w)
			}
		} else if w.Branch == "x" && len(w.Touched) == 0 {
			named++
			if w.Issue != "" {
				t.Errorf("x, named at the shared path: %+v, want no claim", w)
			}
		}
	}
	if read != 1 || named != 1 {
		t.Errorf("windows at the shared path: %d read, %d x named, want one of each", read, named)
	}
}

// #257 round 10: the main checkout moved onto a worktree's old path, its old
// path left as a symlink to it (so the worktree's gitfile still works): git
// lists main and z there. From z's new place, z reads itself and main stays
// main (the admin record took main's entry for z, and a real overlap with
// main read clear).
func TestScan_mainMovedOntoWorktreePath(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	// Detached too: both at one commit, the branch can't tell main from z,
	// and the admin record alone never names main (round 11's mutations).
	for _, detached := range []bool{false, true} {
		t.Run(map[bool]string{false: "branches", true: "both detached"}[detached], func(t *testing.T) {
			base := realDir(t, t.TempDir())
			m, a := filepath.Join(base, "m"), filepath.Join(base, "A")
			if err := os.Mkdir(m, 0o755); err != nil {
				t.Fatal(err)
			}
			gitT(t, m, "init", "-q", "-b", "main")
			gitT(t, m, "config", "user.email", "t@t.test")
			gitT(t, m, "config", "user.name", "t")
			writeT(t, m, "notes.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n")
			gitT(t, m, "add", "-A")
			gitT(t, m, "commit", "-qm", "base")
			zBranch := "z"
			if detached {
				gitT(t, m, "worktree", "add", "-q", "--detach", a, "main")
				gitT(t, m, "checkout", "-q", "--detach")
				zBranch = "HEAD"
			} else {
				gitT(t, m, "worktree", "add", "-q", "-b", "z", a, "main")
			}
			z := a + "2"
			if err := os.Rename(a, z); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(m, a); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(a, m); err != nil {
				t.Fatal(err)
			}
			writeT(t, a, "notes.txt", "1\n2\n3\n4\nmain 5\n6\n7\n8\n9\n")
			writeT(t, z, "notes.txt", "1\n2\n3\n4\nz 5\n6\n7\n8\n9\n")
			ws := scanFrom(t, z)
			if w, ok := windowAt(ws, z); !ok || w.Unread != "" || w.Branch != zBranch {
				t.Errorf("from z's new place, its own window: %+v (listed %v), want read as itself", w, ok)
			}
			read := 0
			for _, w := range ws {
				if w.Worktree == a && w.Unread == "" {
					read++
					if !hasFile(w.Touched, "notes.txt") {
						t.Errorf("from z's new place, the main checkout: %+v, want read, with its edit", w)
					}
				}
			}
			if read != 1 {
				t.Errorf("from z's new place, windows read at the main checkout's path: %d, want 1: %+v", read, ws)
			}
			if code, out := checkFrom(t, z, "notes.txt"); code == 0 {
				t.Errorf("wt check notes.txt from z's new place: exit 0, want main's line 5 to collide:\n%s", out)
			}
		})
	}
}

// sharedPathRepo is a repository with notes.txt and two worktrees for the
// round 11 layouts: x (detached when xDetached, else on branch x) and y on
// branch y.
func sharedPathRepo(t *testing.T, xDetached bool) (root, x, y string) {
	t.Helper()
	root, dirs := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	gitT(t, root, "init", "-q", "-b", "main")
	gitT(t, root, "config", "user.email", "t@t.test")
	gitT(t, root, "config", "user.name", "t")
	writeT(t, root, "notes.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n")
	gitT(t, root, "add", "-A")
	gitT(t, root, "commit", "-qm", "base")
	x, y = filepath.Join(dirs, "x"), filepath.Join(dirs, "y")
	if xDetached {
		gitT(t, root, "worktree", "add", "-q", "--detach", x, "main")
	} else {
		gitT(t, root, "worktree", "add", "-q", "-b", "x", x, "main")
	}
	gitT(t, root, "worktree", "add", "-q", "-b", "y", y, "main")
	return root, x, y
}

// #257 round 11: detached x moved away by hand, y moved onto x's old path
// and repaired there, so git lists both at it. y, read there, is y with no
// claim; x is named as itself (HEAD) and keeps its claim recorded on no
// branch; from x's new place, an overlap with y names y (the claim went to
// y, and x was named as "y").
func TestScan_sharedPathDetachedNonOwner(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	root, x, y := sharedPathRepo(t, true)
	writeT(t, filepath.Join(root, ".git"), "wt-active-work.md", "## #11 eleven\n- Branch: `HEAD`\n- Worktree: `"+x+"`\n")
	if err := os.Rename(x, x+"-new"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(y, x); err != nil {
		t.Fatal(err)
	}
	gitT(t, x, "worktree", "repair")
	writeT(t, x, "notes.txt", "1\n2\n3\n4\ny 5\n6\n7\n8\n9\n")
	writeT(t, x+"-new", "notes.txt", "1\n2\n3\n4\nx 5\n6\n7\n8\n9\n")
	var read, named []collide.Window
	for _, w := range scanFrom(t, root) {
		if w.Worktree != x {
			continue
		}
		if w.Unread == "" {
			read = append(read, w)
		} else {
			named = append(named, w)
		}
	}
	if len(read) != 1 || read[0].Branch != "y" || read[0].Issue != "" {
		t.Errorf("from main, the window read at the shared path: %+v, want y alone, no claim", read)
	}
	if len(named) != 1 || named[0].Branch != "HEAD" || named[0].Issue != "11" {
		t.Errorf("from main, the window named at the shared path: %+v, want the detached x (HEAD) with its claim #11", named)
	}
	if _, out := checkFrom(t, x+"-new", "notes.txt"); !strings.Contains(out, "← y [") || strings.Contains(out, "← #11") {
		t.Errorf("wt check notes.txt from x's new place: want the overlap named as y, never as x's own #11:\n%s", out)
	}
}

// #257 round 11: after round 9's repaired layout (git lists x and y at x's
// old path), y is moved by hand again. From y's new place, its own entry is
// the one taken, never x's, whether the old path is gone or left as an
// empty directory: it keeps its branch and claim, and isn't named to itself.
func TestScan_recordedMatchPrefersOwnEntry(t *testing.T) {
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WT_SKIP_COLLISION", "")
	for _, old := range []string{"gone", "empty"} {
		t.Run(old, func(t *testing.T) {
			root, x, y := sharedPathRepo(t, false)
			writeT(t, filepath.Join(root, ".git"), "wt-active-work.md", "## #11 eleven\n- Branch: `x`\n\n## #22 twentytwo\n- Branch: `y`\n")
			if err := os.Rename(x, x+"-new"); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(y, x); err != nil {
				t.Fatal(err)
			}
			gitT(t, x, "worktree", "repair")
			gone := x + "-gone"
			if err := os.Rename(x, gone); err != nil {
				t.Fatal(err)
			}
			if old == "empty" {
				if err := os.Mkdir(x, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, w := range scanFrom(t, gone) {
				switch {
				case w.Worktree == gone:
					if w.Unread != "" || w.Branch != "y" || w.Issue != "22" {
						t.Errorf("from y's new place, its own window: %+v, want read, branch y, claim #22", w)
					}
				case w.Issue == "22":
					t.Errorf("from y's new place, another window holds y's claim: %+v", w)
				}
			}
		})
	}
}
