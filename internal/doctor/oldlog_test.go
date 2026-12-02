package doctor

import (
	"os"
	"path/filepath"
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
	write("wn", coord.Record{ID: "n1", Kind: coord.KindAnnounce, Window: "/x/wn", Session: "s1", TS: ts, Hold: []string{"merge"}, Issue: 7})
	// "wc.jsonl": only records too old to count.
	write("wc", coord.Record{ID: "w1", Kind: coord.KindAnnounce, Window: "/x/wc", Session: "s1", TS: old, Hold: []string{"merge"}})

	o := oldLog(home, "/x/repo.git", "/x/wa", 0, now)
	if o == nil || o.Path != coord.LogPath(home, "wa") || o.Open != 2 || o.Holds != 1 {
		t.Fatalf("bare repo, wa's old log: %+v, want %s with 2 open, 1 hold", o, coord.LogPath(home, "wa"))
	}
	if line := oldLogLine(o); !strings.Contains(line, o.Path) || !strings.Contains(line, "2 open announcement(s) written from here in the last day") ||
		!strings.Contains(line, "1 with a hold") || !strings.Contains(line, "no longer gate merge-pr") ||
		!strings.Contains(line, "ends a day after they were written") || strings.Contains(line, "cleared") || strings.Contains(line, "—") {
		t.Errorf("oldLogLine = %q", line)
	}
	// Round 2: a worktree whose path ends in a space is stamped without it.
	if o := oldLog(home, "/x/repo.git", "/x/wa ", 0, now); o == nil || o.Open != 2 {
		t.Errorf("wa, its path ending in a space: %+v, want 2 open", o)
	}
	// Round 3: a record mirrored to coord_issue is still read: not counted.
	// Round 4: only one the mirror holds; a stamp alone (a failed post, or no
	// gh to read it with) counts.
	orig := mirroredIDs
	t.Cleanup(func() { mirroredIDs = orig })
	asked := 0
	mirroredIDs = func(issue int) map[string]bool {
		asked++
		if issue != 7 {
			t.Errorf("mirror read for issue %d, want 7", issue)
		}
		return map[string]bool{"m3": true, "n1": true}
	}
	write("wm",
		coord.Record{ID: "m3", Kind: coord.KindAnnounce, Window: "/x/wm", Session: "s1", TS: ts, Hold: []string{"merge"}, Issue: 7},
		coord.Record{ID: "m4", Kind: coord.KindAnnounce, Window: "/x/wm", Session: "s1", TS: ts, Hold: []string{"merge"}},
	)
	if o := oldLog(home, "/x/repo.git", "/x/wm", 7, now); o == nil || o.Open != 1 || o.Holds != 1 {
		t.Errorf("wm with coord_issue 7, one record mirrored there: %+v, want 1 open, 1 hold", o)
	}
	if o := oldLog(home, "/x/repo.git", "/x/wm", 8, now); o == nil || o.Open != 2 {
		t.Errorf("wm with coord_issue 8, its record mirrored to 7: %+v, want 2 open", o)
	}
	if asked != 1 {
		t.Errorf("the mirror was read %d times, want once (only for wm with coord_issue 7)", asked)
	}
	mirroredIDs = func(int) map[string]bool { return nil } // unreadable here
	if o := oldLog(home, "/x/repo.git", "/x/wm", 7, now); o == nil || o.Open != 2 || o.Holds != 2 {
		t.Errorf("wm, the mirror unreadable: %+v, want 2 open, 2 holds (a stamp is no proof)", o)
	}
	mirroredIDs = func(int) map[string]bool { return map[string]bool{"n1": true} } // m3's post failed
	if o := oldLog(home, "/x/repo.git", "/x/wm", 7, now); o == nil || o.Open != 2 {
		t.Errorf("wm, m3 stamped but not in the mirror: %+v, want 2 open", o)
	}
	mirroredIDs = func(int) map[string]bool { return map[string]bool{"m3": true, "n1": true} }
	for _, tc := range []struct{ name, common, root string }{
		{"normal layout: the name never changed", "/x/proj/.git", "/x/wa"},
		{"another repository's log, its pinned window included", "/z/repo.git", "/z/main"},
		{"only records older than a day", "/x/repo.git", "/x/wc"},
		{"no old log", "/x/repo.git", "/x/wb"},
		{"the old name is the new name", "/x/wa.git", "/x/wa"},
		{"no git dir", "", "/x/wa"},
		{"only a mirrored record", "/x/repo.git", "/x/wn"},
	} {
		if o := oldLog(home, tc.common, tc.root, 7, now); o != nil {
			t.Errorf("%s: %+v, want none", tc.name, o)
		}
	}
}

// #262 round 3: on a volume that folds case, the old name and the current
// one can be one file (myapp.jsonl, MyApp.jsonl): that is the current log,
// read by every window, never an old one.
func TestOldLog_caseFoldedNameIsTheCurrentLog(t *testing.T) {
	home := t.TempDir()
	probe := filepath.Join(home, "probe")
	if err := os.WriteFile(probe, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "PROBE")); err != nil {
		t.Skip("the filesystem doesn't fold case")
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	if err := coord.Append(coord.LogPath(home, "myapp"), coord.Record{ID: "h1", Kind: coord.KindAnnounce, Window: "/x/myapp", Session: "s1", TS: ts, Hold: []string{"merge"}}); err != nil {
		t.Fatal(err)
	}
	if o := oldLog(home, "/x/MyApp.git", "/x/myapp", 0, time.Now()); o != nil {
		t.Errorf("MyApp.git's worktree myapp: %+v, want none (myapp.jsonl is MyApp.jsonl here)", o)
	}
}
