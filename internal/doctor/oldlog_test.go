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
	now := time.Now()
	ts := now.UTC().Format(time.RFC3339)
	old := now.Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	write := func(name string, recs ...coord.Record) {
		for _, r := range recs {
			if err := coord.Append(coord.LogPath(home, name), r); err != nil {
				t.Fatal(err)
			}
		}
	}
	// wa's old log: a hold and a note from here (one session each), one
	// cleared, one two days old, and another window's hold.
	write("wa",
		coord.Record{ID: "a1", Kind: coord.KindAnnounce, Window: "/x/wa", Session: "s1", TS: ts, Hold: []string{"merge"}},
		coord.Record{ID: "a2", Kind: coord.KindAnnounce, Window: "/x/wa", Session: "s2", TS: ts},
		coord.Record{ID: "a3", Kind: coord.KindAnnounce, Window: "/x/wa", Session: "s1", TS: ts},
		coord.Record{ID: "c3", Kind: coord.KindAllClear, Window: "/x/wa", Session: "s1", TS: ts, AckOf: "a3"},
		coord.Record{ID: "a5", Kind: coord.KindAnnounce, Window: "/x/wa", Session: "s1", TS: old, Hold: []string{"merge"}},
		coord.Record{ID: "a4", Kind: coord.KindAnnounce, Window: "/y/main", Session: "s9", TS: ts, Hold: []string{"merge"}},
	)
	// "main.jsonl": another repository's log, nothing from /z/main; one of its
	// sessions pinned WT_WINDOW=lane1, which names no checkout.
	write("main",
		coord.Record{ID: "m1", Kind: coord.KindAnnounce, Window: "/y/main", Session: "s9", TS: ts, Hold: []string{"merge"}},
		coord.Record{ID: "m2", Kind: coord.KindAnnounce, Window: "lane1", Session: "s8", TS: ts, Hold: []string{"merge"}},
	)
	// "wc.jsonl": only records too old to count.
	write("wc", coord.Record{ID: "w1", Kind: coord.KindAnnounce, Window: "/x/wc", Session: "s1", TS: old, Hold: []string{"merge"}})

	o := oldLog(home, "/x/repo.git", "/x/wa", now)
	if o == nil || o.Path != coord.LogPath(home, "wa") || o.Open != 2 || o.Holds != 1 {
		t.Fatalf("bare repo, wa's old log: %+v, want %s with 2 open, 1 hold", o, coord.LogPath(home, "wa"))
	}
	if line := oldLogLine(o); !strings.Contains(line, o.Path) || !strings.Contains(line, "2 open announcement(s) written from here in the last day") ||
		!strings.Contains(line, "1 with a hold") || !strings.Contains(line, "merge-pr") || !strings.Contains(line, "ends once") || strings.Contains(line, "—") {
		t.Errorf("oldLogLine = %q", line)
	}
	for _, tc := range []struct{ name, common, root string }{
		{"normal layout: the name never changed", "/x/proj/.git", "/x/wa"},
		{"another repository's log, its pinned window included", "/z/repo.git", "/z/main"},
		{"only records older than a day", "/x/repo.git", "/x/wc"},
		{"no old log", "/x/repo.git", "/x/wb"},
		{"the old name is the new name", "/x/wa.git", "/x/wa"},
		{"no git dir", "", "/x/wa"},
	} {
		if o := oldLog(home, tc.common, tc.root, now); o != nil {
			t.Errorf("%s: %+v, want none", tc.name, o)
		}
	}
}
