package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/eharriett0/wt/internal/config"
	"github.com/eharriett0/wt/internal/coord"
	"github.com/eharriett0/wt/internal/hooks"
	"github.com/eharriett0/wt/internal/peers"
)

// #258: the note about a window wt could not read names the live session
// working there: wt can't see that window's edits, so the session there is
// the one to ask. Window wb loses its .git link (unread); a session is live
// in wb, this one in wa. Every surface names it, but the edit hooks only
// when they read the listing for a collision anyway (owner pane: every edit
// paying it while a window stays unread cost ~0.2s an edit). With no
// session credited to wb the note is unchanged, and with wb readable no
// surface runs the listing.
func TestUnreadWindow_namesItsLiveSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}
	hermeticGitT(t)
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	for _, k := range []string{"WT_SKIP_COLLISION", "HOOK_DISABLE_MULTIWINDOW_CHECK", "WT_SESSION", "CODEX_SESSION_ID", "WT_WINDOW", "CLAUDE_CODE_EXECPATH", "WT_PEERS"} {
		t.Setenv(k, "")
	}
	t.Setenv("WT_CLAUDE_HOOK_BLOCK", "0")
	t.Setenv("WT_CODEX_HOOK_BLOCK", "0")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-self")

	root, base := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	gitT(t, root, "init", "-q", "-b", "main")
	gitT(t, root, "config", "user.email", "t@t.test")
	gitT(t, root, "config", "user.name", "t")
	writeT(t, root, "notes.txt", "1\n2\n3\n4\n5\n6\n7\n8\n9\n")
	gitT(t, root, "add", "-A")
	gitT(t, root, "commit", "-qm", "base")
	wa, wb := filepath.Join(base, "wa"), filepath.Join(base, "wb")
	for _, w := range []string{"wa", "wb"} {
		gitT(t, root, "worktree", "add", "-q", "-b", w, filepath.Join(base, w), "main")
	}
	writeT(t, wa, "notes.txt", "1\n2\n3\n4\nA 5\n6\n7\n8\n9\n")

	bin := t.TempDir()
	runs := filepath.Join(bin, "runs")
	listing := func(withB bool) {
		// s-parent is wt's parent process: `wt mcp` under a /clear (#258
		// review), never named however its id reaches wt.
		ps := []map[string]any{{"sessionId": "s-self", "name": "me", "status": "busy", "pid": 13, "cwd": base},
			{"sessionId": "s-parent", "name": "my-parent", "status": "busy", "pid": os.Getppid(), "cwd": base}}
		if withB {
			ps = append(ps, map[string]any{"sessionId": "s-b", "name": "api-worker", "status": "idle", "pid": 11, "cwd": base})
		}
		b, _ := json.Marshal(ps)
		script := "#!/bin/sh\necho \"$*\" >> '" + runs + "'\ncat <<'EOF'\n" + string(b) + "\nEOF\n"
		if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	listing(true)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	origTimeout := peers.Timeout
	peers.Timeout = 30 * time.Second
	t.Cleanup(func() { peers.Timeout = origTimeout })
	ran := func() int {
		b, _ := os.ReadFile(runs)
		return strings.Count(string(b), "\n")
	}
	logPath := filepath.Join(os.Getenv("HOME"), ".wt", "coordination", filepath.Base(root)+".jsonl")
	now := time.Now().UTC().Format(time.RFC3339)
	for _, r := range []coord.Record{
		{ID: "p1", Kind: coord.KindPresence, Window: realPath(wb), Session: "s-b", Repo: "repo", TS: now},
		{ID: "p2", Kind: coord.KindPresence, Window: realPath(wa), Session: "s-self", Repo: "repo", TS: now},
		// This session's latest record is in wb too, and so is the parent's:
		// the "never this session" checks below can fail (#258 review).
		{ID: "p3", Kind: coord.KindPresence, Window: realPath(wb), Session: "s-self", Repo: "repo", TS: time.Now().Add(time.Second).UTC().Format(time.RFC3339)},
		{ID: "p4", Kind: coord.KindPresence, Window: realPath(wb), Session: "s-parent", Repo: "repo", TS: now},
	} {
		if err := coord.Append(logPath, r); err != nil {
			t.Fatal(err)
		}
	}

	claude, _ := json.Marshal(map[string]any{"cwd": wa, "tool_name": "Edit", "tool_input": map[string]string{
		"file_path": filepath.Join(wa, "notes.txt"), "old_string": "A 5\n", "new_string": "AA 5\n"}})
	codex, _ := json.Marshal(map[string]any{"cwd": wa, "tool_name": "apply_patch", "tool_input": map[string]string{
		"command": "*** Begin Patch\n*** Update File: notes.txt\n@@\n-A 5\n+AA 5\n*** End Patch\n"}})
	turn := fmt.Sprintf(`{"cwd":%q,"hook_event_name":"UserPromptSubmit"}`, wa)
	// Every surface that names an unread window, as wa reads them.
	observe := func(t *testing.T) map[string]string {
		t.Helper()
		t.Chdir(wa)
		s := map[string]string{}
		capture := func(name string, f func()) {
			peers.Reset()
			out, errOut := captureOutputForTest(t, f)
			s[name] = out + errOut
		}
		capture("status", func() { cmdStatus(nil) })
		capture("status --json", func() { cmdStatus([]string{"--json"}) })
		capture("status --blocking", func() { cmdStatus([]string{"--blocking"}) })
		capture("check", func() { cmdCheck([]string{"notes.txt"}) })
		capture("check --blocking", func() { cmdCheck([]string{"--blocking", "notes.txt"}) })
		capture("check --json", func() { cmdCheck([]string{"--json", "notes.txt"}) })
		capture("check pkg/new.go", func() { cmdCheck([]string{"pkg/new.go"}) })
		c, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		peers.Reset()
		s["MCP wt_check"], _ = mcpCheck(c, []string{"notes.txt"}, false, false)
		peers.Reset()
		s["MCP wt_check pkg/new.go"], _ = mcpCheck(c, []string{"pkg/new.go"}, false, false)
		peers.Reset()
		s["MCP wt_status"], _ = mcpStatus(c, false)
		peers.Reset()
		s["claude-edit"] = runHookCapture(t, hookClaudeEdit, string(claude))
		peers.Reset()
		s["codex-edit"] = runHookCapture(t, hookCodexEdit, string(codex))
		capture("claude per-turn", func() { withStdinForTest(t, turn, func() { runHook([]string{"claude-context"}) }) })
		capture("codex per-turn", func() { withStdinForTest(t, turn, func() { runHook([]string{"codex-context"}) }) })
		capture("pre-push", func() { prePushRefs(t, wa, "wa", "wa-again") })
		t.Chdir(wa)
		capture("pre-commit", func() { hooks.HookPreCommit(c) })
		return s
	}
	jsonSurfaces := map[string]bool{"status --json": true, "check --json": true, "MCP wt_check": true, "MCP wt_status": true}
	// liveIn reads the live sessions the JSON gives wb, and whether the
	// listing was unknown.
	liveIn := func(name, out string) ([]LiveSession, bool) {
		var v struct {
			Windows       []StatusWindow `json:"windows"`
			UnreadWindows []UnreadWindow `json:"unread_windows"`
		}
		if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &v); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		for _, w := range v.Windows {
			if w.Worktree == wb {
				return w.Live, w.LiveUnknown
			}
		}
		for _, w := range v.UnreadWindows {
			if w.Worktree == wb {
				return w.Live, w.LiveUnknown
			}
		}
		t.Fatalf("%s: wb isn't listed unread:\n%s", name, out)
		return nil, false
	}
	const named = "(live: `api-worker`, idle; coordinate with SendMessage)"

	if err := os.Remove(filepath.Join(wb, ".git")); err != nil {
		t.Fatal(err)
	}
	editHooks := map[string]bool{"claude-edit": true, "codex-edit": true}
	named1 := observe(t)
	for name, out := range named1 {
		switch {
		case editHooks[name]: // no collision: named as before, no listing
			if !strings.Contains(out, "window wb could not be read") || strings.Contains(out, "live:") {
				t.Errorf("%s with no collision: want wb named unread, no session:\n%s", name, out)
			}
		case jsonSurfaces[name]:
			if l, unknown := liveIn(name, out); len(l) != 1 || l[0].Name != "api-worker" || l[0].Status != "idle" || l[0].Session != "s-b" || unknown {
				t.Errorf("%s: wb's live sessions %+v (unknown %v), want api-worker (idle, s-b), known", name, l, unknown)
			}
		case !strings.Contains(out, "wb "+named) && !strings.Contains(out, "wb"+named):
			t.Errorf("%s doesn't name wb's live session:\n%s", name, out)
		}
		if strings.Contains(out, "`me`") || strings.Contains(out, "my-parent") || strings.Contains(out, `"me"`) {
			t.Errorf("%s names this session or its parent:\n%s", name, out)
		}
	}
	// The UNREAD line too.
	if st := named1["status"]; !strings.Contains(st, "⚠ UNREAD: ") || !strings.Contains(st, "its uncommitted edits are not compared "+named) {
		t.Errorf("wt status's UNREAD line doesn't name wb's live session:\n%s", st)
	}
	// The edit hooks with no collision run no listing, and name no session:
	// with no other window on the file, and with one whose disjoint edit the
	// hooks re-grade and drop (an entry, but no collision).
	for _, disjoint := range []bool{false, true} {
		wd := filepath.Join(base, "wd")
		if disjoint {
			gitT(t, root, "worktree", "add", "-q", "-b", "wd", wd, "main")
			writeT(t, wd, "notes.txt", "1\n2\n3\n4\n5\n6\n7\n8\nD 9\n")
		}
		t.Chdir(wa)
		for name, payload := range map[string][]byte{"claude-edit": claude, "codex-edit": codex} {
			hook := hookCodexEdit
			if name == "claude-edit" {
				hook = hookClaudeEdit
			}
			peers.Reset()
			before := ran()
			out := runHookCapture(t, hook, string(payload))
			if n := ran() - before; n != 0 || strings.Contains(out, "live:") || !strings.Contains(out, "window wb could not be read") {
				t.Errorf("%s with no collision (disjoint window %v): ran the listing %d time(s), want none; want wb named unread, no session:\n%s", name, disjoint, n, out)
			}
		}
		if disjoint {
			gitT(t, root, "worktree", "remove", "--force", wd)
		}
	}
	// With a collision the edit hooks read the listing anyway, and name wb's
	// session too: wc edits wa's line 5.
	wc := filepath.Join(base, "wc")
	gitT(t, root, "worktree", "add", "-q", "-b", "wc", wc, "main")
	writeT(t, wc, "notes.txt", "1\n2\n3\n4\nC 5\n6\n7\n8\n9\n")
	t.Chdir(wa)
	for name, payload := range map[string][]byte{"claude-edit": claude, "codex-edit": codex} {
		hook := hookCodexEdit
		if name == "claude-edit" {
			hook = hookClaudeEdit
		}
		peers.Reset()
		if out := runHookCapture(t, hook, string(payload)); !strings.Contains(out, "wb "+named) {
			t.Errorf("%s with a collision doesn't name wb's live session:\n%s", name, out)
		}
	}
	gitT(t, root, "worktree", "remove", "--force", wc)

	// No session in wb: the note is as before.
	listing(false)
	for name, out := range observe(t) {
		if jsonSurfaces[name] {
			if l, unknown := liveIn(name, out); len(l) != 0 || unknown {
				t.Errorf("control, %s: wb's live sessions %+v (unknown %v), want none, known", name, l, unknown)
			}
			continue
		}
		if strings.Contains(out, "live:") {
			t.Errorf("control, %s names a session:\n%s", name, out)
		}
		if !strings.Contains(out, "window wb could not be read (") && !strings.Contains(out, "wb at "+wb) {
			t.Errorf("control, %s doesn't name wb as before:\n%s", name, out)
		}
	}

	// The log unreadable, the listing fine: unknown too (#258 round 3).
	if os.Geteuid() != 0 {
		if err := os.Chmod(logPath, 0); err != nil {
			t.Fatal(err)
		}
		for name, out := range observe(t) {
			if jsonSurfaces[name] {
				if l, unknown := liveIn(name, out); len(l) != 0 || !unknown {
					t.Errorf("log unreadable, %s: wb's live sessions %+v (unknown %v), want none, unknown", name, l, unknown)
				}
			}
		}
		if err := os.Chmod(logPath, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// The listing off: no session named, and the JSON says it is unknown,
	// never "nobody there" (#258 review).
	t.Setenv("WT_PEERS", "0")
	for name, out := range observe(t) {
		if jsonSurfaces[name] {
			if l, unknown := liveIn(name, out); len(l) != 0 || !unknown {
				t.Errorf("WT_PEERS=0, %s: wb's live sessions %+v (unknown %v), want none, unknown", name, l, unknown)
			}
		} else if strings.Contains(out, "live:") {
			t.Errorf("WT_PEERS=0, %s names a session:\n%s", name, out)
		}
	}
	t.Setenv("WT_PEERS", "")

	// wb readable again: no window is unread, and nothing runs the listing.
	writeT(t, wb, ".git", "gitdir: "+filepath.Join(root, ".git", "worktrees", "wb")+"\n")
	listing(true)
	before := ran()
	for name, out := range observe(t) {
		if strings.Contains(out, "could not be read") {
			t.Errorf("wb readable, %s still names it unread:\n%s", name, out)
		}
	}
	if n := ran() - before; n != 0 {
		t.Errorf("no window unread and no collision, the listing ran %d time(s), want none", n)
	}
}

// #258 review: git lists the main checkout and worktree z at one path (z's
// directory deleted, the main checkout moved there), and z is unread there
// with its path another checkout's. A session working at that path works in
// the main checkout: never named for z, in the note or the JSON.
func TestUnreadWindow_notOursNamesNoSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}
	hermeticGitT(t)
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	for _, k := range []string{"WT_SKIP_COLLISION", "WT_SESSION", "CODEX_SESSION_ID", "WT_WINDOW", "CLAUDE_CODE_EXECPATH", "WT_PEERS"} {
		t.Setenv(k, "")
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-self")
	base := realDir(t, t.TempDir())
	m, a, w := filepath.Join(base, "m"), filepath.Join(base, "A"), filepath.Join(base, "w")
	if err := os.Mkdir(m, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, m, "init", "-q", "-b", "main")
	gitT(t, m, "config", "user.email", "t@t.test")
	gitT(t, m, "config", "user.name", "t")
	writeT(t, m, "notes.txt", "1\n2\n3\n")
	writeT(t, m, "other.txt", "x\n")
	gitT(t, m, "add", "-A")
	gitT(t, m, "commit", "-qm", "base")
	gitT(t, m, "worktree", "add", "-q", "-b", "z", a, "main")
	gitT(t, m, "worktree", "add", "-q", "-b", "w", w, "main")
	if err := os.RemoveAll(a); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(m, a); err != nil {
		t.Fatal(err)
	}
	writeT(t, w, ".git", "gitdir: "+filepath.Join(a, ".git", "worktrees", "w")+"\n")
	bin := t.TempDir()
	b, _ := json.Marshal([]map[string]any{{"sessionId": "s-main", "name": "main-worker", "status": "idle", "pid": 11, "cwd": base}})
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\ncat <<'EOF'\n"+string(b)+"\nEOF\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	origTimeout := peers.Timeout
	peers.Timeout = 30 * time.Second
	t.Cleanup(func() { peers.Timeout = origTimeout })
	if err := coord.Append(filepath.Join(os.Getenv("HOME"), ".wt", "coordination", filepath.Base(a)+".jsonl"),
		coord.Record{ID: "p1", Kind: coord.KindPresence, Window: realPath(a), Session: "s-main", Repo: "repo", TS: time.Now().UTC().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	t.Chdir(w)
	peers.Reset()
	if out, errOut := captureOutputForTest(t, func() { cmdStatus(nil) }); strings.Contains(out+errOut, "main-worker") {
		t.Errorf("wt status names main-worker for z (its UNREAD line or the note):\n%s%s", out, errOut)
	}
	peers.Reset()
	out, errOut := captureOutputForTest(t, func() { cmdCheck([]string{"other.txt"}) })
	if !strings.Contains(out+errOut, "window z could not be read") || strings.Contains(out+errOut, "main-worker") {
		t.Errorf("wt check: want z named unread with no session (main-worker works in the main checkout):\n%s%s", out, errOut)
	}
	for _, args := range [][]string{{"--json", "other.txt"}, nil} {
		peers.Reset()
		var js string
		if args == nil {
			js, _ = captureOutputForTest(t, func() { cmdStatus([]string{"--json"}) })
		} else {
			js, _ = captureOutputForTest(t, func() { cmdCheck(args) })
		}
		if strings.Contains(js, "main-worker") {
			t.Errorf("JSON (%v) names main-worker for z:\n%s", args, js)
		}
		// Whose session works there is unknown, never "nobody there"
		// (#258 round 3).
		var v struct {
			Windows       []StatusWindow `json:"windows"`
			UnreadWindows []UnreadWindow `json:"unread_windows"`
		}
		if err := json.Unmarshal([]byte(js), &v); err != nil {
			t.Fatalf("JSON (%v): %v\n%s", args, err, js)
		}
		unknown := false
		for _, w := range v.Windows {
			if w.Branch == "z" {
				unknown = w.LiveUnknown
			}
		}
		for _, w := range v.UnreadWindows {
			if w.Window == "z" {
				unknown = w.LiveUnknown
			}
		}
		if !unknown {
			t.Errorf("JSON (%v): z has no live_unknown:\n%s", args, js)
		}
	}
}

// #258 round 3: git lists worktrees x and y at one path that has no .git
// (y's admin record pointed at x's path, both checkouts gone but x's empty
// directory). Both are unread there, and whose session works at that path
// can't be told: no session is named for either, and the JSON says unknown.
func TestUnreadWindow_sharedPathNamesNoSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}
	hermeticGitT(t)
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	for _, k := range []string{"WT_SKIP_COLLISION", "WT_SESSION", "CODEX_SESSION_ID", "WT_WINDOW", "CLAUDE_CODE_EXECPATH", "WT_PEERS"} {
		t.Setenv(k, "")
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-self")
	root, dirs := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	gitT(t, root, "init", "-q", "-b", "main")
	gitT(t, root, "config", "user.email", "t@t.test")
	gitT(t, root, "config", "user.name", "t")
	writeT(t, root, "notes.txt", "1\n2\n3\n")
	gitT(t, root, "add", "-A")
	gitT(t, root, "commit", "-qm", "base")
	x, y := filepath.Join(dirs, "x"), filepath.Join(dirs, "y")
	for _, n := range []string{"x", "y"} {
		gitT(t, root, "worktree", "add", "-q", "-b", n, filepath.Join(dirs, n), "main")
	}
	writeT(t, filepath.Join(root, ".git", "worktrees", "y"), "gitdir", filepath.Join(x, ".git")+"\n")
	if err := os.RemoveAll(y); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(x, ".git")); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	b, _ := json.Marshal([]map[string]any{{"sessionId": "s-x", "name": "x-worker", "status": "idle", "pid": 11, "cwd": dirs}})
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\ncat <<'EOF'\n"+string(b)+"\nEOF\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	origTimeout := peers.Timeout
	peers.Timeout = 30 * time.Second
	t.Cleanup(func() { peers.Timeout = origTimeout })
	if err := coord.Append(filepath.Join(os.Getenv("HOME"), ".wt", "coordination", filepath.Base(root)+".jsonl"),
		coord.Record{ID: "p1", Kind: coord.KindPresence, Window: realPath(x), Session: "s-x", Repo: "repo", TS: time.Now().UTC().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if !listedAs(t, root, x) {
		t.Fatal("precondition: git lists the shared path")
	}
	t.Chdir(root)
	peers.Reset()
	if out, errOut := captureOutputForTest(t, func() { cmdStatus(nil) }); strings.Contains(out+errOut, "x-worker") || !strings.Contains(out+errOut, "could not be read") {
		t.Errorf("wt status: want x and y named unread, no session:\n%s%s", out, errOut)
	}
	peers.Reset()
	js, _ := captureOutputForTest(t, func() { cmdCheck([]string{"--json", "notes.txt"}) })
	var v struct {
		UnreadWindows []UnreadWindow `json:"unread_windows"`
	}
	if err := json.Unmarshal([]byte(js), &v); err != nil {
		t.Fatalf("check --json: %v\n%s", err, js)
	}
	if len(v.UnreadWindows) != 2 {
		t.Fatalf("check --json: %d unread windows, want x and y:\n%s", len(v.UnreadWindows), js)
	}
	for _, w := range v.UnreadWindows {
		if len(w.Live) != 0 || !w.LiveUnknown {
			t.Errorf("check --json, %s at the shared path: live %+v (unknown %v), want none, unknown", w.Window, w.Live, w.LiveUnknown)
		}
	}
}

// liveFixture puts a fake `claude` listing on PATH (one session, live) and
// credits it to window by a presence record in root's coordination log.
func liveFixture(t *testing.T, root, window, session, name string) {
	t.Helper()
	bin := t.TempDir()
	b, _ := json.Marshal([]map[string]any{{"sessionId": session, "name": name, "status": "idle", "pid": 11, "cwd": filepath.Dir(window)}})
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\ncat <<'EOF'\n"+string(b)+"\nEOF\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	origTimeout := peers.Timeout
	peers.Timeout = 30 * time.Second
	t.Cleanup(func() { peers.Timeout = origTimeout })
	if err := coord.Append(filepath.Join(os.Getenv("HOME"), ".wt", "coordination", filepath.Base(root)+".jsonl"),
		coord.Record{ID: "p1", Kind: coord.KindPresence, Window: realPath(window), Session: session, Repo: "repo", TS: time.Now().UTC().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
}

// unreadLiveJSON is `wt check --json`'s unread windows, by window label.
func unreadLiveJSON(t *testing.T, path string) map[string]UnreadWindow {
	t.Helper()
	peers.Reset()
	js, _ := captureOutputForTest(t, func() { cmdCheck([]string{"--json", path}) })
	var v struct {
		UnreadWindows []UnreadWindow `json:"unread_windows"`
	}
	if err := json.Unmarshal([]byte(js), &v); err != nil {
		t.Fatalf("check --json: %v\n%s", err, js)
	}
	out := map[string]UnreadWindow{}
	for _, w := range v.UnreadWindows {
		out[w.Window] = w
	}
	return out
}

// #258 round 4: whose session works at a directory is decided by the
// directory, not its spelling, and only windows of ours count. wc's path is
// a symlink to its sibling wb, both unread (their .git gone): one directory,
// two windows, so neither is named. And a window that owns its path keeps
// its session's name when git also lists a sibling there that is not ours.
func TestUnreadWindow_sharedDirIsDecidedByDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}
	hermeticGitT(t)
	offlineGH(t)
	for _, k := range []string{"WT_SKIP_COLLISION", "WT_SESSION", "CODEX_SESSION_ID", "WT_WINDOW", "CLAUDE_CODE_EXECPATH", "WT_PEERS"} {
		t.Setenv(k, "")
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-self")
	repo := func(t *testing.T) (root, dirs string) {
		t.Setenv("HOME", t.TempDir())
		root, dirs = realDir(t, t.TempDir()), realDir(t, t.TempDir())
		gitT(t, root, "init", "-q", "-b", "main")
		gitT(t, root, "config", "user.email", "t@t.test")
		gitT(t, root, "config", "user.name", "t")
		writeT(t, root, "notes.txt", "1\n2\n3\n")
		gitT(t, root, "add", "-A")
		gitT(t, root, "commit", "-qm", "base")
		for _, n := range []string{"x", "y"} {
			gitT(t, root, "worktree", "add", "-q", "-b", n, filepath.Join(dirs, n), "main")
		}
		return root, dirs
	}
	t.Run("symlinked twin", func(t *testing.T) {
		root, dirs := repo(t)
		x, y := filepath.Join(dirs, "x"), filepath.Join(dirs, "y")
		if err := os.Remove(filepath.Join(x, ".git")); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(y); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(x, y); err != nil {
			t.Fatal(err)
		}
		liveFixture(t, root, x, "s-x", "x-worker")
		t.Chdir(root)
		got := unreadLiveJSON(t, "notes.txt")
		for _, n := range []string{"x", "y"} {
			if w, ok := got[n]; !ok || len(w.Live) != 0 || !w.LiveUnknown {
				t.Errorf("%s, one directory with its twin: %+v (listed %v), want no session, unknown", n, w, ok)
			}
		}
		peers.Reset()
		if out, errOut := captureOutputForTest(t, func() { cmdStatus(nil) }); strings.Contains(out+errOut, "x-worker") {
			t.Errorf("wt status names x-worker for a directory two windows share:\n%s%s", out, errOut)
		}
	})
	t.Run("owner keeps its name", func(t *testing.T) {
		root, dirs := repo(t)
		x, y := filepath.Join(dirs, "x"), filepath.Join(dirs, "y")
		// git lists y at x's path too (its admin record points there), and
		// x's .git leads to x: y is not ours there. x is unread (its index
		// broken), and its session is named.
		writeT(t, filepath.Join(root, ".git", "worktrees", "y"), "gitdir", filepath.Join(x, ".git")+"\n")
		if err := os.RemoveAll(y); err != nil {
			t.Fatal(err)
		}
		writeT(t, filepath.Join(root, ".git", "worktrees", "x"), "index", "not an index\n")
		liveFixture(t, root, x, "s-x", "x-worker")
		t.Chdir(root)
		got := unreadLiveJSON(t, "notes.txt")
		if w, ok := got["x"]; !ok || len(w.Live) != 1 || w.Live[0].Name != "x-worker" || w.LiveUnknown {
			t.Errorf("x, the owner of its path: %+v (listed %v), want x-worker named", w, ok)
		}
		if w, ok := got["y"]; ok && len(w.Live) != 0 {
			t.Errorf("y, not ours at x's path: %+v, want no session", w)
		}
	})
}

// #258 round 5: a listing that reads fine and lists nobody is known: no
// live, and no live_unknown either (that is for what can't be read).
func TestUnreadWindow_emptyListingIsKnown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}
	hermeticGitT(t)
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	for _, k := range []string{"WT_SKIP_COLLISION", "WT_SESSION", "CODEX_SESSION_ID", "WT_WINDOW", "CLAUDE_CODE_EXECPATH", "WT_PEERS"} {
		t.Setenv(k, "")
	}
	root, dirs := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	gitT(t, root, "init", "-q", "-b", "main")
	gitT(t, root, "config", "user.email", "t@t.test")
	gitT(t, root, "config", "user.name", "t")
	writeT(t, root, "notes.txt", "1\n2\n3\n")
	gitT(t, root, "add", "-A")
	gitT(t, root, "commit", "-qm", "base")
	x := filepath.Join(dirs, "x")
	gitT(t, root, "worktree", "add", "-q", "-b", "x", x, "main")
	if err := os.Remove(filepath.Join(x, ".git")); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\necho '[]'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	origTimeout := peers.Timeout
	peers.Timeout = 30 * time.Second
	t.Cleanup(func() { peers.Timeout = origTimeout })
	t.Chdir(root)
	if w, ok := unreadLiveJSON(t, "notes.txt")["x"]; !ok || len(w.Live) != 0 || w.LiveUnknown {
		t.Errorf("x with an empty listing: %+v (listed %v), want unread, no session, known", w, ok)
	}
}

// foldsCaseAt reports whether dir's filesystem opens a name under another
// case (APFS's default), probed on dir itself.
func foldsCaseAt(t *testing.T, dir string) bool {
	t.Helper()
	up := filepath.Join(filepath.Dir(dir), strings.ToUpper(filepath.Base(dir)))
	if up == dir {
		return false
	}
	a, errA := os.Stat(dir)
	b, errB := os.Stat(up)
	return errA == nil && errB == nil && os.SameFile(a, b)
}

// #258 rounds 6-7: a window's key is its directory's identity: a symlink,
// another case and another Unicode normalization of one directory are one
// key wherever the filesystem opens them as that directory, and never
// elsewhere; a missing tail keeps its spelling.
func TestWindowKey(t *testing.T) {
	base := realDir(t, t.TempDir())
	abc := filepath.Join(base, "abc")
	nfd := filepath.Join(base, "cafe\u0301") // "café", decomposed
	for _, d := range []string{filepath.Join(abc, "inner"), nfd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(abc, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	same := func(a, b string) bool {
		fa, ea := os.Stat(a)
		fb, eb := os.Stat(b)
		return ea == nil && eb == nil && os.SameFile(fa, fb)
	}
	key := newWindowKeyer()
	for _, tc := range []struct{ name, a, b string }{
		{"a symlink", filepath.Join(base, "link", "inner"), filepath.Join(abc, "inner")},
		{"another case", filepath.Join(base, "ABC", "Inner"), filepath.Join(abc, "inner")},
		{"another normalization", filepath.Join(base, "caf\u00e9"), nfd},
	} {
		if got, want := key(tc.a) == key(tc.b), same(tc.a, tc.b); got != want {
			t.Errorf("%s: %q and %q one key: %v, want %v (one directory: %v)", tc.name, tc.a, tc.b, got, want, want)
		}
	}
	if key(filepath.Join(abc, "gone", "x")) == key(filepath.Join(abc, "gone", "y")) || key(filepath.Join(abc, "gone")) == key(abc) {
		t.Error("missing tails: distinct names share a key")
	}
	if key(abc) == key(nfd) {
		t.Error("two directories share a key")
	}
}

// #258 round 8: the sessions of one directory recorded under two spellings
// are listed in session order whatever order the map gives them. Round 11:
// a window that is no absolute path is never keyed; its sessions go under
// unplacedKey.
func TestByDirectory(t *testing.T) {
	fold := func(p string) string { return strings.ToLower(p) }
	for i := 0; i < 50; i++ {
		by := byDirectory(map[string][]peers.Peer{
			"/r/wb": {{SessionID: "s-b"}},
			"/r/WB": {{SessionID: "s-c"}},
			"/r/Wb": {{SessionID: "s-a"}, {SessionID: "s-d"}},
			"/r/wc": {{SessionID: "s-e"}},
			"lane":  {{SessionID: "s-f"}},
		}, func(p string) string {
			if !filepath.IsAbs(p) {
				t.Fatalf("keyed %q, no absolute path", p)
			}
			return fold(p)
		})
		var ids []string
		for _, p := range by["/r/wb"] {
			ids = append(ids, p.SessionID)
		}
		if got := strings.Join(ids, ","); got != "s-a,s-b,s-c,s-d" || len(by) != 3 || len(by[unplacedKey]) != 1 {
			t.Fatalf("run %d: /r/wb's sessions %s, %d keys, unplaced %v; want s-a,s-b,s-c,s-d, 3 keys, s-f unplaced", i, got, len(by), by[unplacedKey])
		}
	}
}

// #258 rounds 6-7: on a volume that folds case, git lists a worktree in the
// case it was added with while a session records the directory's on-disk
// case. One window: its session is named. And two windows git lists at one
// directory under two spellings, none read there, are one directory: neither
// is named, both unknown.
func TestUnreadWindow_caseSpellingsAreOneDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}
	hermeticGitT(t)
	offlineGH(t)
	for _, k := range []string{"WT_SKIP_COLLISION", "WT_SESSION", "CODEX_SESSION_ID", "WT_WINDOW", "CLAUDE_CODE_EXECPATH", "WT_PEERS"} {
		t.Setenv(k, "")
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-self")
	setup := func(t *testing.T) (root, disk string) {
		t.Setenv("HOME", t.TempDir())
		root = realDir(t, t.TempDir())
		disk = filepath.Join(realDir(t, t.TempDir()), "w")
		if err := os.Mkdir(disk, 0o755); err != nil {
			t.Fatal(err)
		}
		if !foldsCaseAt(t, disk) {
			t.Skip("the filesystem doesn't fold case")
		}
		gitT(t, root, "init", "-q", "-b", "main")
		gitT(t, root, "config", "user.email", "t@t.test")
		gitT(t, root, "config", "user.name", "t")
		writeT(t, root, "notes.txt", "1\n2\n3\n")
		gitT(t, root, "add", "-A")
		gitT(t, root, "commit", "-qm", "base")
		return root, disk
	}
	t.Run("listed in another case", func(t *testing.T) {
		root, disk := setup(t)
		listed := filepath.Join(filepath.Dir(disk), "W", "wb2")
		gitT(t, root, "worktree", "add", "-q", "-b", "wb2", listed, "main")
		if !listedAs(t, root, listed) {
			t.Fatal("precondition: git lists the worktree as it was spelled")
		}
		if err := os.Remove(filepath.Join(listed, ".git")); err != nil {
			t.Fatal(err)
		}
		liveFixture(t, root, filepath.Join(disk, "wb2"), "s-b2", "wb2-worker")
		t.Chdir(root)
		if w, ok := unreadLiveJSON(t, "notes.txt")["wb2"]; !ok || len(w.Live) != 1 || w.Live[0].Name != "wb2-worker" || w.LiveUnknown {
			t.Errorf("wb2, listed in another case than its record: %+v (listed %v), want wb2-worker named", w, ok)
		}
	})
	t.Run("decomposed on disk", func(t *testing.T) {
		root, disk := setup(t)
		nfd := filepath.Join(disk, "cafe\u0301") // as the disk spells it (HFS+, Finder)
		if err := os.Mkdir(nfd, 0o755); err != nil {
			t.Fatal(err)
		}
		nfc := filepath.Join(disk, "caf\u00e9")
		if a, errA := os.Stat(nfd); errA != nil {
			t.Fatal(errA)
		} else if b, errB := os.Stat(nfc); errB != nil || !os.SameFile(a, b) {
			t.Skip("the filesystem doesn't open one normalization as the other")
		}
		listed := filepath.Join(nfc, "wb3") // as typed: git lists it precomposed
		gitT(t, root, "worktree", "add", "-q", "-b", "wb3", listed, "main")
		if err := os.Remove(filepath.Join(listed, ".git")); err != nil {
			t.Fatal(err)
		}
		liveFixture(t, root, filepath.Join(nfd, "wb3"), "s-b3", "wb3-worker")
		t.Chdir(root)
		if w, ok := unreadLiveJSON(t, "notes.txt")["wb3"]; !ok || len(w.Live) != 1 || w.Live[0].Name != "wb3-worker" || w.LiveUnknown {
			t.Errorf("wb3, its record spelled decomposed: %+v (listed %v), want wb3-worker named", w, ok)
		}
	})
	t.Run("case twin", func(t *testing.T) {
		root, disk := setup(t)
		x := filepath.Join(disk, "x")
		for _, n := range []string{"x", "y"} {
			gitT(t, root, "worktree", "add", "-q", "-b", n, filepath.Join(disk, n), "main")
		}
		// git lists y at x's directory, spelled in another case.
		twin := filepath.Join(filepath.Dir(disk), "W", "x")
		writeT(t, filepath.Join(root, ".git", "worktrees", "y"), "gitdir", filepath.Join(twin, ".git")+"\n")
		if err := os.RemoveAll(filepath.Join(disk, "y")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(x, ".git")); err != nil {
			t.Fatal(err)
		}
		liveFixture(t, root, x, "s-x", "x-worker")
		t.Chdir(root)
		got := unreadLiveJSON(t, "notes.txt")
		for _, n := range []string{"x", "y"} {
			if w, ok := got[n]; !ok || len(w.Live) != 0 || !w.LiveUnknown {
				t.Errorf("%s, one directory with its case twin: %+v (listed %v), want no session, unknown", n, w, ok)
			}
		}
	})
}

// #258 round 8: a window whose directory is missing (a locked worktree on an
// unmounted volume) has no identity to match a record by. A record naming
// it as git lists it names its session; one spelling it another way (git's
// toplevel carries the case on disk) leaves it unknown, never "nobody
// there"; with no session credited anywhere, nobody is there.
func TestUnreadWindow_missingDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}
	hermeticGitT(t)
	offlineGH(t)
	for _, k := range []string{"WT_SKIP_COLLISION", "WT_SESSION", "CODEX_SESSION_ID", "WT_WINDOW", "CLAUDE_CODE_EXECPATH", "WT_PEERS"} {
		t.Setenv(k, "")
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-self")
	setup := func(t *testing.T) (root, wv string) {
		t.Setenv("HOME", t.TempDir())
		root, dirs := realDir(t, t.TempDir()), realDir(t, t.TempDir())
		gitT(t, root, "init", "-q", "-b", "main")
		gitT(t, root, "config", "user.email", "t@t.test")
		gitT(t, root, "config", "user.name", "t")
		writeT(t, root, "notes.txt", "1\n2\n3\n")
		gitT(t, root, "add", "-A")
		gitT(t, root, "commit", "-qm", "base")
		wv = filepath.Join(dirs, "wv")
		gitT(t, root, "worktree", "add", "-q", "-b", "wv", wv, "main")
		gitT(t, root, "worktree", "lock", wv)
		if err := os.Rename(wv, filepath.Join(dirs, "unmounted")); err != nil {
			t.Fatal(err)
		}
		return root, wv
	}
	t.Run("recorded as listed", func(t *testing.T) {
		root, wv := setup(t)
		liveFixture(t, root, wv, "s-v", "vol-worker")
		t.Chdir(root)
		if w, ok := unreadLiveJSON(t, "notes.txt")["wv"]; !ok || len(w.Live) != 1 || w.Live[0].Name != "vol-worker" || w.LiveUnknown {
			t.Errorf("wv, missing, its record spelled as listed: %+v (listed %v), want vol-worker named", w, ok)
		}
	})
	t.Run("recorded in another spelling", func(t *testing.T) {
		root, wv := setup(t)
		liveFixture(t, root, filepath.Join(filepath.Dir(wv), "WV"), "s-v", "vol-worker")
		t.Chdir(root)
		if w, ok := unreadLiveJSON(t, "notes.txt")["wv"]; !ok || len(w.Live) != 0 || !w.LiveUnknown {
			t.Errorf("wv, missing, its record in another case: %+v (listed %v), want no session, unknown", w, ok)
		}
	})
	// gitEntryAt alone makes this window unknown; this pins that the pinned
	// session is kept (round 9 dropped it). The rule itself, for a window
	// whose .git is there: TestUnreadWindow_noGitEntryIsUnknown.
	t.Run("a session pinned to no directory", func(t *testing.T) {
		root, _ := setup(t)
		liveFixture(t, root, "lane-v", "s-v", "vol-worker") // WT_WINDOW=lane-v: no path
		t.Chdir(root)
		if w, ok := unreadLiveJSON(t, "notes.txt")["wv"]; !ok || len(w.Live) != 0 || !w.LiveUnknown {
			t.Errorf("wv, missing, a live session placed nowhere: %+v (listed %v), want no session, unknown", w, ok)
		}
	})
	t.Run("nobody credited", func(t *testing.T) {
		root, wv := setup(t)
		liveFixture(t, root, wv, "s-v", "vol-worker")
		t.Setenv("HOME", t.TempDir()) // s-v is still listed; no log, no record
		t.Chdir(root)
		if w, ok := unreadLiveJSON(t, "notes.txt")["wv"]; !ok || len(w.Live) != 0 || w.LiveUnknown {
			t.Errorf("wv, missing, no session credited anywhere: %+v (listed %v), want no session, known", w, ok)
		}
	})
}

// #258 round 8: git lists the main work tree of a --separate-git-dir
// repository by its git directory, where no session works. From a linked
// worktree the main window is never named with a session, even one recorded
// at that path, and its JSON says unknown.
func TestUnreadWindow_gitDirEntryNamesNoSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}
	hermeticGitT(t)
	offlineGH(t)
	t.Setenv("HOME", t.TempDir())
	for _, k := range []string{"WT_SKIP_COLLISION", "WT_SESSION", "CODEX_SESSION_ID", "WT_WINDOW", "CLAUDE_CODE_EXECPATH", "WT_PEERS"} {
		t.Setenv(k, "")
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-self")
	base := realDir(t, t.TempDir())
	sep, work, wb := filepath.Join(base, "sep.git"), filepath.Join(base, "main"), filepath.Join(base, "wb")
	gitT(t, base, "init", "-q", "-b", "main", "--separate-git-dir", sep, work)
	gitT(t, work, "config", "user.email", "t@t.test")
	gitT(t, work, "config", "user.name", "t")
	writeT(t, work, "notes.txt", "1\n2\n3\n")
	gitT(t, work, "add", "-A")
	gitT(t, work, "commit", "-qm", "base")
	gitT(t, work, "worktree", "add", "-q", "-b", "wb", wb, "main")
	liveFixture(t, work, sep, "s-m", "main-worker")
	t.Chdir(wb)
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	logPath, _ := coordCtx(c) // the log wt reads from wb
	if err := coord.Append(logPath, coord.Record{ID: "p2", Kind: coord.KindPresence, Window: sep, Session: "s-m", Repo: "repo", TS: time.Now().UTC().Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if w, ok := unreadLiveJSON(t, "notes.txt")["main"]; !ok || len(w.Live) != 0 || !w.LiveUnknown {
		t.Errorf("main, listed by its git directory: %+v (listed %v), want no session, unknown", w, ok)
	}
	peers.Reset()
	out, errOut := captureOutputForTest(t, func() { cmdCheck([]string{"notes.txt"}) })
	peers.Reset()
	sout, serr := captureOutputForTest(t, func() { cmdStatus(nil) })
	if all := out + errOut + sout + serr; strings.Contains(all, "main-worker") || !strings.Contains(all, "could not be read") {
		t.Errorf("the git directory's window named with main-worker, or no unread note:\n%s", all)
	}
}

// #258 round 9: a window whose path holds no .git is one where git doesn't
// resolve that path, so a session working there records another: none
// named there, with a session credited elsewhere, is unknown. A worktree
// nested in the main checkout that lost its .git link (git there resolves
// the checkout around it), and a submodule's checkout seen from its linked
// worktree (listed by its modules dir), each with its session recorded
// where git put it. Control: an unread worktree whose .git is there (its
// index broken), with a session credited elsewhere, is known: nobody there.
// Round 10: a broken .git symlink is no .git (git skips it). Round 11: a
// live session pinned to a window id records no directory, so with one
// live, a window no record names is unknown, its .git there or not.
func TestUnreadWindow_noGitEntryIsUnknown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}
	hermeticGitT(t)
	offlineGH(t)
	for _, k := range []string{"WT_SKIP_COLLISION", "WT_SESSION", "CODEX_SESSION_ID", "WT_WINDOW", "CLAUDE_CODE_EXECPATH", "WT_PEERS"} {
		t.Setenv(k, "")
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-self")
	repo := func(t *testing.T) string {
		t.Setenv("HOME", t.TempDir())
		root := realDir(t, t.TempDir())
		gitT(t, root, "init", "-q", "-b", "main")
		gitT(t, root, "config", "user.email", "t@t.test")
		gitT(t, root, "config", "user.name", "t")
		writeT(t, root, "notes.txt", "1\n2\n3\n")
		writeT(t, root, ".gitignore", ".claude/\n")
		gitT(t, root, "add", "-A")
		gitT(t, root, "commit", "-qm", "base")
		return root
	}
	t.Run("nested, its .git link gone", func(t *testing.T) {
		root := repo(t)
		x := filepath.Join(root, ".claude", "worktrees", "x")
		gitT(t, root, "worktree", "add", "-q", "-b", "x", x, "main")
		if err := os.Remove(filepath.Join(x, ".git")); err != nil {
			t.Fatal(err)
		}
		liveFixture(t, root, root, "s-x", "x-worker") // git in x resolves root
		t.Chdir(root)
		if w, ok := unreadLiveJSON(t, "notes.txt")["x"]; !ok || len(w.Live) != 0 || !w.LiveUnknown {
			t.Errorf("x, nested with no .git: %+v (listed %v), want no session, unknown", w, ok)
		}
	})
	t.Run("nested, its .git a broken symlink", func(t *testing.T) {
		root := repo(t)
		x := filepath.Join(root, ".claude", "worktrees", "x")
		gitT(t, root, "worktree", "add", "-q", "-b", "x", x, "main")
		if err := os.Remove(filepath.Join(x, ".git")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "gone"), filepath.Join(x, ".git")); err != nil {
			t.Fatal(err)
		}
		liveFixture(t, root, root, "s-x", "x-worker") // git in x skips the link, resolves root
		t.Chdir(root)
		if w, ok := unreadLiveJSON(t, "notes.txt")["x"]; !ok || len(w.Live) != 0 || !w.LiveUnknown {
			t.Errorf("x, nested, its .git a broken symlink: %+v (listed %v), want no session, unknown", w, ok)
		}
	})
	t.Run("control: its .git there", func(t *testing.T) {
		root := repo(t)
		x := filepath.Join(realDir(t, t.TempDir()), "x")
		gitT(t, root, "worktree", "add", "-q", "-b", "x", x, "main")
		writeT(t, filepath.Join(root, ".git", "worktrees", "x"), "index", "not an index\n")
		liveFixture(t, root, root, "s-m", "main-worker")
		t.Chdir(root)
		if w, ok := unreadLiveJSON(t, "notes.txt")["x"]; !ok || len(w.Live) != 0 || w.LiveUnknown {
			t.Errorf("x, its .git there, a session elsewhere: %+v (listed %v), want no session, known", w, ok)
		}
	})
	t.Run("its .git there, a session pinned to no directory", func(t *testing.T) {
		root := repo(t)
		x := filepath.Join(realDir(t, t.TempDir()), "x")
		gitT(t, root, "worktree", "add", "-q", "-b", "x", x, "main")
		writeT(t, filepath.Join(root, ".git", "worktrees", "x"), "index", "not an index\n")
		liveFixture(t, root, "lane-x", "s-x", "x-worker") // WT_WINDOW=lane-x: no path
		t.Chdir(root)
		if w, ok := unreadLiveJSON(t, "notes.txt")["x"]; !ok || len(w.Live) != 0 || !w.LiveUnknown {
			t.Errorf("x, its .git there, a live session placed nowhere: %+v (listed %v), want no session, unknown (round 11)", w, ok)
		}
	})
	t.Run("a submodule's checkout, listed by its modules dir", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		subSrc, super := realDir(t, t.TempDir()), realDir(t, t.TempDir())
		for _, d := range []string{subSrc, super} {
			gitT(t, d, "init", "-q", "-b", "main")
			gitT(t, d, "config", "user.email", "t@t.test")
			gitT(t, d, "config", "user.name", "t")
		}
		writeT(t, subSrc, "s.txt", "a\n")
		gitT(t, subSrc, "add", "-A")
		gitT(t, subSrc, "commit", "-qm", "sub")
		gitT(t, super, "commit", "-q", "--allow-empty", "-m", "super")
		gitT(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subSrc, "sub")
		gitT(t, super, "commit", "-qm", "add sub")
		sub, swb := filepath.Join(super, "sub"), filepath.Join(realDir(t, t.TempDir()), "swb")
		gitT(t, sub, "worktree", "add", "-q", "-b", "swb", swb)
		modules := filepath.Join(super, ".git", "modules", "sub")
		writeT(t, modules, "index", "not an index\n")
		liveFixture(t, swb, sub, "s-sub", "sub-worker")
		t.Chdir(swb)
		c, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		logPath, _ := coordCtx(c) // the log wt reads from swb
		if err := coord.Append(logPath, coord.Record{ID: "p2", Kind: coord.KindPresence, Window: sub, Session: "s-sub", Repo: "repo", TS: time.Now().UTC().Format(time.RFC3339)}); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, w := range unreadLiveJSON(t, "s.txt") {
			if w.Worktree != modules {
				continue
			}
			found = true
			if len(w.Live) != 0 || !w.LiveUnknown {
				t.Errorf("the submodule's checkout, listed by %s: %+v, want no session, unknown", modules, w)
			}
		}
		if !found {
			t.Errorf("precondition: no unread window listed at %s", modules)
		}
	})
}
