package gitx

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// #257 review round 2: IndexHolds reads the index's listing and never puts
// the names on the command line, where 9,000 long names ran past macOS's
// argument limit, git never started, and a symlinked .git's directory read
// every file as deleted again. 40,000 is past Linux's default too (round 3).
func TestIndexHolds(t *testing.T) {
	dir := gitRepo(t)
	if err := os.MkdirAll(filepath.Join(dir, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"notes.txt", "d/f.txt"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, dir, "add", "-A")
	long := make([]string, 0, 40001)
	for i := range 40000 {
		long = append(long, fmt.Sprintf("%0130d", i))
	}
	for _, tc := range []struct {
		name  string
		names []string
		want  bool
	}{
		{"absent", []string{"x"}, false},
		{"a file", []string{"notes.txt"}, true},
		{"a directory", []string{"d"}, true},
		{"many long names, none listed", long, false},
		{"many long names, one listed", append(long, "notes.txt"), true},
		{"no names", nil, false},
	} {
		if got := IndexHolds(dir, tc.names); got != tc.want {
			t.Errorf("%s: IndexHolds = %v, want %v", tc.name, got, tc.want)
		}
	}
	if IndexHolds(t.TempDir(), []string{"notes.txt"}) {
		t.Error("outside a repository: IndexHolds = true, want false")
	}
}
