package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eharriett0/wt/internal/coord"
)

// #262: every worktree of one repository reads and writes one coordination
// log, whatever the layout: an announcement from one worktree reaches `wt
// inbox` in the other, and the per-turn hook's gate (coordLogExists) finds
// the log there. Before, a bare, --separate-git-dir or submodule-with-
// worktrees repository named the log after each worktree. The normal
// layout's log keeps its name (the main checkout's directory). And from a
// worktree whose old per-worktree log still holds an open hold written from
// it, `wt doctor` names that log, in text and JSON.
func TestCoordLog_oneLogPerRepository(t *testing.T) {
	hermeticGitT(t)
	offlineGH(t)
	for _, k := range []string{"WT_SESSION", "CODEX_SESSION_ID", "WT_WINDOW", "CLAUDE_CODE_EXECPATH", "WT_SKIP_COLLISION"} {
		t.Setenv(k, "")
	}
	t.Setenv("WT_PEERS", "0")
	commit := func(t *testing.T, dir string) {
		gitT(t, dir, "config", "user.email", "t@t.test")
		gitT(t, dir, "config", "user.name", "t")
		writeT(t, dir, "notes.txt", "1\n")
		gitT(t, dir, "add", "-A")
		gitT(t, dir, "commit", "-qm", "base")
	}
	for _, tc := range []struct {
		name    string
		setup   func(t *testing.T, base string) (a, b string)
		logName string
		oldName string // b's log before #262; "" when it never changed
	}{
		{"normal", func(t *testing.T, base string) (string, string) {
			main := filepath.Join(base, "proj")
			gitT(t, base, "init", "-q", "-b", "main", main)
			commit(t, main)
			wb := filepath.Join(base, "wb")
			gitT(t, main, "worktree", "add", "-q", "-b", "wb", wb, "main")
			return main, wb
		}, "proj", ""},
		{"bare", func(t *testing.T, base string) (string, string) {
			src := filepath.Join(base, "src")
			gitT(t, base, "init", "-q", "-b", "main", src)
			commit(t, src)
			bare := filepath.Join(base, "repo.git")
			gitT(t, base, "clone", "-q", "--bare", src, bare)
			wa, wb := filepath.Join(base, "wa"), filepath.Join(base, "wb")
			gitT(t, bare, "worktree", "add", "-q", wa, "main")
			gitT(t, bare, "worktree", "add", "-q", "-b", "wb", wb, "main")
			return wa, wb
		}, "repo", "wb"},
		{"separate git dir", func(t *testing.T, base string) (string, string) {
			work := filepath.Join(base, "main")
			gitT(t, base, "init", "-q", "-b", "main", "--separate-git-dir", filepath.Join(base, "sep.git"), work)
			commit(t, work)
			wb := filepath.Join(base, "wb")
			gitT(t, work, "worktree", "add", "-q", "-b", "wb", wb, "main")
			return work, wb
		}, "sep", "wb"},
		{"submodule with a linked worktree", func(t *testing.T, base string) (string, string) {
			subSrc, super := filepath.Join(base, "subsrc"), filepath.Join(base, "super")
			gitT(t, base, "init", "-q", "-b", "main", subSrc)
			commit(t, subSrc)
			gitT(t, base, "init", "-q", "-b", "main", super)
			gitT(t, super, "config", "user.email", "t@t.test")
			gitT(t, super, "config", "user.name", "t")
			gitT(t, super, "commit", "-q", "--allow-empty", "-m", "super")
			gitT(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subSrc, "sub")
			gitT(t, super, "commit", "-qm", "add sub")
			sub, swb := filepath.Join(super, "sub"), filepath.Join(base, "swb")
			gitT(t, sub, "worktree", "add", "-q", "-b", "swb", swb)
			return sub, swb
		}, "sub", "swb"},
		{"hidden submodule, in a linked superproject worktree too", func(t *testing.T, base string) (string, string) {
			subSrc, super := filepath.Join(base, "vimsrc"), filepath.Join(base, "super")
			gitT(t, base, "init", "-q", "-b", "main", subSrc)
			commit(t, subSrc)
			gitT(t, base, "init", "-q", "-b", "main", super)
			gitT(t, super, "config", "user.email", "t@t.test")
			gitT(t, super, "config", "user.name", "t")
			gitT(t, super, "commit", "-q", "--allow-empty", "-m", "super")
			gitT(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subSrc, ".vim")
			gitT(t, super, "commit", "-qm", "add .vim")
			lane := filepath.Join(base, "lane")
			gitT(t, super, "worktree", "add", "-q", "-b", "lane", lane, "main")
			gitT(t, lane, "-c", "protocol.file.allow=always", "submodule", "update", "-q", "--init")
			return filepath.Join(super, ".vim"), filepath.Join(lane, ".vim")
		}, "modules-vim", ".vim"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			a, b := tc.setup(t, realDir(t, t.TempDir()))
			t.Setenv("CLAUDE_CODE_SESSION_ID", "s-a")
			t.Chdir(a)
			if code := cmdAnnounce([]string{"note from a"}); code != 0 {
				t.Fatalf("announce from %s: exit %d", a, code)
			}
			if _, err := os.Stat(coord.LogPath(home, tc.logName)); err != nil {
				t.Errorf("the log is not %s.jsonl: %v", tc.logName, err)
			}
			t.Setenv("CLAUDE_CODE_SESSION_ID", "s-b")
			t.Chdir(b)
			if !coordLogExists() {
				t.Errorf("coordLogExists from %s: false", b)
			}
			if out, _ := captureOutputForTest(t, func() { cmdInbox(nil) }); !strings.Contains(out, "note from a") {
				t.Errorf("wt inbox in %s doesn't show the announcement from %s:\n%s", b, a, out)
			}
			if tc.oldName == "" {
				return
			}
			// b's old log, as the previous wt wrote it: an open hold from b.
			if err := coord.Append(coord.LogPath(home, tc.oldName), coord.Record{ID: "old1", Kind: coord.KindAnnounce, Window: b, Session: "s-b",
				Repo: tc.oldName, TS: time.Now().UTC().Format(time.RFC3339), Message: "old hold", Hold: []string{"merge"}}); err != nil {
				t.Fatal(err)
			}
			if out, errOut := captureOutputForTest(t, func() { cmdDoctor(nil) }); !strings.Contains(out+errOut, "old coord log "+coord.LogPath(home, tc.oldName)) ||
				!strings.Contains(out+errOut, "1 open announcement(s) written from here in the last day and not read back from the coordination issue, 1 with a hold") {
				t.Errorf("wt doctor in %s doesn't name its old log %s.jsonl:\n%s%s", b, tc.oldName, out, errOut)
			}
			js, _ := captureOutputForTest(t, func() { cmdDoctor([]string{"--json"}) })
			var rep struct {
				Coord struct {
					Path   string `json:"path"`
					OldLog *struct {
						Path  string `json:"path"`
						Open  int    `json:"open_announcements"`
						Holds int    `json:"holds"`
					} `json:"old_log"`
				} `json:"coord"`
			}
			if err := json.Unmarshal([]byte(js), &rep); err != nil {
				t.Fatalf("doctor --json: %v\n%s", err, js)
			}
			if o := rep.Coord.OldLog; o == nil || o.Path != coord.LogPath(home, tc.oldName) || o.Open != 1 || o.Holds != 1 ||
				rep.Coord.Path != coord.LogPath(home, tc.logName) {
				t.Errorf("doctor --json coord: %+v (old %+v), want path %s and old_log %s with 1 open, 1 hold", rep.Coord, o, tc.logName, tc.oldName)
			}
			// A hold stamped for coord_issue but not readable from it (offline gh
			// here: a failed post, or no gh) is lost too: counted (round 4).
			if err := coord.Append(coord.LogPath(home, tc.oldName), coord.Record{ID: "old2", Kind: coord.KindAnnounce, Window: b, Session: "s-b",
				Repo: tc.oldName, TS: time.Now().UTC().Format(time.RFC3339), Message: "mirrored hold", Hold: []string{"merge"}, Issue: 7}); err != nil {
				t.Fatal(err)
			}
			t.Setenv("WT_COORD_ISSUE", "7")
			if out, errOut := captureOutputForTest(t, func() { cmdDoctor(nil) }); !strings.Contains(out+errOut, "2 open announcement(s) written from here in the last day and not read back from the coordination issue, 2 with a hold") {
				t.Errorf("wt doctor in %s with coord_issue 7 and the issue unreadable doesn't count the stamped hold:\n%s%s", b, out, errOut)
			}
			// Once gh reads old2 back from issue 7, it is still read: not counted
			// (round 4), so doctor must pass coord_issue on.
			body, err := json.Marshal(map[string]any{"comments": []map[string]string{{"body": "mirrored\n\n" + coord.MirrorJSONBlock(coord.Record{ID: "old2",
				Kind: coord.KindAnnounce, Window: b, Session: "s-b", Repo: tc.oldName, TS: time.Now().UTC().Format(time.RFC3339), Hold: []string{"merge"}, Issue: 7})}}})
			if err != nil {
				t.Fatal(err)
			}
			mbin := t.TempDir()
			writeT(t, mbin, "comments.json", string(body))
			script := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\nauth) exit 0 ;;\nissue) [ \"$2\" = view ] && cat %q && exit 0 ;;\nesac\nexit 1\n", filepath.Join(mbin, "comments.json"))
			if err := os.WriteFile(filepath.Join(mbin, "gh"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", mbin+string(os.PathListSeparator)+os.Getenv("PATH"))
			if out, errOut := captureOutputForTest(t, func() { cmdDoctor(nil) }); !strings.Contains(out+errOut, "1 open announcement(s) written from here in the last day and not read back from the coordination issue, 1 with a hold") {
				t.Errorf("wt doctor in %s with old2 read back from issue 7 still counts it:\n%s%s", b, out, errOut)
			}
		})
	}
}
