package collide

import (
	"os"
	"path/filepath"
	"testing"
)

// #257 review round 6: an entry whose listed path is not this repository's
// work tree (notOurs) is never the current window, even when that path is a
// symlink to it: taken for it, its committed collision went unreported and
// it went unnamed. Control: the same layout without the flag, where the
// symlink spelling still matches, as it always has.
func TestIsSelf_neverANotOursEntry(t *testing.T) {
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, link := filepath.Join(d, "a"), filepath.Join(d, "b")
	if err := os.Mkdir(a, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(a, link); err != nil {
		t.Fatal(err)
	}
	foreign := Window{Worktree: link, Branch: "b", Touched: []string{"notes.txt"}, Unread: "its .git points elsewhere", notOurs: true}
	self := Window{Worktree: a, Branch: "a", Touched: []string{"notes.txt"}}
	ws := []Window{foreign, self}
	if s := SelfFor(ws, a); s.Worktree != a {
		t.Errorf("SelfFor = %+v, want the window at %s, never the notOurs entry", s, a)
	}
	if l := LabelForWorktree(ws, a); l != "a" {
		t.Errorf("LabelForWorktree = %q, want a", l)
	}
	if u := UnreadWindows(ws, a); len(u) != 1 || u[0].Worktree != link {
		t.Errorf("UnreadWindows = %+v, want the notOurs entry named", u)
	}
	if cs := CheckPaths(ws, a, ExactQueries([]string{"notes.txt"})); len(cs) != 1 || cs[0].Window != "b" {
		t.Errorf("CheckPaths = %+v, want the notOurs entry's collision only", cs)
	}
	// Control: without the flag, a symlinked spelling of this worktree is it.
	plain := []Window{{Worktree: link, Branch: "a"}}
	if s := SelfFor(plain, a); s.Worktree != link {
		t.Errorf("control: SelfFor = %+v, want the entry listed by a symlink to %s", s, a)
	}
}
