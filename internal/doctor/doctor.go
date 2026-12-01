// Package doctor runs preflight checks for wt.
package doctor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/eharriett0/wt/internal/collide"
	"github.com/eharriett0/wt/internal/config"
	"github.com/eharriett0/wt/internal/coord"
	"github.com/eharriett0/wt/internal/ghx"
	"github.com/eharriett0/wt/internal/gitx"
	"github.com/eharriett0/wt/internal/hooks"
	"github.com/eharriett0/wt/internal/peers"
	"github.com/eharriett0/wt/internal/ui"
)

// livePeers is peers.Live; a var so a test can say which sessions are live
// (#250).
var livePeers = peers.Live

// livePeerName is coord.NameLive's lookup: the `claude agents` listing, where
// a listing wt can't read names nobody.
func livePeerName(session string) (name, status string, ok bool) {
	live, read := livePeers()
	if !read {
		return "", "", false
	}
	p, ok := live[session]
	return p.Name, p.Status, ok
}

// pruneBlockMaxAge mirrors `wt prune-coord`'s default so the prunable-record
// preview in `wt doctor` matches what a prune would actually drop.
const pruneBlockMaxAge = 24 * time.Hour

// Report is the machine-readable form of a doctor run (`wt doctor --json`).
type Report struct {
	Healthy bool `json:"healthy"` // false only when a hard prerequisite is missing

	Git      bool   `json:"git"`
	Repo     string `json:"repo"` // "" when not in a git repository
	GH       bool   `json:"gh"`
	GHAuthed bool   `json:"gh_authed"`
	// A check that did not pass outright is read per host (#183, and #203 for one
	// scoped to the repo's host): each host's state (ok / failed / timeout /
	// unreachable / unknown, decided by its active account) and, from gh 2.81+,
	// gh's own error for it. Both stay empty for a check that passed.
	GHHosts       []ghx.HostAuth `json:"gh_hosts,omitempty"`
	GHAuthUnknown bool           `json:"gh_auth_unknown,omitempty"` // that check proved nothing either way

	Config      map[string]string `json:"config,omitempty"`          // all resolved settings
	Structured  []DocCheck        `json:"structured_docs,omitempty"` // regex validation per structured_doc
	UnknownKeys []string          `json:"unknown_keys,omitempty"`    // unrecognized .wt.conf keys

	Coord     *CoordHealth `json:"coord,omitempty"`
	Preflight *Preflight   `json:"preflight,omitempty"`

	Upstream       []UpstreamCheck `json:"upstream_checks,omitempty"` // worktree branches tracking the base / no upstream (#76)
	StaleCheckouts []StaleCheckout `json:"stale_checkouts,omitempty"` // base-branch checkouts, dirty + far behind, poisoning collision checks (#87)
	HooksInstalled *bool           `json:"hooks_installed,omitempty"` // wt pre-push guard present in this repo (#76)
}

// StaleCheckout flags a worktree checked out ON the base branch that is dirty
// AND far behind origin/base (#87) — very likely rot. Its uncommitted edits
// surface as an active (HIGH) window in any `wt check`/`status` that touches one
// of them; `wt check` correctly still flags them (a dirty checkout can hold real
// work, so they are never hidden), but nothing else nudges you to clean the
// checkout up. This probe names it so the root cause gets fixed.
type StaleCheckout struct {
	Path       string `json:"path"`
	Branch     string `json:"branch"`      // == base
	BehindBase int    `json:"behind_base"` // commits origin/base is ahead
	DirtyFiles int    `json:"dirty_files"` // uncommitted changes in the checkout
	Severity   string `json:"severity"`    // "warn"
}

// UpstreamCheck flags a worktree whose branch tracks the BASE ref — under
// push.default=upstream/tracking a bare `git push` there aims at the base branch
// (though the wt pre-push guard still blocks it), while under simple it refuses
// on the name mismatch — or has no upstream at all (#76, #138).
type UpstreamCheck struct {
	Path        string `json:"path"`
	Branch      string `json:"branch"`
	Upstream    string `json:"upstream,omitempty"`     // e.g. "origin/main"; "" when none
	Issue       string `json:"issue"`                  // "tracks_base" | "no_upstream"
	Severity    string `json:"severity"`               // "warn" | "info"
	PushDefault string `json:"push_default,omitempty"` // effective push.default; "" = simple (#138)
}

// DocCheck is one structured_doc's compiled-regex status.
type DocCheck struct {
	Doc   string `json:"doc"`
	Regex string `json:"regex"`
	OK    bool   `json:"ok"`
	Err   string `json:"err,omitempty"`
}

// CoordHealth summarizes the shared coordination log's state.
type CoordHealth struct {
	Path             string `json:"path"`
	Exists           bool   `json:"exists"`
	Readable         bool   `json:"readable"`
	Records          int    `json:"records"`
	OwnOpen          int    `json:"own_open_announcements"`
	OwnBlockReserves int    `json:"own_block_reservations"`
	Prunable         int    `json:"prunable"` // presence marks not included: PresenceExpired
	// Presence marks older than a day (#197 item 2): `wt prune-coord` drops
	// them too, but they are listed, not warned about.
	PresenceExpired int    `json:"presence_expired"`
	Err             string `json:"err,omitempty"`

	// #163: this process's identity, and any OTHER session recently active
	// under the same window id (coordination records, or this repository's
	// block reservations, #197): it shares this checkout.
	Window        string                  `json:"window"`
	Session       string                  `json:"session"`                  // token, or coord.SessionNone
	SessionSource string                  `json:"session_source,omitempty"` // env var it came from; "" = none set
	OtherSessions []coord.SessionActivity `json:"other_sessions,omitempty"`

	// OldLog: this checkout's log from before #262 still holds open
	// announcements written from here, which nothing reads now (oldLog).
	OldLog *OldLog `json:"old_log,omitempty"`
}

// OldLog is a checkout's coordination log from before #262: Open
// announcements written from this checkout in the last day, not found in
// coord_issue's mirror, are still open there, Holds of them with a hold.
type OldLog struct {
	Path  string `json:"path"`
	Open  int    `json:"open_announcements"`
	Holds int    `json:"holds"`
}

// Preflight is the create-time viability of worktree_root + base branch.
type Preflight struct {
	BaseResolves     bool   `json:"base_resolves"`
	Base             string `json:"base"`
	WorktreeRootOK   bool   `json:"worktree_root_parent_exists"`
	WorktreeRoot     string `json:"worktree_root"`
	WorktreeRootNote string `json:"worktree_root_note,omitempty"`
}

// Run prints a checklist (or JSON) and returns a process exit code (0 healthy,
// 1 if a hard prerequisite is missing).
func Run(c *config.Config, asJSON bool) int {
	rep := build(c)
	if asJSON {
		b, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Println(string(b))
	} else {
		render(rep)
	}
	if !rep.Healthy {
		return 1
	}
	return 0
}

// build assembles the Report — pure aside from the git/gh/fs probes it drives.
func build(c *config.Config) *Report {
	rep := &Report{Healthy: true}

	rep.Git = gitx.Present()
	if !rep.Git {
		rep.Healthy = false
	}
	if c != nil && c.Root != "" {
		rep.Repo = c.Root
	} else {
		rep.Healthy = false
	}
	rep.GH = ghx.Present()
	if rep.GH {
		rep.GHAuthed, rep.GHHosts, rep.GHAuthUnknown = ghAuth(ghx.RepoAuthStatus())
	}

	if c == nil || c.Root == "" {
		return rep
	}

	rep.Config = resolvedConfig(c)
	rep.Structured = validateStructured(c)
	rep.UnknownKeys = unknownKeys(c)
	rep.Coord = coordHealth(c)
	rep.Preflight = preflight(c)
	rep.Upstream = upstreamChecks(c)
	rep.StaleCheckouts = staleCheckouts(c)
	rep.HooksInstalled = hooksInstalled(c)
	// A base-tracking worktree branch is NOT a hard failure (#138): under git's
	// default push.default=simple a bare push refuses on the name mismatch, and
	// the wt pre-push guard blocks a base push regardless — so it's a warn/info,
	// never a ✗ that fails doctor.
	return rep
}

// ghAuth reads doctor's gh verdict from one auth check (#183/#203). Pure.
//
// A check that passed (st.OK: every host checked has a working ACTIVE account) is
// "authenticated", as before. Any other is read per host, scoped to the repo's
// host or not: an UNSCOPED check (no forge host: outside a repo, or a local-path
// origin) asks gh about every configured host, and one unreachable Enterprise host
// fails it for a github.com login that is fine (#183); a SCOPED one can fail
// because the repo's host timed out or could not be reached (#203). Both are the
// #100 false positive when read as "NOT authenticated". So:
//   - a host authenticated → authed; the failing ones are named, not hidden
//   - every host failed to log in, or gh has no host at all → NOT authenticated
//   - otherwise (a timeout, an unreachable host, output wt cannot read) →
//     unknown: nothing was proven about the login, so doctor must not claim
//     "NOT authenticated". A scoped check wt cannot read names its host.
func ghAuth(st ghx.AuthStatus) (authed bool, hosts []ghx.HostAuth, unknown bool) {
	if st.OK {
		return true, nil, false
	}
	if !st.Parsed {
		if st.Host != "" {
			return false, []ghx.HostAuth{{Host: st.Host, State: ghx.HostAuthUnknown}}, true
		}
		return false, nil, true
	}
	for _, h := range st.Hosts {
		switch h.State {
		case ghx.HostAuthOK:
			return true, st.Hosts, false
		case ghx.HostAuthFailed:
		default: // timeout, unknown: no claim about the login
			unknown = true
		}
	}
	return false, st.Hosts, unknown
}

// upstreamChecks flags every worktree whose branch tracks the base ref (under
// push.default=upstream/tracking a bare `git push` there aims at the base, and
// `git pull` merges the base into the branch) or has no upstream at all. Reads
// push.default per-worktree so the severity reflects the config actually in
// effect (#138). The base branch itself legitimately tracks base, so it's
// skipped. `wt new` sets upstreams correctly; the broken ones are ad-hoc
// branches created outside wt (#76).
func upstreamChecks(c *config.Config) []UpstreamCheck {
	refs, err := gitx.WorktreeList()
	if err != nil {
		return nil
	}
	var out []UpstreamCheck
	for _, r := range refs {
		if r.Branch == "" || r.Branch == c.Base {
			continue // detached, or the base branch itself
		}
		merge, _ := gitx.RunDir(r.Path, "config", "--get", "branch."+r.Branch+".merge")
		pushDefault, _ := gitx.RunDir(r.Path, "config", "--get", "push.default")
		issue, sev := classifyUpstream(merge, c.Base, pushDefault)
		if issue == "" {
			continue // tracks its own remote branch — fine
		}
		uc := UpstreamCheck{Path: r.Path, Branch: r.Branch, Issue: issue, Severity: sev}
		if issue == "tracks_base" {
			uc.PushDefault = pushDefault
			remote, _ := gitx.RunDir(r.Path, "config", "--get", "branch."+r.Branch+".remote")
			uc.Upstream = c.Base
			if remote != "" {
				uc.Upstream = remote + "/" + c.Base
			}
		}
		out = append(out, uc)
	}
	return out
}

// staleCheckouts finds every worktree checked out ON the base branch that is
// dirty AND at least collide.StaleBaseBehindThreshold commits behind origin/base
// (#87). That is precisely the checkout whose uncommitted edits poison `wt
// check`/`status` — its diff overlaps almost any file — and which nothing else
// names. A base checkout that is clean, or only slightly behind, is not flagged.
func staleCheckouts(c *config.Config) []StaleCheckout {
	refs, err := gitx.WorktreeList()
	if err != nil {
		return nil
	}
	baseRef := gitx.ResolveRemoteBase(c.Base)
	if baseRef == "" {
		return nil
	}
	var out []StaleCheckout
	for _, r := range refs {
		if r.Branch != c.Base {
			continue // only the base-branch checkout can be this phantom
		}
		if gitx.IsClean(r.Path) {
			continue // a clean checkout has no dirty diff to overlap anything
		}
		headSHA, err := gitx.RunDir(r.Path, "rev-parse", "HEAD")
		if err != nil {
			continue
		}
		behind := gitx.BehindCount(strings.TrimSpace(headSHA), baseRef)
		if _, sev := classifyStaleCheckout(behind); sev == "" {
			continue
		}
		out = append(out, StaleCheckout{
			Path:       r.Path,
			Branch:     r.Branch,
			BehindBase: behind,
			DirtyFiles: dirtyFileCount(r.Path),
			Severity:   "warn",
		})
	}
	return out
}

// classifyStaleCheckout decides whether a dirty base checkout is stale enough to
// report, from how far behind origin/base it is. Pure — the testable core.
// Returns ("","") below the threshold (or when behind couldn't be computed, so a
// git error never manufactures a warning).
func classifyStaleCheckout(behind int) (issue, severity string) {
	if behind >= collide.StaleBaseBehindThreshold {
		return "stale_base_checkout", "warn"
	}
	return "", ""
}

// dirtyFileCount counts uncommitted changes in the worktree at path for the
// report message, untracked files included as IsClean counts them (#208); 0 on
// any error.
func dirtyFileCount(path string) int {
	entries, err := gitx.StatusEntries(path)
	if err != nil {
		return 0
	}
	return len(entries)
}

// classifyUpstream decides a worktree branch's upstream finding from its git
// merge ref (branch.<b>.merge, e.g. "refs/heads/main" or "" for no upstream),
// the base branch, and the effective push.default. Returns ("","") when the
// branch is fine (tracks its own remote branch). Pure — the testable core of the
// #76 check.
//
// Severity for a base-tracking branch turns on push.default, NOT merge_is_deploy
// (#138): a bare `git push` only follows the UPSTREAM ref (→ the base branch)
// under push.default=upstream/tracking. Under simple — git's default since 2.0 —
// it targets the SAME-NAMED remote branch, so a base-tracking feature branch
// REFUSES on the name mismatch rather than silently shipping to the base. And
// the wt pre-push guard blocks a base push regardless. So the old hard ✗ ("a
// bare push lands DIRECTLY on the deploy branch") over-claimed on every repo
// running git's default config: warn only when push.default actually aims at the
// upstream, else report the real, smaller consequence (info).
func classifyUpstream(mergeRef, base, pushDefault string) (issue, severity string) {
	if strings.TrimSpace(mergeRef) == "" {
		return "no_upstream", "info"
	}
	if strings.TrimPrefix(mergeRef, "refs/heads/") != base {
		return "", "" // tracks its own branch — fine
	}
	if pushDefaultFollowsUpstream(pushDefault) {
		return "tracks_base", "warn" // a bare push aims at the base (guard still blocks it)
	}
	return "tracks_base", "info" // simple refuses on the name mismatch; real cost is pull/status
}

// pushDefaultFollowsUpstream reports whether push.default makes a bare `git push`
// follow the branch's UPSTREAM ref rather than its same-named remote branch. Only
// "upstream" and its deprecated alias "tracking" do; "simple" (unset default
// since git 2.0), "current", "matching", "nothing" all key off the branch name.
func pushDefaultFollowsUpstream(v string) bool {
	switch strings.TrimSpace(v) {
	case "upstream", "tracking":
		return true
	}
	return false
}

// hooksInstalled reports whether the wt pre-push base-branch guard is present in
// this repo's shared hooks dir — nil when the git common dir can't be resolved.
func hooksInstalled(c *config.Config) *bool {
	common, err := gitx.CommonDir()
	if err != nil {
		return nil
	}
	v := hooks.PrePushInstalled(common)
	return &v
}

func resolvedConfig(c *config.Config) map[string]string {
	return map[string]string{
		"base":              c.Base,
		"worktree_root":     c.WorktreeRoot,
		"active_work":       c.ActiveWork,
		"prefix":            c.Prefix,
		"link_files":        strings.Join(c.LinkFiles, ","),
		"claim_open_pr":     boolStr(c.ClaimOpenPR),
		"shared_docs":       strings.Join(c.SharedDocs, ","),
		"append_only_paths": strings.Join(c.AppendOnlyPaths, ","),
		"max_age":           ageStr(c.MaxAge, "off"),
		"hold_max_age":      ageStr(c.HoldMaxAge, "never"),
		"merge_is_deploy":   boolStr(c.MergeIsDeploy),
		"merge_min_checks":  config.MinChecksString(c.MergeMinChecks, c.MergeMinChecksBad),
		"coord_issue":       coordIssueStr(c.CoordIssue),
	}
}

func coordIssueStr(n int) string {
	if n <= 0 {
		return "off"
	}
	return fmt.Sprintf("#%d", n)
}

func validateStructured(c *config.Config) []DocCheck {
	if len(c.StructuredDocs) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.StructuredDocs))
	for k := range c.StructuredDocs {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]DocCheck, 0, len(names))
	for _, name := range names {
		re := c.StructuredDocs[name]
		dc := DocCheck{Doc: name, Regex: re, OK: true}
		if _, err := regexp.Compile(re); err != nil {
			dc.OK = false
			dc.Err = err.Error()
		}
		out = append(out, dc)
	}
	return out
}

func unknownKeys(c *config.Config) []string {
	b, err := os.ReadFile(filepath.Join(c.Root, ".wt.conf"))
	if err != nil {
		return nil // no config file → nothing to warn about
	}
	return config.UnknownKeys(config.ParseConf(string(b)))
}

func coordHealth(c *config.Config) *CoordHealth {
	home, _ := os.UserHomeDir()
	path := coord.LogPath(home, repoName(c))
	h := &CoordHealth{Path: path}
	branch, _ := gitx.CurrentBranch()
	// The SAME identity coordCtx builds (cli): window + session (#163).
	self := coord.CurrentSelf(os.Getenv, c.Root, branch)
	h.Window, h.Session = self.Window, self.Session
	_, h.SessionSource = coord.SessionToken(os.Getenv)
	if common, err := gitx.CommonDir(); err == nil && home != "" {
		h.OldLog = oldLog(home, common, c.Root, c.CoordIssue, time.Now()) // #262
	}
	// Block reservations live in per-file ledgers (independent of THIS repo's coord
	// log), so count them regardless of whether the per-repo log exists yet — else a
	// block-only repo reports 0 while `wt holds` shows the reservation (#152).
	// Owned by session like every coordination record (#197).
	var ledger []coord.Record
	if home, herr := os.UserHomeDir(); herr == nil && home != "" {
		ledger = coord.LoadBlockLedgers(home)
		h.OwnBlockReserves = len(coord.OwnBlockReservations(ledger, self))
		_, h.Prunable = coord.PruneRecords(ledger, time.Now(), pruneBlockMaxAge)
	}
	// #197 item 2: another session's block reservations in this checkout (this
	// repository's, coord.CheckoutActivity) are evidence it shares the
	// checkout, with or without a coordination log.
	h.OtherSessions = coord.OtherSessions(coord.CheckoutActivity(nil, ledger, repoName(c)), self, time.Now(), coord.SharedCheckoutWindow)
	coord.NameLive(h.OtherSessions, livePeerName) // #250
	if _, err := os.Stat(path); err != nil {
		return h // per-repo coord log not created yet — ledger reserves already counted
	}
	h.Exists = true
	recs, err := coord.Load(path)
	if err != nil {
		h.Err = err.Error()
		return h
	}
	h.Readable = true
	h.Records = len(recs)
	h.OwnOpen = len(coord.OwnOpenAnnouncements(recs, self))
	h.OtherSessions = coord.OtherSessions(coord.CheckoutActivity(recs, ledger, repoName(c)), self, time.Now(), coord.SharedCheckoutWindow)
	coord.NameLive(h.OtherSessions, livePeerName) // #250
	// One clock for both reads: a mark crossing the day between them made
	// prunable one short (#197 item 2 review).
	now := time.Now()
	if _, p := coord.PruneRecords(recs, now, pruneBlockMaxAge); p > 0 {
		h.PresenceExpired = coord.ExpiredPresence(recs, now)
		h.Prunable += p - h.PresenceExpired
	}
	return h
}

func preflight(c *config.Config) *Preflight {
	p := &Preflight{Base: c.Base, WorktreeRoot: c.WorktreeRoot}

	// Base branch: resolves as a local ref OR a remote-tracking ref.
	p.BaseResolves = refExists(c.Root, c.Base) || refExists(c.Root, "origin/"+c.Base)

	// worktree_root: git worktree add creates the leaf, but its PARENT must
	// already exist. If the root itself exists it's fine; else the parent must.
	if info, err := os.Stat(c.WorktreeRoot); err == nil {
		p.WorktreeRootOK = info.IsDir()
		if !p.WorktreeRootOK {
			p.WorktreeRootNote = "exists but is not a directory"
		}
	} else if _, perr := os.Stat(filepath.Dir(c.WorktreeRoot)); perr == nil {
		p.WorktreeRootOK = true
		p.WorktreeRootNote = "will be created on first `wt new`/`wt claim`"
	} else {
		p.WorktreeRootNote = "parent dir " + filepath.Dir(c.WorktreeRoot) + " does not exist"
	}
	return p
}

// render prints the human checklist.
func render(rep *Report) {
	ui.Banner("wt doctor")

	if rep.Git {
		ui.OK("git — found")
	} else {
		ui.Err("git — NOT FOUND on PATH (required)")
	}
	if rep.Repo != "" {
		ui.OK("repo — %s", rep.Repo)
	} else {
		ui.Err("repo — not inside a git repository")
	}
	if warn, msg := ghLine(rep); warn {
		ui.Warn("%s", msg)
	} else {
		ui.OK("%s", msg)
	}

	if rep.Repo == "" {
		if !rep.Healthy {
			ui.Err("unhealthy — fix the above")
		}
		return
	}

	// Resolved config (all keys, sorted).
	ui.Banner("resolved config")
	keys := make([]string, 0, len(rep.Config))
	for k := range rep.Config {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := rep.Config[k]
		if v == "" {
			v = ui.Dim("(unset)")
		}
		ui.Info("%-18s %s", k, v)
	}
	br, _ := gitx.CurrentBranch()
	ui.Info("%-18s %s", "window id", coord.WindowID(os.Getenv("WT_WINDOW"), rep.Repo, br))
	tok, src := coord.SessionToken(os.Getenv)
	ui.Info("%-18s %s", "session", sessionLine(tok, src))

	// structured_doc regex validation.
	for _, dc := range rep.Structured {
		if dc.OK {
			ui.OK("structured_doc.%s — regex compiles (/%s/)", dc.Doc, dc.Regex)
		} else {
			ui.Err("structured_doc.%s — BAD regex /%s/: %s (this doc falls back to blanket shared-doc advisory)", dc.Doc, dc.Regex, dc.Err)
		}
	}

	// Unknown keys.
	if len(rep.UnknownKeys) > 0 {
		ui.Warn(".wt.conf — unrecognized key(s) (ignored — typo?): %s", strings.Join(rep.UnknownKeys, ", "))
	}

	// Coordination log health.
	if h := rep.Coord; h != nil {
		switch {
		case !h.Exists:
			if h.OwnBlockReserves > 0 {
				ui.Info("%-18s %s %s", "coord log", h.Path,
					ui.Dim(fmt.Sprintf("(no announcements yet — YOU have %d block reservation(s), see `wt holds`)", h.OwnBlockReserves)))
			} else {
				ui.Info("%-18s %s %s", "coord log", h.Path, ui.Dim("(none yet)"))
			}
		case h.Err != "":
			ui.Err("coord log — UNREADABLE %s: %s", h.Path, h.Err)
		default:
			extra := ""
			if h.OwnOpen > 0 || h.OwnBlockReserves > 0 {
				extra = fmt.Sprintf(" — YOU have %d open announcement(s), %d block reservation(s) (see `wt holds`)", h.OwnOpen, h.OwnBlockReserves)
			}
			if h.PresenceExpired > 0 {
				extra += " " + ui.Dim(fmt.Sprintf("(%d presence mark(s) older than a day; `wt prune-coord` drops them)", h.PresenceExpired))
			}
			ui.OK("coord log — %d record(s)%s", h.Records, extra)
			if h.Prunable > 0 {
				ui.Warn("coord log — %d resolved/expired record(s) prunable (run `wt prune-coord`)", h.Prunable)
			}
		}
		// #163/#197: another session active under THIS window id shares the
		// checkout. Outside the switch (#197 review): before the log exists, its
		// block reservations are the only sign, and the text report said nothing.
		self := coord.Self{Window: h.Window, Session: h.Session}
		if msg := coord.SharedCheckoutWarning(h.OtherSessions, self, time.Now()); msg != "" {
			ui.Warn("%s", msg)
		}
		if h.OldLog != nil {
			ui.Warn("%s", oldLogLine(h.OldLog))
		}
	}

	// Preflight.
	if p := rep.Preflight; p != nil {
		if p.BaseResolves {
			ui.OK("base branch %q resolves", p.Base)
		} else {
			ui.Warn("base branch %q does not resolve (local or origin/) — new/claim will fail; set `base` in .wt.conf", p.Base)
		}
		if p.WorktreeRootOK {
			note := ""
			if p.WorktreeRootNote != "" {
				note = " " + ui.Dim("("+p.WorktreeRootNote+")")
			}
			ui.OK("worktree root %s ok%s", p.WorktreeRoot, note)
		} else {
			ui.Err("worktree root unusable — %s", p.WorktreeRootNote)
		}
	}

	// Worktree upstream sanity (#76, #138): a base-tracking branch only aims a
	// bare `git push` at the base under push.default=upstream/tracking — and the
	// wt pre-push guard blocks that regardless; under simple it refuses on the
	// name mismatch. State the consequence that's actually true for the config.
	if len(rep.Upstream) == 0 {
		ui.OK("worktree upstreams — no branch tracks the base branch")
	}
	for _, u := range rep.Upstream {
		fix := ui.Cyan(fmt.Sprintf("git -C %s branch --unset-upstream", u.Path))
		switch {
		case u.Issue == "no_upstream":
			ui.Info("worktree branch %q has no upstream — a `git push` there prompts rather than landing anywhere", u.Branch)
		case u.Severity == "warn": // tracks_base under push.default=upstream/tracking
			// The pre-push guard is the real backstop — but only when installed.
			// In the one genuinely-dangerous config (push.default=upstream AND no
			// guard) a bare push actually reaches the base, so don't claim it's
			// blocked (#138 review).
			guard := "the wt pre-push guard blocks it when installed"
			if rep.HooksInstalled != nil {
				if *rep.HooksInstalled {
					guard = "the wt pre-push guard blocks it"
				} else {
					guard = "the wt pre-push guard is NOT installed here (see the hooks check below), so nothing stops it — run `wt install-hooks`"
				}
			}
			ui.Warn("worktree branch %q tracks the base (upstream %s) and push.default=%s, so a bare `git push` aims at the base branch — %s; unset the base upstream: %s", u.Branch, u.Upstream, u.PushDefault, guard, fix)
		default: // tracks_base under push.default=simple (or current/matching/nothing)
			pd := u.PushDefault
			if pd == "" {
				pd = "simple"
			}
			ui.Info("worktree branch %q tracks the base (upstream %s) — `git pull` here merges the base INTO your branch and `git status` reports ahead/behind against it; a bare `git push` does not reach the base under push.default=%s. Fix: %s", u.Branch, u.Upstream, pd, fix)
		}
	}

	// Stale base checkout (#87): a dirty base-branch checkout fallen far behind
	// origin/base surfaces as an active (HIGH) window in every `wt check`/`status`
	// that touches one of its dirty files, and is very likely rot. `wt check`
	// still flags it (a dirty checkout can hold real edits — never hidden), so
	// nothing else nudges you to clean it up; name it here.
	for _, s := range rep.StaleCheckouts {
		ui.Warn("base checkout %s is %d commit(s) behind origin/%s with %d dirty file(s) — likely stale, and its edits show up as HIGH collisions in `wt check`. Fix: commit/stash + `git -C %s pull --ff-only`, or move the edits to a `wt new` branch.",
			s.Path, s.BehindBase, s.Branch, s.DirtyFiles, s.Path)
	}

	// Hooks installed? An unguarded repo is how the base-tracking worktrees above
	// go unnoticed in the first place (#76).
	if rep.HooksInstalled != nil && !*rep.HooksInstalled {
		ui.Warn("git hooks not installed in this repo — the pre-push base-branch guard is not active. Run `wt install-hooks`.")
	}

	if !rep.Healthy {
		ui.Err("unhealthy — fix the above")
	}
}

// ghLine is doctor's gh line: whether it warns, and what it says. Pure. A check
// that passed, or a definite NOT authenticated, prints the pre-#183 lines.
func ghLine(rep *Report) (warn bool, msg string) {
	switch {
	case rep.GHAuthed && len(rep.GHHosts) > 0: // an unscoped check, read per host (#183)
		var ok, failing []string
		for _, h := range rep.GHHosts {
			if h.State == ghx.HostAuthOK {
				ok = append(ok, h.Host)
			} else {
				failing = append(failing, hostAuthPhrase(h))
			}
		}
		msg = "gh — authenticated on " + strings.Join(ok, ", ")
		switch len(failing) {
		case 0:
		case 1:
			msg += " (1 other host failing: " + failing[0] + ")"
		default:
			msg += fmt.Sprintf(" (%d other hosts failing: %s)", len(failing), strings.Join(failing, ", "))
		}
		return false, msg
	case rep.GHAuthed:
		return false, "gh — authenticated"
	case rep.GH && rep.GHAuthUnknown && onlyRateLimited(rep.GHHosts):
		// #217: GitHub refused the check for a rate limit, which it does only
		// after taking the token. Not "could not be verified": the login works.
		var hs []string
		for _, h := range rep.GHHosts {
			if h.State == ghx.HostAuthRateLimited {
				hs = append(hs, h.Host)
			}
		}
		return true, "gh — logged in, but " + strings.Join(hs, ", ") + " refused the check for a rate limit: calls on that quota fail until it lifts (REST and GraphQL have separate quotas; merge-pr reads what it can and names what it can't)"
	case rep.GH && rep.GHAuthUnknown && len(rep.GHHosts) > 0:
		var hs []string
		for _, h := range rep.GHHosts {
			hs = append(hs, hostAuthPhrase(h))
		}
		return true, "gh — found, but auth could not be verified: " + strings.Join(hs, ", ")
	case rep.GH && rep.GHAuthUnknown:
		return true, "gh — found, but auth could not be verified: with no repository host to scope it to, `gh auth status` checks every configured host, and it failed with output wt could not read (run it to see why)"
	case rep.GH && failedUnconfirmed(rep.GHHosts):
		return true, "gh — found but NOT authenticated, or offline: gh before 2.81 reports a host it cannot reach as a failed login (claim/release/merge-pr need `gh auth login`)"
	case rep.GH:
		return true, "gh — found but NOT authenticated (claim/release/merge-pr need `gh auth login`)"
	default:
		return true, "gh — not found (claim/release/merge-pr need it; new/clean/status/check/hooks don't)"
	}
}

// failedUnconfirmed reports a "failed" host read from gh's human output, which
// carries no error (#203): gh before 2.81 prints that same "Failed to log in …
// token invalid" for a host it never reached, so it does not prove the token
// dead. gh 2.81+ answers in JSON, where "failed" is an HTTP 401 and carries it.
func failedUnconfirmed(hosts []ghx.HostAuth) bool {
	for _, h := range hosts {
		if h.State == ghx.HostAuthFailed && h.Error == "" {
			return true
		}
	}
	return false
}

// onlyRateLimited reports whether every host is OK or refused the check only
// for a rate limit, and at least one did (#217). Pure.
func onlyRateLimited(hosts []ghx.HostAuth) bool {
	limited := false
	for _, h := range hosts {
		switch h.State {
		case ghx.HostAuthRateLimited:
			limited = true
		case ghx.HostAuthOK:
		default:
			return false
		}
	}
	return limited
}

// hostAuthPhrase names a host and what gh said about it. Short: `wt doctor
// --json` carries gh's own error for each host (gh 2.81+). The wording lives
// in ghx (HostAuth.Phrase), which merge-pr's reads use too (#217).
func hostAuthPhrase(h ghx.HostAuth) string { return h.Phrase() }

// sessionLine renders the doctor's "session" row (#163): the token, shortened
// (coord.ShortToken; `doctor --json` keeps it whole), and the env var it came
// from — or, with none set, what that means and how to fix it. Pure.
func sessionLine(token, source string) string {
	if token == "" {
		return coord.SessionNone + " — neither " + strings.Join(coord.SessionEnvVars, " nor ") +
			" is set (terminal tab ids are deliberately not used), so this shell can't be told apart from another" +
			" token-less session in the same checkout (set WT_SESSION)"
	}
	return coord.ShortToken(token) + " (from " + source + ")"
}

func refExists(dir, ref string) bool {
	_, err := gitx.RunDir(dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	return err == nil
}

// repoName names the shared coordination log the way coordCtx does
// (coord.RepoName, #262).
func repoName(c *config.Config) string {
	common, _ := gitx.CommonDir()
	return coord.RepoName(common, c.Root)
}

// oldLog is this checkout's coordination log from before #262, when it
// still holds announcements written from this checkout in the last day
// and still open: a repository whose shared git dir is not "<main>/.git"
// (bare, --separate-git-dir, a submodule, a .git symlinked elsewhere)
// named its log after the worktree, and nothing reads that one now. nil
// when the name never changed, the file is gone or unreadable, or nothing
// recent and open there was written from here. Nothing is imported: that
// name may be another repository's log (a worktree named main wrote
// main.jsonl). Records are matched by this checkout's path, never a window
// id: a pinned WT_WINDOW names one window in several repositories, and
// another repository's live log read as ours (#262 review); by the window
// id that path is stamped as (coord.WindowID: a trailing space trimmed,
// round 2). Only the last day counts, so the notice ends on its own a day
// after they were written (a hold older than that is stale by default
// anyway; no wt command can clear a record only that file holds). mirror
// is coord_issue: a record found in its mirror (mirroredIDs) is still read,
// and cleared there, so it is not counted; one only stamped for it is
// (round 4: the stamp is set before the post, which can fail, and the
// mirror can't be read without gh) (round 3: counting it, then
// merging the current log's clears, brought a cleared one back after
// `wt prune-coord`). An old name that opens the current log is no old log
// (round 3: on APFS myapp.jsonl IS MyApp.jsonl, and a live hold read as
// lost).
func oldLog(home, common, root string, mirror int, now time.Time) *OldLog {
	if common == "" || filepath.Base(filepath.Clean(common)) == ".git" {
		return nil
	}
	path := coord.LogPath(home, filepath.Base(root))
	cur := coord.LogPath(home, coord.RepoName(common, root))
	if path == cur || sameFile(path, cur) {
		return nil
	}
	// None for a missing file. Advisory, so a held lock costs a second, not
	// Load's 5.
	recs, err := coord.LoadForHook(path)
	if err != nil {
		return nil
	}
	o := &OldLog{Path: path}
	var mirrored map[string]bool // read once, only for a record stamped for it
	asked := false
	for _, a := range coord.OpenFromWindow(recs, coord.WindowID("", root, "")) {
		if t, err := time.Parse(time.RFC3339, a.TS); err != nil || now.Sub(t) > coord.SharedCheckoutWindow {
			continue
		}
		if mirror > 0 && a.Issue == mirror {
			if !asked {
				mirrored, asked = mirroredIDs(mirror), true
			}
			if mirrored[a.ID] {
				continue
			}
		}
		o.Open++
		if len(a.Hold) > 0 {
			o.Holds++
		}
	}
	if o.Open == 0 {
		return nil
	}
	return o
}

// oldLogLine is doctor's warning for o. Pure.
func oldLogLine(o *OldLog) string {
	return fmt.Sprintf("old coord log %s is this checkout's own log from before #262 (this layout gave each worktree one): "+
		"%d open announcement(s) written from here in the last day and not read back from the coordination issue, %d with a hold, "+
		"are no longer read, and their holds no longer gate merge-pr. Re-announce what still matters with `wt announce`; "+
		"this notice ends a day after they were written.", o.Path, o.Open, o.Holds)
}

// mirroredIDs is the ids of the records mirrored to issue, as `wt inbox`
// reads them back (remoteRecords); nil when they can't be read here (no gh,
// not signed in, a failed read): then nothing counts as mirrored. A var, so
// a test can say what the issue holds.
var mirroredIDs = func(issue int) map[string]bool {
	if !ghx.Present() || !ghx.Authed() {
		return nil
	}
	bodies, err := ghx.IssueComments(fmt.Sprintf("%d", issue))
	if err != nil {
		return nil
	}
	ids := map[string]bool{}
	for _, r := range coord.ParseMirroredRecords(bodies) {
		ids[r.ID] = true
	}
	return ids
}

// sameFile reports whether a and b both exist and are one file: on a
// volume that folds case, two spellings of a log name open one file.
func sameFile(a, b string) bool {
	fa, ea := os.Stat(a)
	fb, eb := os.Stat(b)
	return ea == nil && eb == nil && os.SameFile(fa, fb)
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func ageStr(d time.Duration, zero string) string {
	if d == 0 {
		return zero
	}
	return d.String()
}
