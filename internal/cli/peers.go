package cli

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/eharriett0/wt/internal/collide"
	"github.com/eharriett0/wt/internal/config"
	"github.com/eharriett0/wt/internal/coord"
	"github.com/eharriett0/wt/internal/hooks"
	"github.com/eharriett0/wt/internal/peers"
)

// livePeers is peers.Live; a var so a test can say which sessions are live
// (#250).
var livePeers = peers.Live

// sessionNote renders the live sessions working in a worktree as a message
// suffix, " (live: `api-worker`, idle; coordinate with SendMessage)", or ""
// (#250, reshaped: wt detects a collision, the agent talks to the session in
// the other window). Annotation only.
type sessionNote func(worktree string) string

// worktreeSessionNotes is the sessionNote wt uses: worktreeSessions,
// rendered by collisionNote.
func worktreeSessionNotes(c *config.Config, ws []collide.Window) sessionNote {
	find := worktreeSessions(c, ws)
	return func(wt string) string {
		ps, _ := find(wt)
		return collisionNote(ps)
	}
}

// worktreeSessions finds the live sessions working in a worktree. On first
// use it reads the listing and this repository's coordination log once: the
// callers ask only when they have another window's collision, or an unread
// window (#258), to show. A window of ws whose listed path is not its work
// tree (collide.Window.SessionsUnknown: another checkout's, #257 round 7,
// or its git directory, round 8) gets none: its path may resolve to
// another window's, whose sessions aren't its. known is false when the
// listing or the log could not be read (or WT_PEERS=0), for such a window,
// when two windows of ours resolve to one directory, or when no record
// names the window and either a live session records no directory (a
// pinned WT_WINDOW, unplacedKey) or its path holds no .git (gitEntryAt)
// and some session is credited elsewhere: none found is then unknown,
// never "nobody there" (#258 review). Windows and records are matched by windowKey, the
// directory's identity (rounds 6-7).
func worktreeSessions(c *config.Config, ws []collide.Window) func(worktree string) (ps []peers.Peer, known bool) {
	var once sync.Once
	var by map[string][]peers.Peer
	read := false
	notOurs, ours := map[string]bool{}, map[string]bool{}
	for _, w := range ws {
		if w.SessionsUnknown() {
			notOurs[w.Worktree] = true
		} else {
			ours[w.Worktree] = true // a path git lists for two windows (round 8)
		}
	}
	for p := range ours {
		delete(notOurs, p)
	}
	// A directory two windows of ours resolve to (git lists both at one
	// path with no .git there, or one path is a symlink to the other's):
	// whose session works there can't be told, so it is unknown (#258 round
	// 3: one session was named for both; round 4: keyed by the path's
	// spelling, a symlinked twin got past). A not-ours window doesn't count:
	// the path is its owner's (round 4: the owner lost its name).
	key := newWindowKeyer()
	var counted sync.Once
	ours2 := map[string]int{}
	return func(wt string) ([]peers.Peer, bool) {
		switch {
		case wt == "":
			return nil, true
		case notOurs[wt]: // another checkout's path, or a git dir: whose session is unknown (rounds 5, 8)
			return nil, false
		}
		counted.Do(func() { // only when asked: it reads directories
			for _, w := range ws {
				if !w.SessionsUnknown() {
					ours2[key(w.Worktree)]++
				}
			}
		})
		k := key(wt)
		if ours2[k] > 1 {
			return nil, false
		}
		once.Do(func() {
			live, ok := livePeers()
			if !ok {
				return
			}
			if len(live) == 0 {
				read = true
				return
			}
			logPath, self := coordCtx(c)
			recs, err := coord.LoadForHook(logPath)
			if err != nil {
				return
			}
			read = true
			// A block-id reservation lives in its file's ledger, not the log:
			// the same evidence other_sessions reads (checkoutActivity, this
			// repository's ledger records only).
			now := time.Now()
			recs = checkoutActivity(c, recs, now)
			// This session by its wt token (WT_SESSION first) AND the Claude
			// id the listing keys it by (#250 review: with WT_SESSION set it
			// was named on its own old window), AND the listed session that
			// is wt's parent process: `wt mcp` reads its env once, at spawn,
			// so after a /clear (or with no id passed) it named its own
			// client (#258 review). Only the caller can match.
			mine := map[string]bool{self.Session: true, os.Getenv("CLAUDE_CODE_SESSION_ID"): true}
			for _, p := range live {
				if p.PID != 0 && p.PID == os.Getppid() {
					mine[p.SessionID] = true
				}
			}
			by = byDirectory(sessionsByWindow(recs, live, mine, now), key)
		})
		ps := by[k]
		if len(ps) == 0 && (len(by[unplacedKey]) > 0 || len(by) > 0 && !gitEntryAt(wt)) {
			// No record names it, and a session working there may have
			// recorded none, or another path. A live session pinned to a
			// window id records no directory at all: while one is live,
			// nobody there is unproven anywhere (round 11: round 9 dropped it,
			// and a window read as nobody there). And git run where the path
			// holds no .git doesn't resolve that path.
			// Its directory is missing (an unmounted volume: a record keeps
			// git's toplevel, maybe in the case on disk, round 8), it lost
			// its .git link (nested in a checkout, git resolves that
			// checkout, round 9), or it is a git directory (a submodule's
			// checkout listed by its modules dir, round 9). A session is
			// credited elsewhere, maybe for it.
			return nil, false
		}
		return ps, read
	}
}

// gitEntryAt reports whether dir holds a .git (a file or a directory, a
// symlink followed): only then does git run there resolve dir itself, the
// path a session working there records (#258 round 9). A broken .git
// symlink is none: git skips it and walks up, and Scan reads it as no
// link (round 10). One stat; git is never run.
func gitEntryAt(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// unplacedKey is byDirectory's key for the sessions whose window names no
// directory (no absolute path: a pinned WT_WINDOW). No window has it, so
// they name no window, but they are live and work where wt can't see
// (#258 round 11). windowKey never returns it: it starts with a NUL.
const unplacedKey = "\x00unplaced"

// byDirectory merges sessionsByWindow's lists by key, the directory each
// window names however its records spelled it, each list in session order
// as sessionsByWindow's are (round 8: two spellings merged in map order,
// so the names' order changed between runs). A window that is no absolute
// path is never keyed (a stat would read it under wt's working directory):
// its sessions go under unplacedKey. Pure given key.
func byDirectory(byWindow map[string][]peers.Peer, key func(p string) string) map[string][]peers.Peer {
	by := map[string][]peers.Peer{}
	for w, ps := range byWindow {
		k := unplacedKey
		if filepath.IsAbs(w) {
			k = key(w)
		}
		by[k] = append(by[k], ps...)
	}
	for _, ps := range by {
		sort.SliceStable(ps, func(i, j int) bool { return ps[i].SessionID < ps[j].SessionID })
	}
	return by
}

// newWindowKeyer returns the key a window and a session's record are
// matched by: a directory's identity, not its spelling (#258 rounds 6-7).
// The key is the file id (device and inode, fileID) of p's deepest existing
// ancestor, symlinks followed, plus the missing tail as spelled. On APFS one
// directory has many spellings: git lists a worktree as it was typed (its
// case, precomposed), while a session's record carries git's toplevel, the
// spelling on disk (another case, or a decomposed name on an HFS+ volume or
// a Finder-made folder), so by spelling one window read as nobody there and
// twins got past the shared-directory guard. Where no file id is available
// the resolved path (realPath) is the key. A missing directory has no
// identity: its tail keeps its spelling (see gitEntryAt). One stat per
// existing path, one more per missing component; memoized.
func newWindowKeyer() func(p string) string {
	memo := map[string]string{}
	return func(p string) string {
		if k, ok := memo[p]; ok {
			return k
		}
		k := windowKey(p)
		memo[p] = k
		return k
	}
}

// windowKey is newWindowKeyer's key for p, unmemoized.
func windowKey(p string) string {
	q, tail := filepath.Clean(p), ""
	for {
		if fi, err := os.Stat(q); err == nil {
			if id, ok := fileID(fi); ok {
				return id + "\x00" + tail
			}
			return filepath.Join(realPath(q), tail)
		}
		parent := filepath.Dir(q)
		if parent == q {
			return filepath.Clean(p)
		}
		tail = filepath.Join(filepath.Base(q), tail)
		q = parent
	}
}

// unreadNote is collide.UnreadNoteWith for the windows of ws other than self
// git could not read, each named with its live sessions (#258); note is the
// command's own, so a command with a collision too reads the listing once.
func unreadNote(ws []collide.Window, self string, note sessionNote) string {
	return collide.UnreadNoteWith(collide.UnreadWindows(ws, self), note)
}

// The pre-push and pre-commit hooks name an unread window's live sessions
// the same way (#258); the hooks package can't reach the listing itself.
func init() {
	hooks.UnreadLive = func(c *config.Config, ws []collide.Window) func(string) string {
		return worktreeSessionNotes(c, ws)
	}
}

// sessionsByWindow credits each live session, but self's, to the window it
// works in, read from this repository's log over the last
// SharedCheckoutWindow: the window of its latest record written by a wt
// command (announce, ack, all-clear, a block reservation: run where the agent
// works), else of its latest presence mark. A presence mark follows the
// per-turn hook's cwd, where the session was started unless it cd'd (#251
// round 2: a session started in a main checkout and working in a worktree by
// path marked main hourly, and "latest record" credited it there). So a
// session that moved after its last wt command stays credited to that
// command's window until its next one, for up to a day (#251 rounds 3-5,
// accepted: at worst a wrong name, the collision still shows). A later mark
// can't be told from by-path work elsewhere, or from a mark skipped for an
// hour where the session wrote anything, and each rule that let a later
// mark win misplaced another realistic sequence. Not the listing's cwd
// either: that
// is where a session was STARTED, and sessions started in a parent folder
// (5 of 6 on the owner's machine) are in no worktree. A session with no
// recent record here is named on no collision. Keyed by realPath of the
// window, or by the window id as given when it is no absolute path (a
// pinned WT_WINDOW, #258 rounds 10-11). Pure but for resolving symlinks.
func sessionsByWindow(recs []coord.Record, live map[string]peers.Peer, self map[string]bool, now time.Time) map[string][]peers.Peer {
	type seen struct {
		window string
		at     time.Time
	}
	worked, marked := map[string]seen{}, map[string]seen{}
	for _, r := range recs {
		if r.Session == "" || r.Session == coord.SessionNone || self[r.Session] || r.Window == "" {
			continue
		}
		if _, ok := live[r.Session]; !ok {
			continue
		}
		t, err := time.Parse(time.RFC3339, r.TS)
		if err != nil || now.Sub(t) > coord.SharedCheckoutWindow {
			continue
		}
		m := worked
		if r.Kind == coord.KindPresence {
			m = marked
		}
		if l, ok := m[r.Session]; !ok || !t.Before(l.at) {
			m[r.Session] = seen{r.Window, t}
		}
	}
	for id, w := range marked {
		if _, ok := worked[id]; !ok {
			worked[id] = w
		}
	}
	ids := make([]string, 0, len(worked))
	for id := range worked {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	by := map[string][]peers.Peer{}
	for _, id := range ids {
		// A window id that is no absolute path (a pinned WT_WINDOW) names no
		// directory, and is kept as given: resolved, it named one under wt's
		// working directory, so the answer depended on where wt ran (#258
		// rounds 9-10). Its session stays listed (round 11).
		w := worked[id].window
		if filepath.IsAbs(w) {
			w = realPath(w)
		}
		by[w] = append(by[w], live[id])
	}
	return by
}

// realPath is p with the symlinks of its deepest existing ancestor resolved
// and the rest kept, or p cleaned when nothing of it exists: a window id and
// a worktree path name one directory however they were spelled (macOS's /var
// is /private/var).
func realPath(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for q := p; ; {
		if r, err := filepath.EvalSymlinks(q); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(q)
		if parent == q {
			return p
		}
		rest = filepath.Join(filepath.Base(q), rest)
		q = parent
	}
}

// collisionNote renders ps for a collision line, "" for none. Pure.
func collisionNote(ps []peers.Peer) string {
	if len(ps) == 0 {
		return ""
	}
	parts := make([]string, 0, len(ps))
	for _, p := range ps {
		s := "an unnamed session"
		if p.Name != "" {
			s = "`" + p.Name + "`"
		}
		if p.Status != "" {
			s += ", " + p.Status
		}
		parts = append(parts, s)
	}
	return " (live: " + strings.Join(parts, "; ") + "; coordinate with SendMessage)"
}

// labelSessionNotes maps each other window the per-turn banner will show
// (overlaps, minus current) to its live sessions' note (#250): the banner
// names windows by label, and a label two worktrees share gets both their
// notes. note is asked only when there is such a window. Pure given note.
func labelSessionNotes(ws []collide.Window, current string, overlaps []StatusOverlap, note sessionNote) map[string]string {
	shown := map[string]bool{}
	for _, o := range overlaps {
		for _, l := range windowsExcluding(o.Windows, current) {
			shown[l] = true
		}
	}
	if len(shown) == 0 || note == nil {
		return nil
	}
	notes := map[string]string{}
	for _, w := range ws {
		l := w.Label()
		if !shown[l] {
			continue
		}
		if n := note(w.Worktree); n != "" && !strings.Contains(notes[l], n) {
			notes[l] += n
		}
	}
	return notes
}

// annotateLive sets each entry's liveNote from note, by the worktree it was
// graded against (#250). A nil note leaves them empty.
func annotateLive(entries []CheckEntry, note sessionNote) {
	if note == nil {
		return
	}
	for i := range entries {
		entries[i].liveNote = note(entries[i].otherWorktree)
	}
}

// peerLookup finds the live Claude Code session a record came from (#250).
type peerLookup func(session string) (peers.Peer, bool)

// livePeerOf is the peerLookup wt uses: only a real session token is looked
// up, and a listing wt couldn't read finds nothing (unknown, never "gone").
func livePeerOf(session string) (peers.Peer, bool) {
	if session == "" || session == coord.SessionNone {
		return peers.Peer{}, false
	}
	if session == os.Getenv("CLAUDE_CODE_SESSION_ID") {
		return peers.Peer{}, false // this session, under the id the listing keys it by
	}
	live, ok := livePeers()
	if !ok {
		return peers.Peer{}, false
	}
	p, ok := live[session]
	return p, ok
}

// livePeerName is coord.NameLive's lookup, through livePeerOf.
func livePeerName(session string) (name, status string, ok bool) {
	p, ok := livePeerOf(session)
	return p.Name, p.Status, ok
}

// postedByLive is postedBy plus, for another party's record whose session is
// live on this machine, its name and status and how to reach it (#250): an
// agent blocked by a hold can ask the holder with SendMessage. Yours, and a
// record wt can't attribute, read as postedBy does. Annotation only: a
// session the listing doesn't show is never called gone.
func postedByLive(r coord.Record, v coord.View) string {
	s := postedBy(r, v)
	if p, ok := otherPeer(r, v, livePeerOf); ok {
		s += " (" + peers.Describe(p) + ")"
	}
	return s
}

// otherPeer is the live session behind r when r is another party's: another
// session in this checkout, or another window, never a record this session
// provably wrote. Pure given lookup.
func otherPeer(r coord.Record, v coord.View, lookup peerLookup) (peers.Peer, bool) {
	if lookup == nil || v.ProvablyWrote(r) {
		return peers.Peer{}, false
	}
	switch v.Attribute(r) {
	case coord.AttrAnotherSession, coord.AttrOtherWindow:
		return lookup(r.Session)
	}
	return peers.Peer{}, false
}
