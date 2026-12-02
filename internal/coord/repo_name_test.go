package coord

import (
	"strings"
	"testing"
	"time"
)

// #262: one log name per repository, the same from each of its worktrees.
// The "<main>/.git" layout keeps the main checkout's name; the others name
// the shared git dir, not the worktree (each worktree had its own log).
func TestRepoName(t *testing.T) {
	for _, tc := range []struct{ common, root, want string }{
		{"/u/e/me/.git", "/u/e/me-worktrees/feat-1", "me"},             // linked worktree: the main checkout
		{"/u/e/me/.git", "/u/e/me", "me"},                              // the main checkout itself
		{"/srv/repos/me.git", "/srv/checkouts/me-co", "me"},            // bare: was "me-co"
		{"/srv/repos/me.git/", "/srv/checkouts/other", "me"},           // a trailing slash
		{"/srv/repos/me.git ", "/srv/checkouts/other", "me"},           // a trailing space
		{"/x/sep.git", "/x/main", "sep"},                               // --separate-git-dir: was "main"
		{"/x/super/.git/modules/sub", "/x/swb", "sub"},                 // a submodule's linked worktree: was "swb"
		{"/x/super/.git/modules/sub", "/x/super/sub", "sub"},           // the submodule's checkout
		{"/x/super/.git/modules/.vim", "/x/super/.vim", "modules-vim"}, // a hidden submodule: its old .vim log moves (doctor names it)
		{"/x/super/.git/modules/vendor/.tool", "/x/s/.tool", "vendor-tool"},
		{"/x/super/.git/worktrees/lane/modules/.vim", "/x/lane/.vim", "modules-vim"}, // a linked superproject worktree's: the same log
		{"/u/.cfg/modules/.vim", "/u/.vim", "modules-vim"},
		{"/x/sup.git/modules/.vim", "/x/sup/.vim", "modules-vim"},
		{"/x/infra/modules/projA/.bare", "/x/infra/modules/projA/main", "projA-bare"}, // two repositories under a modules
		{"/x/infra/modules/projB/.bare", "/x/infra/modules/projB/main", "projB-bare"}, // directory: two logs (round 5)
		{"/x/proj/.bare", "/x/proj/lane", "proj-bare"},                                // a hidden git dir: its directory and its name
		{"/x/proj/.bare/", "/x/proj/lane", "proj-bare"},                               // the same, slash-ended
		{"/home/u/.dotfiles", "/home/u", "u-dotfiles"},                                // two hidden git dirs in one directory
		{"/home/u/.cfg", "/home/u", "u-cfg"},                                          // are two logs (#262 review)
		{"/x/proj/.git.git", "/x/proj/lane", "proj-git"},                              // trimmed to a hidden name
		{"/x/proj/..git", "/x/proj/lane", "proj"},                                     // trimmed to dots only
		{"/x/proj/.git", "/x/proj/lane", "proj"},                                      // a bare repository named .git
		{"/x/gitdirs/myproj", "/x/co", "myproj"},                                      // no .git suffix
		{"", "/x/co", "co"},                                                           // no git dir
	} {
		if got := RepoName(tc.common, tc.root); got != tc.want {
			t.Errorf("RepoName(%q, %q) = %q, want %q", tc.common, tc.root, got, tc.want)
		}
	}
}

// #262: a checkout's old per-worktree log is judged by what is still open
// there from this checkout's window: announcements and holds by any
// session, not the all-cleared ones, not another window's.
func TestOpenFromWindow(t *testing.T) {
	ts := time.Now().UTC().Format(time.RFC3339)
	recs := []Record{
		{ID: "a1", Kind: KindAnnounce, Window: "/x/wa", Session: "s1", TS: ts, Hold: []string{"merge"}},
		{ID: "a2", Kind: KindAnnounce, Window: "/x/wa", Session: "s2", TS: ts},
		{ID: "a3", Kind: KindAnnounce, Window: "/x/wa", Session: "s1", TS: ts},
		{ID: "c3", Kind: KindAllClear, Window: "/x/wa", Session: "s1", TS: ts, AckOf: "a3"},
		{ID: "a4", Kind: KindAnnounce, Window: "/y/other", Session: "s9", TS: ts, Hold: []string{"merge"}},
		{ID: "k1", Kind: KindAck, Window: "/x/wa", Session: "s1", TS: ts, AckOf: "a4"},
	}
	var ids []string
	for _, r := range OpenFromWindow(recs, "/x/wa") {
		ids = append(ids, r.ID)
	}
	if got := strings.Join(ids, ","); got != "a1,a2" {
		t.Errorf("OpenFromWindow = %s, want a1,a2 (a3 cleared, a4 another window's, k1 an ack)", got)
	}
}
