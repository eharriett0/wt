package collide

import "testing"

// #261: the repair commands in a note are pasteable as one shell line.
func TestRepairAdvice(t *testing.T) {
	if got, want := moveAdvice("/r/main", "/r/x"), " (if it was moved, `git -C /r/main worktree repair <its new path> /r/x` records where it is; `git worktree prune` before that removes this checkout's record)"; got != want {
		t.Errorf("moveAdvice =\n %s\nwant\n %s", got, want)
	}
	if got, want := moveAdvice("/r/my repo", "/r/it's"), " (if it was moved, `git -C '/r/my repo' worktree repair <its new path> '/r/it'\\''s'` records where it is; `git worktree prune` before that removes this checkout's record)"; got != want {
		t.Errorf("moveAdvice, quoted =\n %s\nwant\n %s", got, want)
	}
	if got, want := sharedAdvice("/r/main"), " (after a move by hand: `git -C /r/main worktree repair <each moved worktree's new path>` records them)"; got != want {
		t.Errorf("sharedAdvice =\n %s\nwant\n %s", got, want)
	}
	if got, want := sharedAdvice(""), " (after a move by hand: `git worktree repair <each moved worktree's new path>` records them)"; got != want {
		t.Errorf("sharedAdvice, no main =\n %s\nwant\n %s", got, want)
	}
	for in, want := range map[string]string{"/a/b-c_d.e+f:g@h%i,j=k": "/a/b-c_d.e+f:g@h%i,j=k", "": "''", "/a$b": "'/a$b'", "/a b": "'/a b'"} {
		if got := shellArg(in); got != want {
			t.Errorf("shellArg(%q) = %s, want %s", in, got, want)
		}
	}
}
