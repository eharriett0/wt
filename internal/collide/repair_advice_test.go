package collide

import "testing"

// #261: the repair command in a note names no path (every one-path command
// went wrong in some layout) and is pasteable as one shell line.
func TestRepairAdvice(t *testing.T) {
	if got, want := repairAdvice("/r/main"), " (if worktrees were moved by hand: `git -C /r/main worktree repair <each moved worktree's new path>` records them all; `git worktree prune` before that drops a moved worktree's record)"; got != want {
		t.Errorf("repairAdvice =\n %s\nwant\n %s", got, want)
	}
	if got, want := repairAdvice("/r/my repo"), " (if worktrees were moved by hand: `git -C '/r/my repo' worktree repair <each moved worktree's new path>` records them all; `git worktree prune` before that drops a moved worktree's record)"; got != want {
		t.Errorf("repairAdvice, quoted =\n %s\nwant\n %s", got, want)
	}
	if got, want := repairAdvice(""), " (if worktrees were moved by hand: `git worktree repair <each moved worktree's new path>` records them all; `git worktree prune` before that drops a moved worktree's record)"; got != want {
		t.Errorf("repairAdvice, no main =\n %s\nwant\n %s", got, want)
	}
	for in, want := range map[string]string{"/a/b-c_d.e+f:g@h%i,j=k": "/a/b-c_d.e+f:g@h%i,j=k", "": "''", "/a$b": "'/a$b'", "/a b": "'/a b'"} {
		if got := shellArg(in); got != want {
			t.Errorf("shellArg(%q) = %s, want %s", in, got, want)
		}
	}
}
