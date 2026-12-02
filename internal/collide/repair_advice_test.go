package collide

import "testing"

// #261: the repair command in a note is pasteable as one shell line.
func TestRepairAdvice(t *testing.T) {
	for _, tc := range []struct{ main, here, want string }{
		{"/r/main", "/r/x", ". If it was moved, `git -C /r/main worktree repair <its new path> /r/x` records where it is, and wt then compares it"},
		{"/r/main", "", ". If it was moved, `git -C /r/main worktree repair <its new path>` records where it is, and wt then compares it"},
		{"", "", ". If it was moved, `git worktree repair <its new path>` records where it is, and wt then compares it"},
		{"/r/my repo", "/r/it's", ". If it was moved, `git -C '/r/my repo' worktree repair <its new path> '/r/it'\\''s'` records where it is, and wt then compares it"},
	} {
		if got := repairAdvice(tc.main, tc.here); got != tc.want {
			t.Errorf("repairAdvice(%q, %q) =\n %s\nwant\n %s", tc.main, tc.here, got, tc.want)
		}
	}
	for in, want := range map[string]string{"/a/b-c_d.e+f:g@h%i,j=k": "/a/b-c_d.e+f:g@h%i,j=k", "": "''", "/a$b": "'/a$b'", "/a b": "'/a b'"} {
		if got := shellArg(in); got != want {
			t.Errorf("shellArg(%q) = %s, want %s", in, got, want)
		}
	}
}
