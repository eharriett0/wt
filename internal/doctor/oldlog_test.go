package doctor

import (
	"strings"
	"testing"
	"time"

	"github.com/eharriett0/wt/internal/coord"
)

// #262: before the fix, a bare, --separate-git-dir or submodule-with-worktrees
// repository gave each worktree its own log, named by the worktree. doctor
// names this checkout's old log when it still holds open announcements
// written from here; it never reads another window's records as ours, and
// says nothing where the name never changed.
func TestOldLog(t *testing.T) {
	home := t.TempDir()
	ts := time.Now().UTC().Format(time.RFC3339)
	write := func(name string, recs ...coord.Record) {
		for _, r := range recs {
			if err := coord.Append(coord.LogPath(home, name), r); err != nil {
				t.Fatal(err)
			}
		}
	}
	self := coord.Self{Window: "/x/wa", Session: "s1"}
	// wa's old log: a hold and a note from here (one session each), one
	// cleared, and another window's hold.
	write("wa",
		coord.Record{ID: "a1", Kind: coord.KindAnnounce, Window: "/x/wa", Session: "s1", TS: ts, Hold: []string{"merge"}},
		coord.Record{ID: "a2", Kind: coord.KindAnnounce, Window: "/x/wa", Session: "s2", TS: ts},
		coord.Record{ID: "a3", Kind: coord.KindAnnounce, Window: "/x/wa", Session: "s1", TS: ts},
		coord.Record{ID: "c3", Kind: coord.KindAllClear, Window: "/x/wa", Session: "s1", TS: ts, AckOf: "a3"},
		coord.Record{ID: "a4", Kind: coord.KindAnnounce, Window: "/y/main", Session: "s9", TS: ts, Hold: []string{"merge"}},
	)
	// "main.jsonl": another repository's log, nothing from this checkout.
	write("main", coord.Record{ID: "m1", Kind: coord.KindAnnounce, Window: "/y/main", Session: "s9", TS: ts, Hold: []string{"merge"}})

	o := oldLog(home, "/x/repo.git", "/x/wa", self)
	if o == nil || o.Path != coord.LogPath(home, "wa") || o.Open != 2 || o.Holds != 1 {
		t.Fatalf("bare repo, wa's old log: %+v, want %s with 2 open, 1 hold", o, coord.LogPath(home, "wa"))
	}
	if line := oldLogLine(o); !strings.Contains(line, o.Path) || !strings.Contains(line, "2 open announcement(s)") ||
		!strings.Contains(line, "1 with a hold") || !strings.Contains(line, "merge-pr") || strings.Contains(line, "—") {
		t.Errorf("oldLogLine = %q", line)
	}
	for _, tc := range []struct {
		name         string
		common, root string
		window       string
	}{
		{"normal layout: the name never changed", "/x/proj/.git", "/x/wa", "/x/wa"},
		{"another repository's log: nothing from here", "/x/sep.git", "/x/main", "/x/main"},
		{"nothing open from this window", "/x/repo.git", "/x/wa", "/x/elsewhere"},
		{"no old log", "/x/repo.git", "/x/wb", "/x/wb"},
		{"the old name is the new name", "/x/wa.git", "/x/wa", "/x/wa"},
		{"no git dir", "", "/x/wa", "/x/wa"},
	} {
		if o := oldLog(home, tc.common, tc.root, coord.Self{Window: tc.window, Session: "s1"}); o != nil {
			t.Errorf("%s: %+v, want none", tc.name, o)
		}
	}
}
