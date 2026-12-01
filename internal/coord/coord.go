// Package coord is wt's cross-window coordination channel (eharriett0/wt#13).
//
// Concurrent operator windows on the same machine need to hand off disruptive
// changes safely: one window ANNOUNCEs (optionally declaring a HOLD on some
// operations), other windows ACK with their in-flight state, and an ALL-CLEAR
// releases the hold. Today that handshake is carried by a human copy-pasting
// between windows; this package makes it native.
//
// Transport is an append-only JSONL log at ~/.wt/coordination/<repo>.jsonl —
// every window on the machine appends to it and tails it. No server, no daemon.
// The logic here is pure (records in, verdicts out) so it is fully unit-tested;
// the CLI layer owns IO, window identity, and the optional GitHub mirror.
package coord

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eharriett0/wt/internal/lock"
)

// Kind enumerates the record types on the coordination log.
const (
	KindAnnounce = "announce"
	KindAck      = "ack"
	KindAllClear = "all-clear"
	// KindBlockReserve records a reserved append-log block id (#23): a session
	// atomically claims the next NEWEST-N slot on a shared append-log doc so two
	// windows or sessions never grab the same N. It is that session's (#197:
	// Self.ReservationIsMine): only it marks it written or abandoned.
	KindBlockReserve = "block-reserve"
	// KindBlockWritten is the terminal signal for a reservation (#35): the window
	// actually wrote (prepended) block N to the file. It clears the "prepend
	// imminent" banner + `wt holds` entry immediately, and marks the (file, N)
	// reservation resolved so prune-coord can GC it. A reservation that is
	// never written ages out (DefaultBlockReserveTTL) and frees its id instead of
	// permanently burning it. AckOf names the reservation record it closes
	// (#197 review: only that one; a marker without AckOf, from an older wt,
	// closes its (file, block)).
	KindBlockWritten = "block-written"
	// KindBlockAbandoned is the OTHER terminal signal for a reservation (#160,
	// follow-up to #35): the window reserved N but decided NOT to write it (e.g. a
	// bad scan handed out a stale id, so it wrote a different number instead).
	// Like block-written it clears the banner + `wt holds` entry and lets
	// prune-coord GC the pair — but UNLIKE block-written it FREES the id for reuse
	// (the id is not in the file), so NextBlock stops counting it immediately
	// rather than waiting out DefaultBlockReserveTTL.
	KindBlockAbandoned = "block-abandoned"
	// KindPresence marks a session at work in a checkout (#197 item 2): the
	// per-turn agent hooks write one for a session that has written nothing
	// there for PresenceEvery, so a session that never runs a coordination
	// command still shows in OtherSessions (the shared-checkout warning,
	// other_sessions, doctor). It is no announcement: inbox, holds and the
	// gate select announcements by kind, so they never see it (an older wt's
	// too). prune-coord drops it after SharedCheckoutWindow.
	KindPresence = "presence"
)

// PresenceEvery bounds how often a session marks presence in a checkout: at
// most one record per session per checkout per hour, so the log grows by at
// most 24 a day per window and session, and prune-coord drops them after a
// day.
const PresenceEvery = time.Hour

// PresenceLive is how long a presence mark alone shows its session at work
// (#197 item 2 review): a prompting session marks again within PresenceEvery,
// so one whose latest mark is older than two of them has stopped prompting,
// or became a new session id (/clear, --fork-session, a restart). Counted for
// the whole SharedCheckoutWindow, a session's marks warned the session after
// its /clear that another shared its checkout, for a day.
const PresenceLive = 2 * PresenceEvery

// presenceStale reports whether r, dated t, is a presence mark too old to
// show its session at work now (PresenceLive). Pure.
func presenceStale(r Record, t, now time.Time) bool {
	return r.Kind == KindPresence && now.Sub(t) > PresenceLive
}

// PresenceDue reports whether self should mark presence in its checkout now
// (#197 item 2): it has a real session token (a token-less shell names no
// party), and the log holds no record of self's, this window AND this
// session, of any kind, from the last PresenceEvery. Pure.
func PresenceDue(recs []Record, self Self, now time.Time) bool {
	if self.Session == "" || self.Session == SessionNone {
		return false
	}
	for _, r := range recs {
		if r.Window != self.Window || r.Session != self.Session {
			continue
		}
		if t, err := time.Parse(time.RFC3339, r.TS); err == nil && now.Sub(t) < PresenceEvery && now.Sub(t) > -time.Minute {
			return false
		}
	}
	return true
}

// DefaultBlockReserveTTL bounds how long an UN-written block reservation is
// honored: after this it's assumed written-or-abandoned, so it stops surfacing
// in the wt-status banner AND stops inflating the next allocated id (a crashed
// window that reserved but never prepended no longer burns that N). The
// reserve→write gap is seconds in practice, so 30m is comfortably safe.
const DefaultBlockReserveTTL = 30 * time.Minute

// Record is one line on the coordination log.
type Record struct {
	ID      string   `json:"id"`
	TS      string   `json:"ts"`     // RFC3339
	Window  string   `json:"window"` // announcing/acking window (WindowID: the checkout)
	Repo    string   `json:"repo"`   // repo slug
	Kind    string   `json:"kind"`   // announce | ack | all-clear | block-reserve
	Message string   `json:"message,omitempty"`
	Issue   int      `json:"issue,omitempty"`  // mirrored GitHub issue #, if any
	Hold    []string `json:"hold,omitempty"`   // ops other windows should avoid until all-clear
	AckOf   string   `json:"ack_of,omitempty"` // announce id this record acks / clears
	State   string   `json:"state,omitempty"`  // one-line in-flight state (on ack)
	File    string   `json:"file,omitempty"`   // block-reserve: the append-log doc
	Block   int      `json:"block,omitempty"`  // block-reserve: the reserved block id (N)
	// Session is the writer's per-session token (#163): SessionToken, or
	// SessionNone when its environment carried none. Empty ONLY on a record
	// written by a wt without session support (v0.1.33 and older): it proves
	// nothing about who wrote it (AttrUnattributable, #211).
	Session string `json:"session,omitempty"`
}

// SessionNone is the session of a writer/reader whose environment carries no
// session token (#163). It is deliberately NON-empty: "" is reserved for records
// written by a wt without session support, which are unattributable (#211), while
// a token-less session that knows about sessions is told apart from a tagged one —
// a terminal with no session id and a Claude Code session sharing one checkout
// are two parties, not one.
const SessionNone = "none"

// SessionEnvVars is the session-token precedence (#163), first non-empty wins:
//
//  1. WT_SESSION — explicit override; set the same value in several shells to
//     make them ONE session, or a distinct one per agent to split them.
//  2. CLAUDE_CODE_SESSION_ID — Claude Code exports it into every Bash-tool shell
//     AND into its hook processes, set from the same session id the hook payload
//     carries, so the CLI and the per-turn hook agree. `--resume`/`--continue`
//     keep it, so a resumed agent still owns its holds. `--fork-session` AND
//     `/clear` mint a new one (verified in the 2.1.292 binary: the conversation
//     reset rewrites it), and so does starting a fresh session: that session has
//     no memory of the old one's holds, so they gate it like another session's —
//     the gate names /clear as the likely reason. Subagents share their parent's.
//  3. CODEX_SESSION_ID — Codex exports it into every shell command it runs
//     (openai/codex#37848, `inject_session_env`): the root thread's id, shared by
//     its subagent threads. Codex hook processes do NOT get it (a hook runs with
//     the Codex process's own environment), so the codex-context hook falls back
//     to its payload's session_id, which Codex fills from the same
//     Session::session_id() (cli.agentHookSession).
//
// Terminal ids (TERM_SESSION_ID from Terminal.app, ITERM_SESSION_ID from iTerm2)
// are deliberately NOT used. They are inherited by everything started in the tab
// — tmux/screen panes, an editor launched from it — so two agents there would
// share one "session" with false confidence; and they split one human's tabs
// into separate parties, so a hold announced in one tab would block its owner's
// merge in another and a WT_WINDOW pinned across terminals would stop exempting
// its own hold (#18). A shell with none of these variables is SessionNone.
var SessionEnvVars = []string{"WT_SESSION", "CLAUDE_CODE_SESSION_ID", "CODEX_SESSION_ID"}

// SessionToken resolves this process's session token from getenv per
// SessionEnvVars, returning it and the variable it came from. ("", "") when none
// is set (callers record that as SessionNone). Pure given getenv.
func SessionToken(getenv func(string) string) (token, source string) {
	for _, k := range SessionEnvVars {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v, k
		}
	}
	return "", ""
}

// Self is a process's coordination identity: the checkout (WindowID — path
// based and deliberately unchanged, #18/#156) plus the session within it (#163).
// A zero Session can prove nothing (Attribute: every record in its window is
// unattributable); live callers build Self with CurrentSelf, which always sets
// one.
type Self struct {
	Window  string
	Session string
}

// CurrentSelf builds this process's identity: WindowID(WT_WINDOW, toplevel,
// branch) + SessionToken, with SessionNone when no token is set. Pure given getenv.
func CurrentSelf(getenv func(string) string, toplevel, branch string) Self {
	s, _ := SessionToken(getenv)
	if s == "" {
		s = SessionNone
	}
	return Self{Window: WindowID(getenv("WT_WINDOW"), toplevel, branch), Session: s}
}

// Attribution is what self can PROVE about who wrote a record (#211). It is the
// ONE ownership decision: Owns, ProvablyWrote, SharesCheckout and Unattributed
// all derive from it, and every operation decides per class, always in the safe
// direction (see the table in CLAUDE.md).
type Attribution int

const (
	// AttrOtherWindow: r was written from another window (checkout). It may still
	// carry self's own token (ProvablyWrote: placed from another checkout, by this
	// session or a subagent sharing its id); the gate, inbox and acks stay per
	// window all the same, because one session can run several lanes.
	AttrOtherWindow Attribution = iota
	// AttrMine: provably this session's — r carries self's real token, or that
	// token's MirrorSession hash (the record read back from the GitHub mirror).
	AttrMine
	// AttrMineFallback: the directory fallback. A token-less reader and a
	// token-less (SessionNone) record from the same window: wt counts it as the
	// reader's (so a terminal's own hold never blocks it and #18's WT_WINDOW
	// pinning works for terminals) but can't prove it: every token-less shell or
	// agent in the checkout reads it the same way. WT_SESSION per shell makes it
	// provable.
	AttrMineFallback
	// AttrAnotherSession: provably another party in this checkout — a different
	// token, or a token-less writer seen from a tagged session, or a tagged
	// writer seen from a token-less one (#163).
	AttrAnotherSession
	// AttrUnattributable: wt can't tell. A record with no session at all —
	// written by a wt without session support — or any record read by a zero
	// Self. Never "yours": #211 listed a month of such records as the current
	// session's own and offered to all-clear them. View.PreSession tells the
	// pre-upgrade history among them from a still-running older wt's.
	AttrUnattributable
)

// realToken reports whether s is a session token that can prove authorship:
// not "" (no session) and not SessionNone (no token). Pure.
func realToken(s string) bool { return s != "" && s != SessionNone }

// Attribute classifies r for self (#211): mine iff r carries self's real token
// or its mirror hash; the directory fallback iff r and self are both token-less;
// another party iff r carries a session that is not self's; unattributable iff r
// carries no session at all (""), which proves nothing about anyone. Pure.
func (s Self) Attribute(r Record) Attribution {
	switch {
	case r.Window != s.Window:
		return AttrOtherWindow
	case r.Session == "" || s.Session == "":
		return AttrUnattributable
	case s.wroteBySession(r):
		return AttrMine
	case r.Session == SessionNone && s.Session == SessionNone:
		return AttrMineFallback
	default:
		return AttrAnotherSession
	}
}

// wroteBySession: r carries self's real token or its MirrorSession hash, in any
// window. Pure.
func (s Self) wroteBySession(r Record) bool {
	return realToken(s.Session) && (r.Session == s.Session || r.Session == MirrorSession(s.Session))
}

// Owns reports whether wt treats r as this session's own (AttrMine or the
// AttrMineFallback directory fallback): the merge-pr gate's own-hold exemption
// (#18: a hold's creator is never blocked by it), inbox's "you don't ack
// yourself", the acks that waive a signal for self, and `wt holds`' "yours".
// Releasing one is stricter: see ProvablyWrote. Before #211 a record with no
// session was a wildcard every session owned, so `wt holds` presented a month
// of pre-#163 records as the current session's own.
//
// A record read back from the GitHub mirror carries MirrorSession(token), never
// the token, so self also owns a record whose session is the hash of its own
// token. Without that, #18 broke across checkouts that share only the mirror
// (two clones with different directory names keep separate local logs). Pure.
func (s Self) Owns(r Record) bool {
	a := s.Attribute(r)
	return a == AttrMine || a == AttrMineFallback
}

// ProvablyWrote reports whether r carries self's real token or its mirror hash,
// in ANY window (#211 review): the only proof of authorship wt has. `wt
// all-clear` releases such a record without asking — from another checkout too,
// where it reads "yours, placed from checkout X" — and asks (or needs
// --not-mine) for everything else, the directory fallback included. Subagents
// share their parent's id, so the proof covers the session and its subagents.
// Pure.
func (s Self) ProvablyWrote(r Record) bool { return s.wroteBySession(r) }

// ReservationIsMine reports whether a block-id reservation is self's to list,
// mark written or abandon (#197): one self Owns (its token, or the token-less
// directory fallback), or one self provably wrote from another checkout (its
// own token there: a subagent in its own worktree shares its parent's id, #197
// review). Pure.
func (s Self) ReservationIsMine(r Record) bool { return s.Owns(r) || s.ProvablyWrote(r) }

// SharesCheckout reports whether r was written from self's checkout by provably
// ANOTHER session — the party #163 was about, whose records carry self's own
// window id. Pure.
func (s Self) SharesCheckout(r Record) bool { return s.Attribute(r) == AttrAnotherSession }

// Unattributed reports whether r is in self's checkout but wt can't tell who
// wrote it (AttrUnattributable, #211). Pure.
func (s Self) Unattributed(r Record) bool { return s.Attribute(r) == AttrUnattributable }

// UnattributedHorizon is how long a PRE-SESSION record (View.PreSession: no
// session, older than the log's first session-stamped record) stays a live
// signal (#211): inbox, the hold banner and the per-turn hook show it this long,
// and the merge-pr gate blocks on such a hold this long at most (sooner at
// hold_max_age). Without a bound, the month of pre-upgrade records every
// upgraded log carries would flood every session's inbox and per-turn context
// at once, and with hold_max_age off they would gate forever. A record with no
// session written AFTER sessions began here is not history but a still-running
// older wt, and gets no such bound.
const UnattributedHorizon = 24 * time.Hour

// View is one reading of the log by self: who reads it, plus when the log first
// carried a session (SessionEpoch), which tells pre-upgrade history from a
// still-running older wt among the records that carry none (#211 review). Every
// operation that treats those two differently goes through it: the gate's
// limit (HoldLimit), inbox's horizon, which acks count, `wt holds`, the labels
// and `wt prune-coord --legacy`. The zero epoch (a View not built by ViewOf)
// calls no record history: the safe direction.
type View struct {
	Self
	ep epoch
}

// epoch is SessionEpoch's answer: known (it was computed) and, when the log
// carries a session at all, the time of the first record that does.
type epoch struct {
	known bool
	at    time.Time // zero: no datable record in the log carries a session
}

// ViewOf reads recs as self. Pure.
func ViewOf(recs []Record, self Self) View {
	return View{Self: self, ep: sessionEpoch(recs)}
}

// sessionEpoch finds the first datable record in recs that carries a session
// (any window, any kind): from then on a session-aware wt was writing to this
// log, so a record with no session written later came from an older wt still
// running, not from history. The whole log, not just one window: a window that
// has not written since the upgrade still reads another window's sessions as
// proof (#211 review: the acking window in the repro had none). Pure.
func sessionEpoch(recs []Record) epoch {
	e := epoch{known: true}
	for _, r := range recs {
		if r.Session == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339, r.TS); err == nil && (e.at.IsZero() || t.Before(e.at)) {
			e.at = t
		}
	}
	return e
}

// SessionEpoch reports when recs first carried a session, and false when no
// datable record does (then every datable record with no session is history).
// Pure.
func SessionEpoch(recs []Record) (time.Time, bool) {
	e := sessionEpoch(recs)
	return e.at, !e.at.IsZero()
}

// PreSession reports whether r carries no session and was written before the
// log's first session-stamped record: pre-upgrade history (#211 review). Only
// such a record gets UnattributedHorizon (the 24h cap and inbox horizon) and only
// such an ack can waive anything. An undatable record, one dated at or after
// the epoch, and anything read through a zero View are not history: they could
// be a live older wt's. With no session-stamped record in the log at all,
// every datable record with no session is history: nothing yet shows an older
// wt running beside a session-aware one. Pure.
func (v View) PreSession(r Record) bool { return v.ep.predates(r) }

// predates is PreSession for an epoch. Pure.
func (e epoch) predates(r Record) bool {
	if !e.known || r.Session != "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, r.TS)
	if err != nil {
		return false
	}
	return e.at.IsZero() || t.Before(e.at)
}

// HoldLimit is how long hold a gates v's reader before it only warns: maxAge
// (hold_max_age; 0 never expires), or UnattributedHorizon when a is a
// pre-session record in the reader's own checkout and that is sooner (capped).
// Every other hold — another window's, another session's, and a record with no
// session written after sessions began here — gets maxAge (#211 review). Pure.
func (v View) HoldLimit(a Record, maxAge time.Duration) (limit time.Duration, capped bool) {
	if v.Unattributed(a) && v.PreSession(a) && (maxAge <= 0 || maxAge > UnattributedHorizon) {
		return UnattributedHorizon, true
	}
	return maxAge, false
}

// pastHorizon reports whether a is pre-session history in v's checkout that is
// older than UnattributedHorizon: inbox, the banner and the hook stop showing it
// (`wt inbox` counts it). Pure.
func (v View) pastHorizon(a Record, now time.Time) bool {
	return v.Unattributed(a) && v.PreSession(a) && Age(a, now) > UnattributedHorizon
}

// ShortSession renders a session token for humans: SessionNone as "no session
// token", a short token (a WT_SESSION label) as is, a long one (a UUID) cut to
// its first 8 runes, and a mirrored hash (MirrorSession) as its first 8 hex
// digits marked "(mirrored)" — the "sha256:" prefix alone told every remote
// session apart from none of the others. Pure.
func ShortSession(s string) string {
	switch s {
	case "":
		return "session unknown"
	case SessionNone:
		return "no session token"
	}
	return "session " + ShortToken(s)
}

// ShortToken is ShortSession's token part alone, for a field already labelled
// "session" (wt doctor): a mirrored hash as its first 8 hex digits + "(mirrored)",
// a long token cut to 8 runes + "…", a short one as is. Pure.
func ShortToken(s string) string {
	if hexPart, ok := strings.CutPrefix(s, mirrorSessionPrefix); ok {
		if r := []rune(hexPart); len(r) > 8 {
			hexPart = string(r[:8])
		}
		return hexPart + " (mirrored)"
	}
	if r := []rune(s); len(r) > 12 {
		return string(r[:8]) + "…"
	}
	return s
}

// RepoName names a repository's coordination log, the same from each of its
// worktrees (#262): they all resolve one shared git dir, common. Its own
// name with a trailing ".git" trimmed (a bare "repo.git", a
// --separate-git-dir "sep.git", a submodule's ".git/modules/sub"); when
// that leaves nothing, the name of the directory holding it, so
// "<main>/.git" gives the main checkout's directory name (unchanged: no
// such log moves). A hidden name keeps its own after its directory's
// ("proj/.bare" gives "proj-bare"): named by the directory alone, two
// hidden git dirs in one directory (~/.dotfiles, ~/.cfg) shared a log
// (#262 review); but a submodule's (under a "modules" directory: a
// superproject's ".git/modules/.vim", its linked worktree's
// ".git/worktrees/<id>/modules/.vim", a bare or separate git dir's
// "sup.git/modules/.vim") keeps its name as is, unique there, as its log
// was named before (rounds 3-4: it moved to "modules-vim", and a linked
// superproject worktree's submodule no longer shared the main one's log).
// Before #262 those layouts fell
// back to root's name, so each worktree had its own log and announcements
// and holds never reached its siblings. root's name when there is no git
// dir. Pure.
func RepoName(common, root string) string {
	if common == "" {
		return filepath.Base(root)
	}
	common = filepath.Clean(common)
	parent := filepath.Base(filepath.Dir(common))
	n := strings.TrimSuffix(strings.TrimSpace(filepath.Base(common)), ".git") // "repo.git " too (slug trims the space later)
	submodule := strings.Contains(filepath.ToSlash(common), "/modules/")
	switch rest := strings.TrimLeft(n, "."); {
	case rest == "":
		return parent
	case rest != n && !submodule:
		return parent + "-" + rest
	}
	return n
}

// LogPath returns the coordination log path for repo under home's ~/.wt.
func LogPath(home, repo string) string {
	return filepath.Join(home, ".wt", "coordination", slug(repo)+".jsonl")
}

// slug makes a repo identifier filesystem-safe.
func slug(repo string) string {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return "repo"
	}
	var b strings.Builder
	for _, r := range repo {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	return b.String()
}

// mirrorFence is the code-block language tag wrapping the machine-readable
// record inside a mirrored GitHub comment (#36) — human markdown above, exact
// record below, so the write-only mirror becomes read-back-able.
const mirrorFence = "wt-record"

var mirrorBlockRe = regexp.MustCompile("(?s)```" + mirrorFence + "\\s*\\n(.*?)\\n```")

// MirrorJSONBlock renders r as a fenced JSON block to append to a mirrored
// comment, so a machine reading the issue back can reconstruct the exact record.
func MirrorJSONBlock(r Record) string {
	r.Session = MirrorSession(r.Session)
	b, _ := json.Marshal(r)
	return "```" + mirrorFence + "\n" + string(b) + "\n```"
}

// mirrorSessionPrefix marks a session as MirrorSession's hash of a token.
const mirrorSessionPrefix = "sha256:"

// MirrorSession is the session a mirrored record carries (#163): a stable hash
// of the token, never the token itself. The raw value is a local agent session
// id (Claude Code names its transcripts after it) and a mirror issue may be
// public; a hash still lets another machine tell sessions apart. Only the
// session whose token hashes to it owns a mirrored record (Self.Owns), so a
// session still owns its own records when it reads them back from the mirror
// (#18), and no other session can. "" (pre-#163) and SessionNone pass through.
// Pure.
func MirrorSession(s string) string {
	if s == "" || s == SessionNone || strings.HasPrefix(s, mirrorSessionPrefix) {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return mirrorSessionPrefix + hex.EncodeToString(sum[:])[:16]
}

// ParseMirroredRecords extracts coord.Records from mirrored comment bodies — the
// read-back half of the --issue mirror (#36). A body with no wt-record block, or
// malformed JSON, is skipped. Pure.
func ParseMirroredRecords(bodies []string) []Record {
	var out []Record
	for _, body := range bodies {
		for _, m := range mirrorBlockRe.FindAllStringSubmatch(body, -1) {
			var r Record
			if json.Unmarshal([]byte(m[1]), &r) == nil && r.ID != "" {
				out = append(out, r)
			}
		}
	}
	return out
}

// MergeByID unions local and remote records, de-duped by ID (local wins). Order
// is all local, then remote records whose ID isn't already present — so a
// machine folds cross-machine mirror records into its own log view without
// double-counting its own echoed-back announces (#36). Pure.
func MergeByID(local, remote []Record) []Record {
	seen := make(map[string]bool, len(local))
	out := make([]Record, 0, len(local)+len(remote))
	for _, r := range local {
		seen[r.ID] = true
		out = append(out, r)
	}
	for _, r := range remote {
		if !seen[r.ID] {
			seen[r.ID] = true
			out = append(out, r)
		}
	}
	return out
}

// Append writes r as one JSON line to path, creating parent dirs as needed.
// It holds the log's exclusive lock while it writes (#229): withLockedLog (wt
// prune-coord) reads, truncates and rewrites the file under that lock, and an
// unlocked append landing in between was deleted by the truncate or
// overwritten by the rewrite, a hold included. ⚠ Never call it while holding
// the lock on the same file through another descriptor: flock locks are per
// open file, so it would wait on itself (ReserveBlock writes with appendLocked).
//
// The wait is bounded (lockForWrite, #235). A filesystem that can't lock at
// all (lock.Unsupported) gets the unlocked O_APPEND write wt made before
// #229, with one warning: every locker fails the same way there, so no prune
// can rewrite the log under it, and refusing stopped announce and ack.
func Append(path string, r Record) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	switch err := lockForWrite(f, path); {
	case err == nil:
		defer lock.Release(f)
	case lock.Unsupported(err):
		noLockOnce.Do(func() {
			fmt.Fprintf(lockNotices, "wt: warning: %v (this filesystem can't lock); writing without the lock\n", err) // err names the path
		})
	default:
		return err
	}
	return appendLocked(f, r)
}

// writeLockWait bounds how long a writer waits for a log's lock, and
// writeLockNotice how long before it says it is waiting (#235). Vars so a
// test can shorten them; a prune's rewrite of a real log takes milliseconds.
var (
	writeLockWait   = 30 * time.Second
	writeLockNotice = time.Second
)

// lockNotices is where a writer's lock notices go; exclusiveWithin is the
// lock call. Vars for tests.
var (
	lockNotices     io.Writer = os.Stderr
	exclusiveWithin           = lock.ExclusiveWithin
	sharedWithin              = lock.SharedWithin
	noLockOnce      sync.Once
)

// lockForWrite takes f's exclusive lock for a writer (Append, ReserveBlock,
// withLockedLog). Before #235 it waited without limit and without a word: a
// prune-coord stopped with Ctrl-Z, or a block-id whose doc scan hung on a
// network mount, hung every announce and ack (and an agent's tool call) for as
// long as it stayed that way. Now it says it is waiting once the lock stays
// held for writeLockNotice, and gives up at writeLockWait with an error that
// names the log. ⚠ The advice is to RESUME the holder, never kill it: a
// prune killed after its truncate leaves the log empty (#234).
func lockForWrite(f *os.File, path string) error {
	return lockForWriteWithin(f, path, writeLockWait)
}

// lockForWriteWithin is lockForWrite waiting at most wait (PruneBlockLedgers
// shares one deadline across its ledgers).
func lockForWriteWithin(f *os.File, path string, wait time.Duration) error {
	err := exclusiveWithin(f, wait, writeLockNotice, func() {
		fmt.Fprintf(lockNotices, "wt: waiting for the lock on %s (another wt process holds it)\n", path)
	})
	switch {
	case errors.Is(err, lock.ErrTimeout):
		return &lockTimeoutError{fmt.Sprintf("%s stayed locked by another wt process (a prune-coord or block-id stopped with Ctrl-Z, or hung on a network mount?): find it with `lsof %s`, resume it if it was stopped (`fg`, or `kill -CONT <pid>`) and let it finish, then try again. Don't kill it: a prune killed mid-rewrite leaves the log empty", path, path)}
	case err != nil:
		// %w: lock.Unsupported still sees through it (Append's fallback).
		return fmt.Errorf("cannot lock %s: %w", path, err)
	}
	return nil
}

// lockTimeoutError is lockForWrite's deadline error: its own words, and
// lock.ErrTimeout for errors.Is.
type lockTimeoutError struct{ msg string }

func (e *lockTimeoutError) Error() string { return e.msg }
func (e *lockTimeoutError) Unwrap() error { return lock.ErrTimeout }

// AppendIfFree is Append that never waits on the lock (#197 item 2): one
// try, and written=false when another process holds it, so a per-turn hook
// returns at once and marks presence next turn instead. Silent: a filesystem
// that can't lock gets the unlocked O_APPEND write Append makes there, without
// Append's warning (a hook's stderr is the session's). Any other lock error
// writes nothing and is returned.
func AppendIfFree(path string, r Record) (written bool, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return false, err
	}
	defer f.Close()
	// The lock call itself, with no waiting notice: a hook never prints.
	switch lerr := exclusiveWithin(f, 0, 0, nil); {
	case lerr == nil:
		defer lock.Release(f)
	case errors.Is(lerr, lock.ErrTimeout) || errors.Is(lerr, lock.ErrSeenHeld):
		return false, nil // held: next turn
	case !lock.Unsupported(lerr):
		return false, fmt.Errorf("cannot lock %s: %w", path, lerr)
	}
	return true, appendLocked(f, r)
}

// appendLocked writes r as one JSON line at the end of f, whose lock the
// caller holds. f must be opened O_APPEND (Append's and ReserveBlock's both
// are), never seek-then-write: the lock only excludes other lockers, so a
// writer that doesn't lock (an older wt, a no-lock build) could land between
// the seek and the write and be overwritten.
func appendLocked(f *os.File, r Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return err
}

// Load reads every record from path in order. A missing file is not an error
// (no coordination yet) — it returns an empty slice. Malformed lines are
// skipped rather than failing the read (a partial/corrupt line must not blind a
// window to every other announcement).
//
// It reads under a SHARED lock (#234): `wt prune-coord` truncates the log and
// rewrites it under the exclusive lock, and an unlocked read in between saw an
// empty log, so merge-pr's hold gate let a merge through past a hold that never
// left the file. The lock is held only to read the bytes; they are parsed
// after (#234 review: a writer waited on a whole parse). It waits at most
// loadLockWait for a writer (#234 review: a prune stopped with Ctrl-Z blocked
// every reader, the per-turn hooks included), then reads unlocked, as it did
// before #234; LoadForGate refuses instead. A lock that fails (a filesystem
// without flock) reads unlocked too; a prune can't run there either.
// ⚠ Never call it while holding the log's lock through another descriptor:
// flock locks are per open file, so it would wait on itself. withLockedLog
// and ReserveBlock read through their own locked handle (readHeld).
func Load(path string) ([]Record, error) { return loadWithin(path, false, loadLockWait) }

// LoadForGate is Load for merge-pr's hold gate: when the log stays locked for
// the whole wait, a read can't be trusted (the holder may have stopped
// between its truncate and its rewrite), so it returns ErrLogLocked and the
// gate refuses, instead of reading what may be an empty log (#234 review). So
// does any other lock failure but a filesystem that can't lock at all (#235
// review).
func LoadForGate(path string) ([]Record, error) { return loadWithin(path, true, loadLockWait) }

// LoadForHook is Load for the per-turn agent hooks, which wait at most
// hookLoadWait (#197 item 2 review): a hook must return promptly, and the
// presence mark gives far more repositories a log, so a prune stopped
// mid-rewrite (Ctrl-Z) stalled every prompt there for Load's 5s. What it
// reads is advisory, as Load's unlocked read after its wait is.
func LoadForHook(path string) ([]Record, error) { return loadWithin(path, false, hookLoadWait) }

// loadLockWait bounds how long Load waits for a writer, hookLoadWait how long
// LoadForHook does. Vars so a test can shorten them; a prune's rewrite takes
// milliseconds.
var (
	loadLockWait = 5 * time.Second
	hookLoadWait = time.Second
)

// ErrLogLocked is LoadForGate giving up on a log another process kept locked.
var ErrLogLocked = errors.New("the coordination log stayed locked by another wt process (a prune-coord or an append stopped mid-write?)")

// ErrLogUnlockable is LoadForGate failing to lock the log for any other reason
// than a holder or a filesystem that can't lock (#235 review): EIO, say.
var ErrLogUnlockable = errors.New("could not lock the coordination log to read it")

// loadWithin is Load (strict: LoadForGate) waiting at most wait for a writer.
func loadWithin(path string, strict bool, wait time.Duration) ([]Record, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var data []byte
	switch lerr := sharedWithin(f, wait); {
	case lerr == nil:
		data, err = io.ReadAll(f)
		lock.Release(f)
	case strict && errors.Is(lerr, lock.ErrTimeout):
		return nil, ErrLogLocked
	case strict && errors.Is(lerr, lock.ErrSeenHeld):
		return nil, fmt.Errorf("%w (%v)", ErrLogLocked, lerr)
	case strict && !lock.Unsupported(lerr):
		// #235 review: any other lock failure leaves the gate reading what
		// may be a log stopped between its truncate and its rewrite. Only a
		// filesystem that can't lock at all, where no prune can run, reads
		// unlocked.
		return nil, fmt.Errorf("%w: %w", ErrLogUnlockable, lerr)
	default:
		data, err = io.ReadAll(f)
	}
	if err != nil {
		return nil, err
	}
	return parseRecords(data)
}

// readHeld reads the log through f, the handle the caller holds the exclusive
// lock on (#234 review): through its own handle a read can't wait on itself,
// where a shared lock through another descriptor would.
func readHeld(f *os.File) ([]Record, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	return parseRecords(data)
}

// parseRecords reads every record from a log's bytes; see Load.
func parseRecords(data []byte) ([]Record, error) {
	var recs []Record
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var r Record
		if json.Unmarshal([]byte(line), &r) == nil && r.ID != "" {
			recs = append(recs, r)
		}
	}
	return recs, sc.Err()
}

// cleared reports the set of announce ids that have an all-clear record.
func cleared(recs []Record) map[string]bool {
	m := map[string]bool{}
	for _, r := range recs {
		if r.Kind == KindAllClear && r.AckOf != "" {
			m[r.AckOf] = true
		}
	}
	return m
}

// selfAcks is what self's acks waive (#163, #211). An ack counts only for the
// session that made it: another session's ack in the same checkout is not
// self's (it read the announcement, self did not), so one session can never
// consume a hold meant for another (#211's second symptom).
type selfAcks struct {
	mine       map[string]bool // acks self owns (Self.Owns: its own, or the token-less directory fallback)
	preSession map[string]bool // acks with no session, written before the log first carried one
}

// acksOf collects self's acks: the ones self owns (Self.Owns — so a token-less
// shell's acks count for a token-less reader, the directory fallback), plus
// pre-session acks (View.PreSession) in self's checkout. An ack with no session
// written after the log first carried a session is a still-running older wt's —
// possibly another party's — and never waives anything for anyone (#211 review:
// one written a minute earlier, by another session's older wt, waived another
// window's live hold for every session in the checkout). Pure.
func acksOf(recs []Record, v View) selfAcks {
	a := selfAcks{mine: map[string]bool{}, preSession: map[string]bool{}}
	for _, r := range recs {
		if r.Kind != KindAck || r.AckOf == "" {
			continue
		}
		switch v.Attribute(r) {
		case AttrMine, AttrMineFallback:
			a.mine[r.AckOf] = true
		case AttrUnattributable:
			if v.PreSession(r) {
				a.preSession[r.AckOf] = true
			}
		}
	}
	return a
}

// covers reports whether self's acks waive announcement ann at now. A
// pre-session ack counts only for a signal older than UnattributedHorizon: a
// young signal acked that way re-surfaces for every session (the safe
// direction), while the month of pre-upgrade acks every upgraded log carries
// does not flood every inbox. Pure.
func (a selfAcks) covers(ann Record, now time.Time) bool {
	if a.mine[ann.ID] {
		return true
	}
	return a.preSession[ann.ID] && Age(ann, now) > UnattributedHorizon
}

// Announcements returns all announce records (in log order).
func announcements(recs []Record) []Record {
	var out []Record
	for _, r := range recs {
		if r.Kind == KindAnnounce {
			out = append(out, r)
		}
	}
	return out
}

// Inbox returns announcements from OTHER windows, from another session in this
// same checkout (#163), and ones in this checkout wt can't attribute (#211) —
// pre-session history only while younger than UnattributedHorizon, a record
// written by a still-running older wt always — that self has not acked and that
// have not been all-cleared, i.e. the ones needing this session's attention.
// Only self's OWN announcements are excluded (you don't ack yourself).
func Inbox(recs []Record, self Self, now time.Time) []Record {
	v := ViewOf(recs, self)
	cl := cleared(recs)
	acked := acksOf(recs, v)
	var out []Record
	for _, a := range announcements(recs) {
		if v.Owns(a) || cl[a.ID] || acked.covers(a, now) {
			continue
		}
		if v.pastHorizon(a, now) {
			continue // counted by UnattributedBacklog, listed by `wt holds`
		}
		out = append(out, a)
	}
	return out
}

// UnattributedBacklog counts the open, un-acked pre-session announcements in
// self's checkout that are past UnattributedHorizon (#211) — the ones Inbox no
// longer shows — so `wt inbox` can say they exist instead of dropping them
// silently. Pure.
func UnattributedBacklog(recs []Record, self Self, now time.Time) (notes, holds int) {
	v := ViewOf(recs, self)
	cl := cleared(recs)
	acked := acksOf(recs, v)
	for _, a := range announcements(recs) {
		if !v.pastHorizon(a, now) || cl[a.ID] || acked.covers(a, now) {
			continue
		}
		if len(a.Hold) > 0 {
			holds++
		} else {
			notes++
		}
	}
	return notes, holds
}

// PendingHolds returns the subset of this window's inbox (un-acked, un-cleared
// announcements from OTHER windows or sessions) that declare a hold — the ones wt
// should surface proactively before the window acts (the ambient-banner signal).
func PendingHolds(recs []Record, self Self, now time.Time) []Record {
	var out []Record
	for _, a := range Inbox(recs, self, now) {
		if len(a.Hold) > 0 {
			out = append(out, a)
		}
	}
	return out
}

// Acks returns the ack records for a given announce id, in order.
func Acks(recs []Record, announceID string) []Record {
	var out []Record
	for _, r := range recs {
		if r.Kind == KindAck && r.AckOf == announceID {
			out = append(out, r)
		}
	}
	return out
}

// HoldCovers reports whether a declared hold set covers op. An entry matches op
// exactly, matches the family before a ':' scope (entry "kubectl-mutate" covers
// "kubectl-mutate:harbor"), or is the catch-all "*".
func HoldCovers(hold []string, op string) bool {
	for _, h := range hold {
		h = strings.TrimSpace(h)
		if h == "*" || h == op {
			return true
		}
		if strings.HasPrefix(op, h+":") {
			return true
		}
	}
	return false
}

// WindowID picks a STABLE window identity for coordination, resilient to branch
// switches within a checkout (#18). The old identity was the current branch, so
// announcing a `--hold` from branch W then running `merge-pr` after the branch
// flipped (the shared-checkout contamination of #15) made a window self-block on
// its OWN hold: ActiveHolds exempts only holds self.Owns — same window AND same
// session (#163) — so the window half must be stable. WindowID is only that half:
// two sessions in one checkout get the SAME window id, and Self.Session (not this
// function) tells them apart. Precedence:
//
//  1. WT_WINDOW env — explicit, survives dir AND branch changes; set per terminal
//     to pin identity across checkouts (the fix for announcing in one dir and
//     merging from another — within one session; a different agent session is a
//     different party even under the same WT_WINDOW) and to get a short label.
//  2. worktree toplevel PATH (canonical, full) — stable across `git checkout`
//     within a dir (the branch flips, the dir doesn't), so announce + merge from
//     one checkout keep one identity even if the branch changed between them.
//     The FULL path (not its basename) is load-bearing: two distinct working
//     trees that share a dir leaf name — e.g. two `git clone`s both named "me" on
//     different branches, which share one coordination log — must NOT collapse to
//     one identity, or one would silently bypass the other's merge-main hold (the
//     adversarial-verify regression, 2026-07-23). The old branch identity was
//     collision-free only because git enforces one-worktree-per-branch; the path
//     is collision-free by construction.
//  3. current branch — last-resort fallback (the original behavior).
//
// Never returns "" — everything empty degrades to "detached".
func WindowID(env, toplevel, branch string) string {
	if w := strings.TrimSpace(env); w != "" {
		return w
	}
	if t := strings.TrimSpace(toplevel); t != "" {
		return filepath.Clean(t)
	}
	if b := strings.TrimSpace(branch); b != "" {
		return b
	}
	return "detached"
}

// ActiveHolds returns announcements from OTHER windows, another session in this
// checkout (#163), or an unattributable writer in it (#211), whose hold covers
// op, that have not been all-cleared and that self has not acked. These are the
// holds that should block/warn an operation (e.g. merge-pr checking
// "merge-main"). Acking a hold clears it for self — you've acknowledged the
// coordination. Only self.Owns exempts a hold (#18's creator exemption, the
// token-less directory fallback included): a hold wt can't attribute must never
// silently exempt whoever reads it.
func ActiveHolds(recs []Record, self Self, op string, now time.Time) []Record {
	v := ViewOf(recs, self)
	cl := cleared(recs)
	acked := acksOf(recs, v)
	var out []Record
	for _, a := range announcements(recs) {
		if v.Owns(a) || cl[a.ID] || acked.covers(a, now) {
			continue
		}
		if HoldCovers(a.Hold, op) {
			out = append(out, a)
		}
	}
	return out
}

// presenceExpired is PruneRecords' rule for a presence record: only the last
// SharedCheckoutWindow is ever read (#197 item 2), and an undatable one says
// nothing about when. Pure.
func presenceExpired(r Record, now time.Time) bool {
	t, err := time.Parse(time.RFC3339, r.TS)
	return err != nil || now.Sub(t) > SharedCheckoutWindow
}

// ExpiredPresence counts the presence records PruneRecords would drop. doctor
// lists them apart from the prunable records it warns about (#197 item 2
// review): a prompting session writes one an hour, so some expire every day,
// and a warning that never goes away teaches people to ignore it. Pure.
func ExpiredPresence(recs []Record, now time.Time) (n int) {
	for _, r := range recs {
		if r.Kind == KindPresence && presenceExpired(r, now) {
			n++
		}
	}
	return n
}

// PruneRecords returns the log with resolved + expired records removed (#33):
// (a) every announcement that has been all-cleared, together with its acks and
// the all-clear record itself (a completed handshake — no longer live); and (b)
// block-id reservations older than blockMaxAge (they're consumed within
// minutes). Every STILL-OPEN announcement (incl. un-cleared stale holds — the
// operator all-clears those, they're not silently GC'd), its acks, and any
// other record are kept. Pure. dropped = len(recs) - len(kept).
func PruneRecords(recs []Record, now time.Time, blockMaxAge time.Duration) (kept []Record, dropped int) {
	cl := cleared(recs) // announce ids that have an all-clear
	open := openReservation(recs)
	for _, r := range recs {
		drop := false
		switch r.Kind {
		case KindAnnounce:
			drop = cl[r.ID]
		case KindAck, KindAllClear:
			drop = cl[r.AckOf]
		case KindBlockReserve:
			// A written (#35) or abandoned (#160) reservation is a completed
			// handshake — drop it (and its marker below) regardless of age; else
			// drop only when aged out.
			drop = !open(r) || (blockMaxAge > 0 && Age(r, now) > blockMaxAge)
		case KindBlockWritten, KindBlockAbandoned:
			drop = true // the marker is only needed while its reservation lives
		case KindPresence:
			drop = presenceExpired(r, now)
		}
		if !drop {
			kept = append(kept, r)
		}
	}
	return kept, len(recs) - len(kept)
}

// PruneLog GCs the coordination log at path under an exclusive lock (#33): load
// -> PruneRecords -> rewrite the file with only the survivors. Returns how many
// records were dropped. A missing/empty log is a no-op.
func PruneLog(path string, now time.Time, blockMaxAge time.Duration) (dropped int, err error) {
	return pruneLogWithin(path, now, blockMaxAge, writeLockWait)
}

func pruneLogWithin(path string, now time.Time, blockMaxAge, wait time.Duration) (dropped int, err error) {
	err = withLockedLogWithin(path, wait, func(recs []Record) ([]Record, bool) {
		kept, n := PruneRecords(recs, now, blockMaxAge)
		dropped = n
		return kept, n > 0
	})
	return dropped, err
}

// LegacyPrunable returns the open announcements that predate the log's first
// session-stamped record (pre-upgrade history: no session, View.PreSession) and
// gate or show nothing for any reader any more (#211 review), in log order:
//   - a plain one older than UnattributedHorizon: its own checkout stopped
//     showing it, and elsewhere it is an old note nobody acked;
//   - a hold older than UnattributedHorizon (the gate's cap in its own checkout,
//     where it is unattributable) AND older than maxAge (hold_max_age, which
//     every other window applies to it). With maxAge <= 0 a hold never expires
//     for other windows, so it stays.
//
// Undatable and future-dated ones stay (their age can't be measured), and so
// does every record with no session written after the log first carried one (a
// still-running older wt's, maybe live). All-cleared ones are PruneRecords'.
// Pure.
func LegacyPrunable(recs []Record, now time.Time, maxAge time.Duration) []Record {
	ep := sessionEpoch(recs)
	cl := cleared(recs)
	var out []Record
	for _, a := range announcements(recs) {
		if cl[a.ID] || !ep.predates(a) {
			continue
		}
		age := Age(a, now)
		if age <= UnattributedHorizon {
			continue
		}
		if len(a.Hold) > 0 && (maxAge <= 0 || age <= maxAge) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// PruneLegacy is `wt prune-coord --legacy` (#211 review): the one-time cleanup of
// the pre-upgrade backlog. Under the same exclusive lock as PruneLog it finds
// LegacyPrunable's records and, only with apply, rewrites the log without them
// and their acks. It returns the candidates (re-read under the lock, so what it
// drops is exactly what it returns) and how many records it dropped. A missing
// log has none.
func PruneLegacy(path string, now time.Time, maxAge time.Duration, apply bool) (candidates []Record, dropped int, err error) {
	err = withLockedLog(path, func(recs []Record) ([]Record, bool) {
		candidates = LegacyPrunable(recs, now, maxAge)
		if !apply || len(candidates) == 0 {
			return nil, false
		}
		drop := make(map[string]bool, len(candidates))
		for _, a := range candidates {
			drop[a.ID] = true
		}
		var kept []Record
		for _, r := range recs {
			switch {
			case r.Kind == KindAnnounce && drop[r.ID]:
			case (r.Kind == KindAck || r.Kind == KindAllClear) && drop[r.AckOf]:
			default:
				kept = append(kept, r)
			}
		}
		dropped = len(recs) - len(kept)
		return kept, true
	})
	return candidates, dropped, err
}

// withLockedLog runs fn over the log at path under an exclusive lock and, when
// fn says so, rewrites the file with the records it returns. MkdirAll the parent
// (like Append): O_CREATE makes the file but not the dir, and a block-only repo
// may never have created ~/.wt/coordination/ (its block records live in the
// per-file ledgers now, #152) — pruning must not error there.
// lockedLogPause, when set, runs inside withLockedLog between the read and the
// rewrite: a test holds a prune there to prove an Append waits (#229).
var lockedLogPause func()

// lockedLogTruncated, when set, runs inside withLockedLog right after the
// truncate, before the rewrite: the moment an unlocked read saw an empty log
// (#234).
var lockedLogTruncated func()

func withLockedLog(path string, fn func(recs []Record) (kept []Record, rewrite bool)) error {
	return withLockedLogWithin(path, writeLockWait, fn)
}

func withLockedLogWithin(path string, wait time.Duration, fn func(recs []Record) (kept []Record, rewrite bool)) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	lf, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := lockForWriteWithin(lf, path, wait); err != nil {
		return err
	}
	defer lock.Release(lf)

	recs, err := readHeld(lf)
	if err != nil {
		return err
	}
	if lockedLogPause != nil {
		lockedLogPause()
	}
	kept, rewrite := fn(recs)
	if !rewrite {
		return nil
	}
	if _, err := lf.Seek(0, 0); err != nil {
		return err
	}
	if err := lf.Truncate(0); err != nil {
		return err
	}
	if lockedLogTruncated != nil {
		lockedLogTruncated()
	}
	w := bufio.NewWriter(lf)
	for _, r := range kept {
		b, mErr := json.Marshal(r)
		if mErr != nil {
			continue
		}
		if _, err := w.Write(append(b, '\n')); err != nil {
			return err
		}
	}
	return w.Flush()
}

// ActiveHoldsAt splits ActiveHolds into fresh vs stale by age (#32). A hold
// older than its limit is `stale` — aged out, almost always a crashed or
// forgotten window — and callers should WARN rather than hard-block on it, so a
// dead window's --hold can't wedge everyone's merge-pr forever. The limit is
// View.HoldLimit: maxAge (<= 0 disables expiry, the pre-#32 behavior), or for a
// pre-session record in self's checkout UnattributedHorizon at the latest (#211),
// the same bound inbox and the per-turn hook use, so the gate never blocks on
// pre-upgrade history they no longer show. A record with no session written
// after the log first carried one is a still-running older wt's hold and gets
// maxAge, as another window's does. Undatable and future-dated holds stay fresh
// (Age is 0 or negative): the safe direction. Pure.
func ActiveHoldsAt(recs []Record, self Self, op string, now time.Time, maxAge time.Duration) (fresh, stale []Record) {
	v := ViewOf(recs, self)
	for _, a := range ActiveHolds(recs, self, op, now) {
		if limit, _ := v.HoldLimit(a, maxAge); limit > 0 && Age(a, now) > limit {
			stale = append(stale, a)
		} else {
			fresh = append(fresh, a)
		}
	}
	return fresh, stale
}

// GatingHolds returns the ids of the announcements whose hold (on any op) still
// gates self: what ActiveHoldsAt calls fresh, for every op at once — not self's
// own (Self.Owns), not all-cleared, not waived by self's acks, and not past
// View.HoldLimit. `wt holds` never folds one of these behind a count (#211
// review). Pure.
func GatingHolds(recs []Record, self Self, now time.Time, maxAge time.Duration) map[string]bool {
	v := ViewOf(recs, self)
	cl := cleared(recs)
	acked := acksOf(recs, v)
	out := map[string]bool{}
	for _, a := range announcements(recs) {
		if len(a.Hold) == 0 || v.Owns(a) || cl[a.ID] || acked.covers(a, now) {
			continue
		}
		if limit, _ := v.HoldLimit(a, maxAge); limit > 0 && Age(a, now) > limit {
			continue
		}
		out[a.ID] = true
	}
	return out
}

// NoSessionOpen returns every open (not all-cleared) announcement with no
// session at all, in any window: what `wt prune-coord --legacy` weighs, of which
// LegacyPrunable is the part nothing needs. Pure.
func NoSessionOpen(recs []Record) []Record {
	cl := cleared(recs)
	var out []Record
	for _, a := range announcements(recs) {
		if a.Session == "" && !cl[a.ID] {
			out = append(out, a)
		}
	}
	return out
}

// OwnOpenAnnouncements returns THIS session's own announcements in this
// checkout that have not been all-cleared — the holds/announcements you still
// own and can `wt all-clear` (#34). Includes both hold and plain announcements,
// and the token-less directory fallback (Self.Owns; `wt holds` marks those, since
// wt can't prove them); excludes cleared ones, another session's (#163) and
// unattributable ones (#211).
func OwnOpenAnnouncements(recs []Record, self Self) []Record {
	cl := cleared(recs)
	var out []Record
	for _, a := range announcements(recs) {
		if self.Owns(a) && !cl[a.ID] {
			out = append(out, a)
		}
	}
	return out
}

// OpenFromWindow returns the open (not all-cleared) announcements, holds
// among them, written from window by any session (#262: what a checkout's
// old per-worktree log still holds). Pure.
func OpenFromWindow(recs []Record, window string) []Record {
	cl := cleared(recs)
	var out []Record
	for _, a := range announcements(recs) {
		if a.Window == window && !cl[a.ID] {
			out = append(out, a)
		}
	}
	return out
}

// SameCheckoutOpen returns the open (not all-cleared) announcements under self's
// window from provably another session in this same checkout (#163). `wt holds`
// names them so reading your holds reveals a second party instead of silently
// omitting it. Pure.
func SameCheckoutOpen(recs []Record, self Self) []Record {
	cl := cleared(recs)
	var out []Record
	for _, a := range announcements(recs) {
		if self.SharesCheckout(a) && !cl[a.ID] {
			out = append(out, a)
		}
	}
	return out
}

// UnattributedOpen returns the open (not all-cleared) announcements in self's
// checkout that wt can't attribute to any session (#211): written by a wt
// without session support, before the upgrade or by one still running. `wt
// holds` lists them apart from yours, with no all-clear lines. Pure.
func UnattributedOpen(recs []Record, self Self) []Record {
	cl := cleared(recs)
	var out []Record
	for _, a := range announcements(recs) {
		if self.Unattributed(a) && !cl[a.ID] {
			out = append(out, a)
		}
	}
	return out
}

// SharedCheckoutWindow bounds how recent another session's activity under this
// checkout must be for wt doctor / wt status to warn that the checkout is shared
// (#163). Matches the default hold_max_age.
const SharedCheckoutWindow = 24 * time.Hour

// SessionActivity summarizes one other session's records under self's window.
type SessionActivity struct {
	Session string    `json:"session"`
	Records int       `json:"records"`
	Last    time.Time `json:"last"`
	// Name and Status: the session's, when it is live on this machine
	// (NameLive, #250); empty when it isn't listed, or the listing is unread.
	Name   string `json:"name,omitempty"`
	Status string `json:"status,omitempty"`
}

// NameLive fills Name and Status for each of others that lookup finds live
// (#250: the caller's `claude agents` listing). A token-less session is never
// looked up, and nil names none. Annotation only: a session lookup doesn't
// find stays listed.
func NameLive(others []SessionActivity, lookup func(session string) (name, status string, ok bool)) {
	if lookup == nil {
		return
	}
	for i := range others {
		if others[i].Session == "" || others[i].Session == SessionNone {
			continue
		}
		if name, status, ok := lookup(others[i].Session); ok {
			others[i].Name, others[i].Status = name, status
		}
	}
}

// OtherSessions reports the sessions OTHER than self's that wrote records under
// self's window within `within` of now (within <= 0 → any age) — evidence that
// another session shares this checkout (#163). A pre-#163 record carries no
// session and names no party, so it is skipped; so is everything when self has
// no session (a zero Self). A session whose only evidence is presence marks
// counts while its latest is within PresenceLive. One entry per session, most
// recent first. Pure.
func OtherSessions(recs []Record, self Self, now time.Time, within time.Duration) []SessionActivity {
	if self.Session == "" {
		return nil
	}
	idx := map[string]int{}
	var out []SessionActivity
	var live []bool
	for _, r := range recs {
		if !self.SharesCheckout(r) {
			continue // another window, self's own session, or a pre-#163 record
		}
		t, err := time.Parse(time.RFC3339, r.TS)
		if err != nil {
			continue // undatable — can't call it recent
		}
		if within > 0 && now.Sub(t) > within {
			continue
		}
		i, ok := idx[r.Session]
		if !ok {
			idx[r.Session] = len(out)
			out = append(out, SessionActivity{Session: r.Session, Last: t})
			live = append(live, false)
			i = len(out) - 1
		}
		out[i].Records++
		live[i] = live[i] || !presenceStale(r, t, now)
		if t.After(out[i].Last) {
			out[i].Last = t
		}
	}
	kept := out[:0]
	for i, s := range out {
		if live[i] {
			kept = append(kept, s)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].Last.After(kept[j].Last) })
	return kept
}

// CheckoutActivity is every record that can show a session at work in a
// checkout, for OtherSessions: the coordination log's, and the block ledgers'
// written in this repository (#197 item 2). Block reservations live in the
// per-file ledgers, not the log, so a session whose only records were
// reservations was invisible to the shared-checkout warning, `wt status
// --json` and doctor. ⚠ The ledgers are machine-wide while the log is the
// repository's, and a pinned WT_WINDOW names one window in several
// repositories, so a ledger record counts only when its Repo is repo (#197
// review: another repo's reservation read as this checkout's). Pure;
// logRecs is not changed.
func CheckoutActivity(logRecs, ledgerRecs []Record, repo string) []Record {
	out := append([]Record(nil), logRecs...)
	for _, r := range ledgerRecs {
		if r.Repo == repo {
			out = append(out, r)
		}
	}
	return out
}

// RecentBlockLedgers reads the block ledgers under home touched within
// `within` of now, for the advisory shared-checkout signal (#197 review): a
// ledger untouched for longer can't hold a record that recent, and a ledger
// another process holds locked is read without waiting (Load waited up to
// loadLockWait for each, which stalled every `wt status --json` and MCP
// wt_status by that much per stuck ledger).
func RecentBlockLedgers(home string, now time.Time, within time.Duration) []Record {
	if home == "" {
		return nil
	}
	entries, err := os.ReadDir(BlocksDir(home))
	if err != nil {
		return nil
	}
	var recs []Record
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if info, ierr := e.Info(); ierr != nil || now.Sub(info.ModTime()) > within {
			continue
		}
		if rs, err := loadWithin(filepath.Join(BlocksDir(home), e.Name()), false, 0); err == nil {
			recs = append(recs, rs...)
		}
	}
	return recs
}

// cutRunes is s cut to at most n runes, the cut marked with "…". Pure.
func cutRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// SharedCheckoutWarning renders the wt doctor / wt status warning for other
// sessions using self's checkout (#163): two lines, who and the remedy. "" when
// there are none. others is OtherSessions' output (most recent first). The only
// remedy is a separate worktree: a distinct WT_WINDOW splits the coordination
// identity but not the tree, and it would also hide the other session from the
// single-worktree per-turn hook. Pure.
func SharedCheckoutWarning(others []SessionActivity, self Self, now time.Time) string {
	if len(others) == 0 {
		return ""
	}
	who := "another session was"
	if len(others) > 1 {
		who = fmt.Sprintf("%d other sessions were", len(others))
	}
	latest := others[0]
	you := ShortSession(self.Session)
	if self.Session == SessionNone {
		you += " (set WT_SESSION)"
	}
	// #197 item 2 review: a /clear, --fork-session or restart mints a new id,
	// so the session before it reads as another one. Said only between two
	// tagged sessions, as the hold gate's hint is.
	// #250: a session live on this machine is named as SendMessage addresses
	// it, in place of its id; the name gets what line 1's 160 runes leave, 8
	// to 24 (#251 round 4: a token-less self and a 24-rune name ran it to
	// 181). A live session is not this one before a /clear (the listing keys
	// a session by its current id), so the hint needs a tagged session that
	// isn't listed live (#251 round 3: an older one, when the latest is).
	line1 := func(latestName string) string {
		return fmt.Sprintf("checkout shared — %s active in THIS checkout in the last %dh (latest: %s, %s); you: %s.",
			who, int(SharedCheckoutWindow.Hours()), latestName, ago(now.Sub(latest.Last)), you)
	}
	latestName := ShortSession(latest.Session)
	if latest.Name != "" {
		room := 160 - len([]rune(line1("live ``")))
		latestName = "live `" + cutRunes(latest.Name, max(8, min(24, room))) + "`"
	}
	end := "."
	if self.Session != SessionNone && len(others) == 1 && latest.Session != SessionNone && latest.Name == "" {
		end = "; or it was you, before a /clear."
	}
	for _, o := range others {
		if len(others) > 1 && self.Session != SessionNone && o.Session != SessionNone && o.Name == "" {
			end = "; one may be you, before a /clear."
		}
	}
	return line1(latestName) + "\n  One working tree, no file-level warning between you: give one its own worktree (`wt new <branch>`); its holds: `wt inbox`" + end
}

// Thresholds for HoldLooksOrphaned (#163). A hold this old, or whose session has
// written nothing for this long, has probably outlived the session that placed
// it. Both sit well inside the default hold_max_age (24h), past which a hold
// stops blocking at all.
const (
	HoldOrphanAge    = 12 * time.Hour
	HoldOrphanSilent = 4 * time.Hour
)

// HoldLooksOrphaned reports whether hold h looks abandoned by the session that
// placed it, and why: it is HoldOrphanAge old, or that session (h's window AND
// session, the hold itself included) has written nothing for HoldOrphanSilent.
// It is the ONLY condition under which wt suggests `wt all-clear` for a hold that
// still gates: all-clear releases the hold for EVERY window, while `wt ack`
// waives it only for the reader, so a live session's hold is acked, never
// cleared. An undatable hold is not called orphaned. Pure.
func HoldLooksOrphaned(recs []Record, h Record, now time.Time) (orphaned bool, why string) {
	placed, err := time.Parse(time.RFC3339, h.TS)
	if err != nil {
		return false, ""
	}
	if age := now.Sub(placed); age >= HoldOrphanAge {
		return true, "placed " + ago(age)
	}
	last := placed
	for _, r := range recs {
		if r.Window != h.Window || r.Session != h.Session {
			continue
		}
		if t, err := time.Parse(time.RFC3339, r.TS); err == nil && t.After(last) {
			last = t
		}
	}
	if silent := now.Sub(last); silent >= HoldOrphanSilent {
		return true, "its session last wrote " + ago(silent)
	}
	return false, ""
}

// ago is a compact age for messages built in this package.
func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// InboxClearAmbiguous reports whether an empty inbox must NOT be presented as a
// bare "inbox clear" (#163): this session has no session token (SessionNone),
// yet a session-tagged record was written under its window within
// SharedCheckoutWindow — so other sessions are actively posting from this
// checkout, and any token-less one doing the same is indistinguishable from this
// one. A hedge beats a false negative; bounding it by recency keeps an old,
// long-finished session from hedging every token-less inbox forever (a permanent
// hedge teaches people to ignore it). Pure.
func InboxClearAmbiguous(recs []Record, self Self, now time.Time) bool {
	if self.Session != SessionNone {
		return false
	}
	for _, r := range recs {
		if !self.SharesCheckout(r) {
			continue // another window, a token-less writer (indistinguishable), or pre-#163
		}
		if t, err := time.Parse(time.RFC3339, r.TS); err == nil && now.Sub(t) <= SharedCheckoutWindow && !presenceStale(r, t, now) {
			return true
		}
	}
	return false
}

// OwnBlockReservations returns self's open block-id reservations, newest
// first: the ids you hold (and may not have written yet), for `wt holds` (#34).
// Owned by session (#197, ReservationIsMine), so another session's in this
// checkout (#163), or one no session can be proven for (#211), is not yours.
func OwnBlockReservations(recs []Record, self Self) []Record {
	open := openReservation(recs)
	var out []Record
	for _, r := range recs {
		if r.Kind == KindBlockReserve && self.ReservationIsMine(r) && open(r) {
			out = append(out, r) // hide reservations you've written (#35) or abandoned (#160)
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// NewID derives a short, log-sortable id from a timestamp (nanos, base36).
func NewID(t time.Time) string {
	return strconv.FormatInt(t.UnixNano(), 36)
}

// Age returns how old a record is relative to now (0 if TS is unparseable).
func Age(r Record, now time.Time) time.Duration {
	t, err := time.Parse(time.RFC3339, r.TS)
	if err != nil {
		return 0
	}
	return now.Sub(t)
}

// NextBlock returns the next append-log block id for file: one past the max of
// (a) every block-reserve record for file already on the coordination log and
// (b) fileMax — the highest block id already written in the target file itself.
// Seeding from fileMax is what lets wt take over allocation for a file that
// predates it (existing NEWEST-55 in the doc → next is 56, not 1). Pure.
func NextBlock(recs []Record, file string, fileMax int, now time.Time, ttl time.Duration) int {
	consumed := consumedBlocks(recs)
	abandoned := abandonedReservationIDs(recs)
	max := fileMax
	for _, r := range recs {
		if r.Kind != KindBlockReserve || r.File != file || r.Block <= max {
			continue
		}
		if abandoned(r) {
			continue // #160: THIS reservation was abandoned → free its id NOW (per-record)
		}
		// Count a reservation only if it's still live (younger than ttl) or has
		// been written (a written id is also ≤ fileMax, so this is belt-and-braces).
		// A stale, never-written reservation is skipped — its id is freed for reuse
		// instead of permanently burned (#35). ttl<=0 disables aging (count all).
		fresh := ttl <= 0 || Age(r, now) <= ttl
		if fresh || consumed[r.File][r.Block] {
			max = r.Block
		}
	}
	return max + 1
}

// consumedBlocks indexes (file → block → true) for every reservation that has a
// block-written terminal record (#35). A written pair is resolved: it no longer
// signals an imminent prepend and can be pruned. Pure.
func consumedBlocks(recs []Record) map[string]map[int]bool {
	return blockMarkers(recs, KindBlockWritten)
}

// openReservation returns whether a block reservation is still open: not
// abandoned (#160) and not written (#35). A marker closes the reservation its
// AckOf names AND whose file and block it carries (#197 review): keyed by
// (file, block), one written marker also closed every LATER reservation that
// reused the number, so a dead reservation's owner could mark another
// session's live one. A written marker with no AckOf (an older wt) still
// closes by (file, block). NextBlock reads abandonment the same way
// (abandonedReservationIDs). Pure.
func openReservation(recs []Record) func(Record) bool {
	type closer struct {
		id, file string
		block    int
	}
	closed := map[closer]bool{} // a marker closes the reservation it names AND whose file and block it carries (#197 re-review)
	legacy := map[string]map[int]bool{}
	for _, r := range recs {
		if r.Kind != KindBlockWritten && r.Kind != KindBlockAbandoned {
			continue
		}
		if r.AckOf != "" {
			closed[closer{r.AckOf, r.File, r.Block}] = true
			continue
		}
		if r.Kind == KindBlockAbandoned {
			continue // an abandon always names its reservation (#160)
		}
		if r.File == "" {
			continue
		}
		if legacy[r.File] == nil {
			legacy[r.File] = map[int]bool{}
		}
		legacy[r.File][r.Block] = true
	}
	return func(r Record) bool {
		return !closed[closer{r.ID, r.File, r.Block}] && !legacy[r.File][r.Block]
	}
}

// OwnClosedReservation is how self's newest reservation of (file, block) was
// closed when none of self's is open: KindBlockWritten, KindBlockAbandoned,
// ClosedByLegacyMarker, or "" when self has none (#197 re-review: a retried
// --written was told to reserve a new id for a block already written). Pure.
func OwnClosedReservation(recs []Record, self Self, file string, block int) string {
	var mine Record
	ok := false
	for _, r := range recs {
		if r.Kind == KindBlockReserve && r.File == file && r.Block == block && self.ReservationIsMine(r) {
			mine, ok = r, true
		}
	}
	if !ok {
		return ""
	}
	state := ""
	for _, m := range recs {
		if (m.Kind == KindBlockWritten || m.Kind == KindBlockAbandoned) && m.AckOf == mine.ID && m.File == file && m.Block == block {
			state = m.Kind
		}
	}
	if state == "" && !openReservation(recs)(mine) {
		state = ClosedByLegacyMarker
	}
	return state
}

// ClosedByLegacyMarker is OwnClosedReservation's answer when self's
// reservation was closed by an older wt's written marker for the same (file,
// block), which names no reservation: someone else may have written a block
// of the same number (#197 re-review).
const ClosedByLegacyMarker = "closed-by-legacy-marker"

// abandonedReservationIDs is the set of RESERVATION record IDs that have a
// block-abandoned marker (#160). Keyed by the reservation's record ID (the abandon
// record's AckOf) — NOT (file, block) like consumed — because --abandon FREES the
// id for reuse: a LATER reservation of the same number is a DIFFERENT record and
// must stay live, not be silently masked by the old abandonment (which would
// re-introduce the exact same-id collision block-id exists to prevent). Pure.
func abandonedReservationIDs(recs []Record) func(Record) bool {
	type key struct {
		id, file string
		block    int
	}
	out := map[key]bool{}
	for _, r := range recs {
		if r.Kind == KindBlockAbandoned && r.AckOf != "" {
			out[key{r.AckOf, r.File, r.Block}] = true
		}
	}
	// #197 re-review: keyed by the reservation's id AND its file and block, as
	// openReservation is, so NextBlock and the views agree when two
	// reservations happen to share an id (NewID is stamped before the lock).
	return func(r Record) bool { return out[key{r.ID, r.File, r.Block}] }
}

// blockMarkers indexes (file → block → true) for every record of the given
// terminal kind. Pure.
func blockMarkers(recs []Record, kind string) map[string]map[int]bool {
	out := map[string]map[int]bool{}
	for _, r := range recs {
		if r.Kind != kind || r.File == "" {
			continue
		}
		if out[r.File] == nil {
			out[r.File] = map[int]bool{}
		}
		out[r.File][r.Block] = true
	}
	return out
}

// FindOwnReservation returns self's newest OPEN block-reserve for (file,
// block), for linking a block-written or block-abandoned record back to it.
// Only one self.ReservationIsMine (#197): marking another session's
// reservation abandoned freed its id while that session was about to write
// it, and the next reservation handed the same id out twice. And only an open
// one (#197 review): a reservation already abandoned or written is no handle
// on the same number re-reserved by someone else. Pure.
func FindOwnReservation(recs []Record, self Self, file string, block int) (Record, bool) {
	return findReservation(recs, file, block, self.ReservationIsMine)
}

// FindReservation returns the newest open block-reserve for (file, block),
// whoever made it: what the refusal names when it isn't self's (#197). Pure.
func FindReservation(recs []Record, file string, block int) (Record, bool) {
	return findReservation(recs, file, block, func(Record) bool { return true })
}

func findReservation(recs []Record, file string, block int, keep func(Record) bool) (Record, bool) {
	open := openReservation(recs)
	var found Record
	ok := false
	for _, r := range recs {
		if r.Kind == KindBlockReserve && r.File == file && r.Block == block && open(r) && keep(r) {
			found = r // log is append-order; last match is newest
			ok = true
		}
	}
	return found, ok
}

// RecentBlockReservations returns block-reserve records that are not self's
// and are younger than maxAge — the "a prepend is imminent, don't anchor on the
// same header" signal for wt status. Self's own reservations are excluded (you
// know your own); another session's in this checkout is shown (#197). Newest
// first. Pure.
func RecentBlockReservations(recs []Record, self Self, now time.Time, maxAge time.Duration) []Record {
	open := openReservation(recs)
	var out []Record
	for _, r := range recs {
		if r.Kind != KindBlockReserve || self.Owns(r) {
			continue // your own token from another checkout stays: a subagent's prepend is still imminent (#197 re-review)
		}
		if !open(r) {
			continue // written (#35) or abandoned (#160) → no longer imminent
		}
		if Age(r, now) <= maxAge {
			out = append(out, r)
		}
	}
	// Newest first: the log is append-order (oldest first), so reverse.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// ReserveBlock atomically allocates and records the next block id for file.
//
// It holds an EXCLUSIVE advisory lock (flock) on the coordination log across
// the whole read-modify-write — (load reservations → evaluate fileMax → append)
// — so two windows calling it concurrently can never allocate the same id.
// Append takes the same lock for its one write (#229), but block ids need the
// lock held across the read AND the write, because they're a read-then-write
// allocation. Its record goes through this handle (appendLocked), never Append,
// which would wait on this lock. The handle is O_APPEND, so a writer that
// doesn't lock (an older wt, a build where the lock is a no-op) can't have its
// record overwritten by this write.
//
// fileMax is a closure so the doc scan runs UNDER the lock (it sees the latest
// on-disk content, e.g. a block another window just wrote). Nil fileMax => 0.
// r should be a fresh record (ID/TS/Window/Repo set); Kind/File/Block are set
// here. Returns the completed record whose .Block is the reserved id.
func ReserveBlock(path string, r Record, file string, fileMax func() (int, error)) (Record, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return Record{}, err
	}
	lf, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return Record{}, err
	}
	defer lf.Close()
	if err := lockForWrite(lf, path); err != nil {
		return Record{}, err
	}
	defer lock.Release(lf)

	recs, err := readHeld(lf)
	if err != nil {
		return Record{}, err
	}
	fm := 0
	if fileMax != nil {
		if fm, err = fileMax(); err != nil {
			return Record{}, err
		}
	}
	r.Kind = KindBlockReserve
	r.File = file
	r.Block = NextBlock(recs, file, fm, time.Now(), DefaultBlockReserveTTL)
	if err := appendLocked(lf, r); err != nil { // the lock is held: Append would wait on it (#229)
		return Record{}, err
	}
	return r, nil
}

// BlocksDir is where per-file block-id ledgers live under ~/.wt.
func BlocksDir(home string) string { return filepath.Join(home, ".wt", "blocks") }

// BlockLedgerPath is the per-FILE block-reservation ledger for absFile (#152).
// block-id coordinates on the shared append-log, NOT the repo: two windows in
// DIFFERENT repos editing the same file must share ONE reservation namespace and
// ONE lock, or they hand out the same id (the per-repo coord log can't — each repo
// has its own, so cross-repo reservations are invisible to each other). Keyed by a
// hash of the absolute path so any window, in any repo, resolves the same ledger.
// The readable basename prefix is for humans debugging ~/.wt/blocks.
func BlockLedgerPath(home, absFile string) string {
	sum := sha256.Sum256([]byte(absFile))
	name := slug(filepath.Base(absFile)) + "-" + hex.EncodeToString(sum[:])[:12] + ".jsonl"
	return filepath.Join(BlocksDir(home), name)
}

// PruneBlockLedgers GCs every per-file block ledger under home (#152 review): the
// same age-based drop PruneLog applies to the per-repo log, applied to each ledger,
// so relocating block records to ledgers didn't strand them beyond the #33/#35 GC
// (each written or aged-out reservation is dropped). Returns total records dropped.
// Missing dir → (0, nil, nil). A ledger another process keeps locked doesn't
// stop the rest (#235 review: the first failure left every ledger after it
// unpruned): the ledgers share ONE writers' deadline (each waiting its own
// would cost writeLockWait per held ledger), locked lists the ones still held
// at it, and any other failure comes back in err, joined.
func PruneBlockLedgers(home string, now time.Time, blockMaxAge time.Duration) (dropped int, locked []string, err error) {
	entries, rerr := os.ReadDir(BlocksDir(home))
	if rerr != nil {
		if os.IsNotExist(rerr) {
			return 0, nil, nil
		}
		return 0, nil, rerr
	}
	deadline := time.Now().Add(writeLockWait)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(BlocksDir(home), e.Name())
		d, perr := pruneLogWithin(path, now, blockMaxAge, max(time.Until(deadline), 0))
		switch {
		case errors.Is(perr, lock.ErrTimeout):
			locked = append(locked, path)
		case perr != nil:
			err = errors.Join(err, perr)
		default:
			dropped += d
		}
	}
	return dropped, locked, err
}

// LoadBlockLedgers reads every per-file block ledger this machine has coordinated
// on, so the wt-status banner + `wt holds` surface block reservations regardless of
// which repo made them. Missing dir / unreadable ledger → skipped (best-effort).
func LoadBlockLedgers(home string) []Record {
	entries, err := os.ReadDir(BlocksDir(home))
	if err != nil {
		return nil
	}
	var recs []Record
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if rs, err := Load(filepath.Join(BlocksDir(home), e.Name())); err == nil {
			recs = append(recs, rs...)
		}
	}
	return recs
}
