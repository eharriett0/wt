// Package gitx wraps the git CLI via os/exec — the same shell-out approach the
// original bash scripts use, keeping behavior identical and dependencies zero.
package gitx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// gitScopeEnvVars are the environment variables git sets for a running hook
// that PIN a git subprocess to a specific repo/worktree/index — overriding the
// cwd/`-C dir` discovery every per-worktree command in wt relies on. Under a
// pre-push/pre-commit hook these are set to the INVOKING worktree, so a
// collision scan's `git -C otherworktree status` would read the invoking
// worktree's index instead — making every window look like it holds the
// pusher's changes (self-reference + phantom dirty-state, #92). We strip them so
// every git command does clean discovery from its own dir.
var gitScopeEnvVars = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_PREFIX",
	"GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_NAMESPACE",
}

// gitPathspecEnvVars are git's global pathspec switches. git exports them to
// the hooks of a `git --literal-pathspecs …` run (or --glob/--noglob/--icase).
// Every path wt hands to git carries its own ":(literal)" magic (literalPath,
// #204), and under GIT_LITERAL_PATHSPECS git reads that magic as part of the
// file name, so the path matches nothing; icase would match a file whose name
// differs only in case. Stripped like the scope vars, so a path means exactly
// that file whatever the caller's git was told.
var gitPathspecEnvVars = []string{
	"GIT_LITERAL_PATHSPECS", "GIT_GLOB_PATHSPECS", "GIT_NOGLOB_PATHSPECS", "GIT_ICASE_PATHSPECS",
}

// gitDiffEnvVars change a diff's hunks where no command-line flag can (#199
// review): GIT_DIFF_OPTS=--unified=N overrides -U0 itself, so every
// range-measuring diff came back with N lines of context in its hunks. Config
// can't do that: gradeDiffFlags beat every config key, GIT_CONFIG_PARAMETERS /
// GIT_CONFIG_COUNT included, so those stay (they carry a caller's `git -c`
// settings, which other git calls may need).
var gitDiffEnvVars = []string{"GIT_DIFF_OPTS"}

// scopedEnv returns the current environment with the repo/worktree-pinning git
// vars, the global pathspec switches and the hunk-changing diff env removed, so
// a git subprocess discovers its repo from cwd / -C dir, reads a path as that
// file, and reports the hunks gradeDiffFlags ask for.
func scopedEnv() []string {
	env := os.Environ()
	out := env[:0:0]
	for _, kv := range env {
		drop := false
		for _, vars := range [][]string{gitScopeEnvVars, gitPathspecEnvVars, gitDiffEnvVars} {
			for _, v := range vars {
				if strings.HasPrefix(kv, v+"=") {
					drop = true
				}
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}

// literalPath is how a file's path is passed to git after "--" (#204). There
// git reads it as a pathspec: "a[1].md" is a glob that also matches a1.md,
// "*.md" every .md file and "?x" ax, and a leading ':' starts pathspec magic,
// so ":colon.md" asked about colon.md. The ":(literal)" magic makes it match
// that one file. A relative (../ included) or absolute path resolves as before.
// Prefixing the path, rather than passing git-wide --literal-pathspecs, keeps
// the subcommand at args[0], where the gitOutput failure-injection tests match
// it. Pure.
func literalPath(p string) string { return ":(literal)" + p }

// gitOutput runs git with args in dir ("" = current dir), the repo-pinning env
// stripped (scopedEnv) and env (KEY=VALUE pairs, nil for most calls) added,
// stdin (nil: none) on its standard input, and returns its stdout. It is a var
// for exactly one reason: the fail-safe tests inject a git failure (a lost
// object, a crash) that a scratch repo can't produce on demand, to pin that a
// failed measurement never reads as "no edits" or "frame-safe" (#184).
// Production never reassigns it.
var gitOutput = func(dir string, env []string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(scopedEnv(), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	return cmd.Output()
}

// gitOutputStderr is gitOutput for a call whose stderr matters even when it
// succeeds: `git status` exits 0 yet names there the paths it could not read
// (#254 review). It runs git in the C locale, so the "warning:" prefix
// statusMissed reads is not translated. On failure
// the *exec.ExitError carries stderr, as from gitOutput.
var gitOutputStderr = func(dir string, args ...string) (stdout, stderr []byte, err error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(scopedEnv(), "LC_ALL=C")
	var eb bytes.Buffer
	cmd.Stderr = &eb
	stdout, err = cmd.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		ee.Stderr = eb.Bytes()
	}
	return stdout, eb.Bytes(), err
}

// run executes git with args in dir ("" = current dir) and returns trimmed
// stdout. stderr is discarded; callers branch on err.
func run(dir string, args ...string) (string, error) {
	out, err := gitOutput(dir, nil, nil, args...)
	return strings.TrimSpace(string(out)), err
}

// runReporting is run for a command whose failure the operator has to act on
// (#198 review): its error carries git's own stderr (gitStderr), wrapping the
// *exec.ExitError. Fetch and PushSetUpstream failed with a bare "exit status
// 128", so a branch origin had deleted read as being offline, and a rejected
// push gave no reason at all.
func runReporting(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = scopedEnv()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := gitStderr(stderr.String()); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
	}
	return strings.TrimSpace(string(out)), err
}

// gitStderr condenses git's stderr for an error message: blank lines and git's
// "hint:" lines dropped, the rest joined with "; ". Pure.
func gitStderr(s string) string { return strings.Join(gitStderrLines(s), "; ") }

// gitStderrLines is gitStderr's lines before joining.
func gitStderrLines(s string) []string {
	var lines []string
	for _, ln := range strings.Split(s, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "hint:") {
			continue
		}
		lines = append(lines, ln)
	}
	return lines
}

// noRenames is the flag every `git diff --name-only` feeding the collision
// engine passes: a move is listed by BOTH its old and new path, never just the
// new one (#181 review). With rename detection on (git's default), a window that
// committed README.md → pkg/README.md listed only pkg/README.md, so an edit of
// README.md in another window went unmatched. Fuzzy suffix matching used to
// catch that by accident ("README.md" is a suffix of "pkg/README.md"); exact
// matching depends on the old path being listed. It can only add paths, the
// direction a collision check can afford, and matches what the porcelain read
// in TouchedFiles already does for a staged move (#28).
const noRenames = "--no-renames"

// nulPaths is the flag every git command that LISTS paths for the collision
// engine passes (#200): print each path verbatim, NUL-terminated. Read line by
// line, git C-quotes any path holding a byte it calls unusual: under the
// default core.quotePath that is every non-ASCII byte, plus `"`, `\` and
// control characters (a porcelain status quotes a space too). So `café.md` came
// back as `"caf\303\251.md"`, was stored as the window's touched path, and
// `wt check café.md`, the pre-push gate and both edit hooks, which all ask
// about the real name, never matched it: a collision on any non-ASCII file went
// unreported. -z output is never quoted, and a name holding a tab, quote or
// newline survives it as well. Read it with runRaw and split it with splitNUL or
// parsePorcelainZ, never trimmed: a name can start or end with a space.
const nulPaths = "-z"

// splitNUL splits a -z path list (`git diff --name-only -z`) into its paths,
// dropping the empty record after the final NUL. Each path is verbatim:
// unquoted, untrimmed. Pure (#200).
func splitNUL(out string) []string {
	var paths []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

// parsePorcelainZ returns every path `git status --porcelain -z` names (#200).
// A record is "XY <path>": the two status columns, a space, the path verbatim.
// A rename or copy (R or C in either column: a staged move, or an intent-to-add
// one in the worktree) is followed by one more record, the ORIGINAL path. -z
// writes the new path first, the reverse of the line format's "old -> new".
// Both are returned (#28): window A renaming x.go while window B edits x.go is
// a real conflict, and recording the old path can only add a flag. Pure.
func parsePorcelainZ(out string) []string {
	recs := strings.Split(out, "\x00")
	var paths []string
	for i := 0; i < len(recs); i++ {
		rec := recs[i]
		if len(rec) < 4 {
			continue // the empty record after the final NUL
		}
		paths = append(paths, rec[3:])
		if renameOrCopy(rec[0]) || renameOrCopy(rec[1]) {
			i++ // the original path is the next record, not a status record
			if i < len(recs) && recs[i] != "" {
				paths = append(paths, recs[i])
			}
		}
	}
	return paths
}

// renameOrCopy reports whether a porcelain status column says the record
// carries a second (original) path.
func renameOrCopy(col byte) bool { return col == 'R' || col == 'C' }

// StagedFiles returns the paths staged for the IN-PROGRESS commit. It PRESERVES
// git's ambient environment (unlike run(), which strips GIT_INDEX_FILE) because
// git points GIT_INDEX_FILE at a TEMPORARY index for a partial commit
// (`git commit -a` / `-p` / `--only` / `-- <paths>`) — the on-disk index does
// NOT yet reflect what's being committed. Stripping it makes `git diff --cached`
// read the stale index and mis-report the staged set, so the pre-commit
// collision notice would miss (or over-report) collisions (#92 review). This is
// the invoking worktree's OWN read, so the ambient env is correct here — only
// the cross-worktree `-C dir` scans need scopedEnv.
//
// --no-renames: a staged move is listed by BOTH paths (#181 review), as the
// collision engine's other name sources are (noRenames). -z: each path as it
// is, never C-quoted (nulPaths, #200).
func StagedFiles() ([]string, error) {
	out, err := exec.Command("git", "diff", "--cached", "--name-only", noRenames, nulPaths).Output()
	if err != nil {
		return nil, err
	}
	return splitNUL(string(out)), nil
}

// Run executes git in the current directory.
func Run(args ...string) (string, error) { return run("", args...) }

// RunDir executes git in dir.
func RunDir(dir string, args ...string) (string, error) { return run(dir, args...) }

// runRaw is like run but does NOT trim — required for `status --porcelain`,
// whose leading status-column space is load-bearing (trimming the blob shifts
// the first line's path by one byte).
func runRaw(dir string, args ...string) (string, error) {
	out, err := gitOutput(dir, nil, nil, args...)
	return string(out), err
}

// runRawReadOnly is runRaw for a read-only query in ANOTHER window's worktree,
// with readOnlyEnv. Use it only for a command that must not write there.
func runRawReadOnly(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = readOnlyEnv(scopedEnv())
	out, err := cmd.Output()
	return string(out), err
}

// readOnlyEnv adds GIT_OPTIONAL_LOCKS=0 to env: without it `git status`
// opportunistically refreshes the worktree's index, which takes index.lock, so a
// probe of another window can make that window's own `git add` or `git commit`
// fail with "index.lock: File exists". The per-turn banner asks once per
// overlapping window on every prompt (#182). Set on the one command, never
// process-wide: the #92 lesson is that git env leaking into the wrong call breaks
// it. Pure.
func readOnlyEnv(env []string) []string {
	return append(env[:len(env):len(env)], "GIT_OPTIONAL_LOCKS=0")
}

// Present reports whether the git binary is on PATH.
func Present() bool {
	_, err := exec.LookPath("git")
	return err == nil
}

// RepoRoot returns the top-level dir of the repo containing cwd, whole: a
// worktree path may end in a space, and Scan's paths are read verbatim (#254
// review).
func RepoRoot() (string, error) { return runPath("", "rev-parse", "--show-toplevel") }

// GitDir returns the absolute git directory of the work tree containing cwd.
func GitDir() (string, error) {
	return runPath("", "rev-parse", "--path-format=absolute", "--git-dir")
}

// runPath is run for a command that prints one path: only the trailing
// newline is cut, since a path may end in a space (#254 review).
func runPath(dir string, args ...string) (string, error) {
	out, err := runRaw(dir, args...)
	return strings.TrimSuffix(out, "\n"), err
}

// ShowPrefix returns cwd's path relative to the top of its worktree, as git
// sees it: "pkg/svc/" in a subdirectory, "" at the root. Used to read a path the
// operator typed relative to where they are as a repo-relative one (#181).
// Asking git avoids comparing os.Getwd, which can return the logical /var/…
// path on macOS, with --show-toplevel, which is always the physical
// /private/var/… one.
func ShowPrefix() (string, error) { return Run("rev-parse", "--show-prefix") }

// CommonDir returns the absolute $GIT_COMMON_DIR (shared across all worktrees),
// verbatim: a bare repository's directory may end in a space (#257 review:
// trimmed, Scan named every worktree as another repository's).
func CommonDir() (string, error) {
	return runPath("", "rev-parse", "--path-format=absolute", "--git-common-dir")
}

// CommonDirIn returns the absolute $GIT_COMMON_DIR for the repo at dir (or an
// error if dir isn't a git repo). Used to resolve a sibling repo's shared state.
func CommonDirIn(dir string) (string, error) {
	return runPath(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
}

// CurrentBranch returns the abbreviated current branch (or "HEAD" if detached).
func CurrentBranch() (string, error) { return Run("rev-parse", "--abbrev-ref", "HEAD") }

// CurrentBranchIn returns the current branch of the worktree at dir.
func CurrentBranchIn(dir string) (string, error) {
	return RunDir(dir, "rev-parse", "--abbrev-ref", "HEAD")
}

// DefaultBranchFromRef extracts the branch name from an origin/HEAD symbolic
// ref like "origin/main" → "main". Returns "" when the ref is empty/unexpected.
func DefaultBranchFromRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if i := strings.Index(ref, "/"); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

// DefaultBranch derives the repo's default branch: origin/HEAD symbolic ref,
// then a main→master fallback by checking which ref exists.
func DefaultBranch() string {
	if ref, err := Run("rev-parse", "--abbrev-ref", "origin/HEAD"); err == nil {
		if b := DefaultBranchFromRef(ref); b != "" {
			return b
		}
	}
	for _, candidate := range []string{"main", "master"} {
		if _, err := Run("rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+candidate); err == nil {
			return candidate
		}
		if _, err := Run("rev-parse", "--verify", "--quiet", "refs/heads/"+candidate); err == nil {
			return candidate
		}
	}
	return "main"
}

// Fetch updates refs/remotes/<remote>/<branch> from the remote's
// refs/heads/<branch> (best-effort; the error, for the caller, carries git's
// stderr).
//
// The refspec is spelled out (#198 review). `git fetch origin <branch>` writes
// the remote-tracking ref only when the remote's configured fetch refspec covers
// it, and a single-branch clone's (`--single-branch`, which every `--depth`
// clone is) covers only its one branch: the fetch succeeded into FETCH_HEAD,
// origin/<branch> was never written, and a stale local branch read as never
// pushed. The leading + takes a force-push, as the default refspec does.
func Fetch(remote, branch string) error {
	_, err := runReporting("", "fetch", remote, "+refs/heads/"+branch+":refs/remotes/"+remote+"/"+branch)
	return err
}

// FetchNoPrompt is Fetch for a read nobody is watching (#223: merge-pr's
// fallback for the base branch's .wt.conf): GIT_TERMINAL_PROMPT=0, so a
// credential git can't find over HTTPS fails the fetch instead of waiting on
// git's prompt, and ssh in BatchMode unless the user set their own ssh
// command.
func FetchNoPrompt(remote, branch string) error {
	return fetchNoPrompt(remote, "+refs/heads/"+branch+":refs/remotes/"+remote+"/"+branch, baseFetchTimeout)
}

// StopGroupOnCancel runs cmd in its own process group and, when its context
// ends, signals the whole group (unix; a no-op elsewhere), so a helper the
// command started doesn't outlive the deadline. For peers' `claude agents`
// read too (#250 review).
func StopGroupOnCancel(cmd *exec.Cmd) { stopGroupOnCancel(cmd) }

// FetchPRHeadNoPrompt fetches GitHub's refs/pull/<pr>/head from remote into
// FETCH_HEAD only, as FetchNoPrompt fetches (#230 review): a merged PR's head
// can be a commit this clone never had (the branch updated on GitHub, then
// deleted with the merge), and the #187 tip check can't compare against it
// until its objects are here. pr must be a number. No ref is written.
func FetchPRHeadNoPrompt(remote, pr string) error {
	if _, err := strconv.Atoi(pr); err != nil {
		return fmt.Errorf("not a PR number: %q", pr)
	}
	return fetchNoPrompt(remote, "refs/pull/"+pr+"/head", fetchTimeout)
}

// fetchTimeout bounds the PR-head fetch (#230 re-review): an origin that
// takes the connection and never answers (a proxy, a half-up VPN) hung
// merge-pr's post-merge cleanup. A var so a test can shorten it.
var fetchTimeout = 30 * time.Second

// baseFetchTimeout bounds merge-pr's base-branch fetch (#223's fallback for
// the base .wt.conf), longer: a slow but working fetch past it reads the copy
// as last fetched.
var baseFetchTimeout = 120 * time.Second

// FetchTimeoutError is a no-prompt fetch that ran out of its budget: the
// remote took the connection and never finished. A caller with somewhere else
// to fetch from stops there (#243 review: each try costs the whole budget).
type FetchTimeoutError struct{ msg string }

func (e *FetchTimeoutError) Error() string { return e.msg }

func fetchNoPrompt(remote, refspec string, budget time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	// A stalled HTTPS transfer gives up after 15s below 1 byte/s; ssh's
	// connect after 10s (below). `--end-of-options` (git 2.24+): git accepts a
	// remote named `--upload-pack=<cmd>`, and as an option that ran <cmd>
	// (#243 review).
	cmd := exec.CommandContext(ctx, "git", "-c", "http.lowSpeedLimit=1", "-c", "http.lowSpeedTime=15",
		"fetch", "--no-prune", "--end-of-options", remote, refspec)
	stopGroupOnCancel(cmd)
	// A transport helper (git-remote-http, ssh) can hold the output pipe
	// past the cancel: stop waiting on it, and SIGKILL the leader (measured:
	// 15s past a 2s deadline without this).
	cmd.WaitDelay = time.Second
	cmd.Env = append(scopedEnv(), "GIT_TERMINAL_PROMPT=0")
	// GIT_TERMINAL_PROMPT stops git's own (HTTPS) prompt only; ssh reads
	// /dev/tty for a passphrase or an unknown host key. BatchMode makes ssh
	// fail instead, unless the user chose their own ssh command (#223 final
	// review). A GIT_ASKPASS helper is still the user's.
	if os.Getenv("GIT_SSH_COMMAND") == "" && os.Getenv("GIT_SSH") == "" {
		if sc, _ := Run("config", "--get", "core.sshCommand"); sc == "" {
			cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes -o ConnectTimeout=10")
		}
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if _, err := cmd.Output(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return &FetchTimeoutError{fmt.Sprintf("git fetch %s %s did not finish in %s", remote, refspec, budget)}
		}
		if msg := gitStderr(stderr.String()); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

// WorktreeAddNewBranch creates a new worktree at path on a NEW branch cut from
// base. git refuses when the branch already exists, so it can never re-attach
// one: `wt new` decides that itself, after checking the branch against
// origin/<branch> (#198), and attaches with WorktreeAdopt. The error carries
// git's own stderr.
func WorktreeAddNewBranch(path, branch, base string) error {
	cmd := exec.Command("git", "worktree", "add", "-b", branch, path, base)
	cmd.Env = scopedEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

// WorktreeAdopt attaches a worktree at path to an EXISTING branch — a local
// refs/heads/<branch> or, via git worktree-add's DWIM, a lone remote
// origin/<branch> (which materializes a local tracking branch). Unlike
// WorktreeAddNewBranch it NEVER creates a branch from base: adopting someone else's or a
// previous session's PR branch must land on that exact branch, not a fresh fork
// of it. On failure — the branch is absent, OR (common for adopt) already
// checked out in another worktree — the error carries git's own stderr so the
// caller can surface the real reason instead of a bare "exit status 128". (#134)
func WorktreeAdopt(path, branch string) error {
	cmd := exec.Command("git", "worktree", "add", path, branch)
	cmd.Env = scopedEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

// RemoteTrackingTip returns the commit refs/remotes/origin/<branch> points at, as
// last fetched, or "" when no ref has EXACTLY that name. No network. `wt adopt
// <branch>`, `wt new` and `wt claim` check a local branch of the same name
// against it (#167, #198).
//
// It lists refs instead of resolving the name (#198 review). With
// core.ignorecase a loose ref is a file, and its lookup ignores case, so
// rev-parse of refs/remotes/origin/feat/x returned origin's Feat/x, another
// branch, and `wt new feat/x` fast-forwarded a never-pushed feat/x onto its
// commits. for-each-ref reads every name as stored, and the name must match.
func RemoteTrackingTip(branch string) string {
	if branch == "" {
		return ""
	}
	return exactRefTip("refs/remotes/origin/" + branch)
}

// exactRefTip returns the commit the ref named exactly ref points at, or "".
func exactRefTip(ref string) string {
	out, err := Run("for-each-ref", "--format=%(objectname) %(objecttype) %(refname)", ref)
	if err != nil {
		return ""
	}
	return pickExactRef(out, ref)
}

// pickExactRef reads `for-each-ref --format='%(objectname) %(objecttype)
// %(refname)'` output and returns the commit of the line whose refname is
// exactly ref, "" when none is or it is not a commit. A pattern also matches
// refs below it (ref/x), and a name differing in case must not count. Pure.
func pickExactRef(out, ref string) string {
	for _, ln := range strings.Split(out, "\n") {
		f := strings.SplitN(strings.TrimSpace(ln), " ", 3)
		if len(f) == 3 && f[2] == ref && f[1] == "commit" {
			return f[0]
		}
	}
	return ""
}

// WorktreeToplevel returns the top directory of the work tree that holds dir
// (`git rev-parse --show-toplevel`, run in dir), or "" when dir is in none. A
// directory nested inside a checkout reports that checkout's top, which is how
// wt tells its own worktree from a stray directory under the main checkout
// (#198 review).
func WorktreeToplevel(dir string) string {
	out, err := runPath(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}
	return out
}

// BranchUpstream returns branch.<branch>.remote and branch.<branch>.merge from
// the repo's config, "" for either when unset (#198 review). Unlike HasUpstream
// it needs no worktree on the branch, and it still answers once origin has
// deleted the branch and the remote-tracking ref is gone.
func BranchUpstream(branch string) (remote, merge string) {
	remote, _ = Run("config", "--get", "branch."+branch+".remote")
	merge, _ = Run("config", "--get", "branch."+branch+".merge")
	return remote, merge
}

// HeadCommit returns the commit HEAD points at in the worktree at dir, or "" when
// it does not resolve (#167).
func HeadCommit(dir string) string {
	out, err := RunDir(dir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// SymbolicHead returns the full ref HEAD points at in the worktree at dir
// ("refs/heads/<branch>"), or "" when HEAD is detached or unreadable (#167).
// Unlike CurrentBranchIn it never abbreviates, so a tag of the same name cannot
// turn the answer into "heads/<branch>".
func SymbolicHead(dir string) string {
	out, err := RunDir(dir, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// IgnoreCase reports core.ignorecase: git sets it when it creates a repo on a
// case-insensitive filesystem (macOS by default), where two branch names that
// differ only in case are one loose ref file. Unset or unreadable is false, as
// git itself reads it (#167).
func IgnoreCase() bool {
	out, err := Run("config", "--type=bool", "--get", "core.ignorecase")
	return err == nil && strings.TrimSpace(out) == "true"
}

// LocalBranches lists every local branch name (refs/heads/*, without the
// prefix) (#167).
func LocalBranches() ([]string, error) {
	out, err := Run("for-each-ref", "--format=%(refname)", "refs/heads")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, ln := range strings.Split(out, "\n") {
		if ln = strings.TrimSpace(ln); strings.HasPrefix(ln, "refs/heads/") {
			names = append(names, strings.TrimPrefix(ln, "refs/heads/"))
		}
	}
	return names, nil
}

// AheadBehind counts the commits a has that b lacks (ahead) and the commits b
// has that a lacks (behind): `git rev-list --left-right --count a...b` (#167).
func AheadBehind(a, b string) (ahead, behind int, err error) {
	out, err := Run("rev-list", "--left-right", "--count", a+"..."+b)
	if err != nil {
		return 0, 0, err
	}
	return parseLeftRight(out)
}

// parseLeftRight reads `rev-list --left-right --count`'s "<left>\t<right>". Pure.
func parseLeftRight(out string) (left, right int, err error) {
	f := strings.Fields(out)
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("unexpected rev-list --left-right --count output %q", out)
	}
	if left, err = strconv.Atoi(f[0]); err != nil {
		return 0, 0, err
	}
	if right, err = strconv.Atoi(f[1]); err != nil {
		return 0, 0, err
	}
	return left, right, nil
}

// OnelineLog returns up to max "<short sha> <subject>" lines for the commits in
// to that are not in from (`git log from..to`), newest first (#167).
func OnelineLog(from, to string, max int) ([]string, error) {
	out, err := Run("log", "--no-decorate", "--format=%h %s", "-n", strconv.Itoa(max), from+".."+to)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, ln := range strings.Split(out, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			lines = append(lines, ln)
		}
	}
	return lines, nil
}

// FastForwardBranch moves refs/heads/<branch> from `from` to `to`, and only as a
// fast-forward: it refuses unless from is an ancestor of to and the branch still
// points at from (#167).
//
// It moves the ref with `git branch -f`, not `update-ref`, for git's own in-use
// check: branch -f refuses a branch that any worktree has checked out OR is in
// the middle of rebasing or bisecting. Moving such a branch leaves that
// worktree's files at the old commit (its next commit reverts the move) or
// breaks the rebase's final ref update. A worktree mid-rebase has a detached
// HEAD, so `git worktree list` does not report the branch, and update-ref moved
// it anyway (measured, git 2.39). Callers should still rule out a checked-out
// branch first, for a clearer message.
func FastForwardBranch(branch, from, to string) error {
	if branch == "" || from == "" || to == "" {
		return fmt.Errorf("fast-forward needs a branch and two commits, got %q %q %q", branch, from, to)
	}
	ok, err := IsAncestor(from, to)
	if err != nil {
		return fmt.Errorf("fast-forward %s: %w", branch, err)
	}
	if !ok {
		return fmt.Errorf("fast-forward %s: %s is not an ancestor of %s", branch, from, to)
	}
	// branch -f has no old-value check, so confirm the branch has not moved since
	// the caller read it, as late as possible.
	if cur := BranchTip(branch); cur != from {
		return fmt.Errorf("fast-forward %s: it is at %s now, not %s", branch, cur, from)
	}
	cmd := exec.Command("git", "branch", "-f", branch, to)
	cmd.Env = scopedEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	if cur := BranchTip(branch); cur != to {
		return fmt.Errorf("fast-forward %s: it is at %s after the move, not %s", branch, cur, to)
	}
	return nil
}

// WorktreePaths lists every worktree path (primary first), via porcelain.
//
// Each path is taken verbatim: a worktree path may end in a space, and
// trimming it named a directory that doesn't exist (#253 review).
func WorktreePaths() ([]string, error) {
	out, err := Run("worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, ln := range strings.Split(out, "\n") {
		if strings.HasPrefix(ln, "worktree ") {
			paths = append(paths, strings.TrimPrefix(ln, "worktree "))
		}
	}
	return paths, nil
}

// WorktreeBranchesUnder returns the branch names of every worktree whose path
// is under root (the wt-managed worktree root). Detached worktrees are skipped.
// These are the "wt-managed worktree branches for this repo" used by merge-pr's
// foreign-branch guard (wt#15) — a PR head branch that is NOT one of these has
// no local wt lane and may be another window's branch merged by mistake.
func WorktreeBranchesUnder(root string) ([]string, error) {
	out, err := Run("worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var branches []string
	var curPath string
	for _, ln := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(ln, "worktree "):
			curPath = strings.TrimPrefix(ln, "worktree ")
		case strings.HasPrefix(ln, "branch "):
			br := strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(ln, "branch ")), "refs/heads/")
			if br != "" && pathUnder(curPath, root) {
				branches = append(branches, br)
			}
		}
	}
	return branches, nil
}

// WorktreeRef is a worktree's path + its checked-out branch ("" if detached).
type WorktreeRef struct {
	Path   string
	Branch string
	Head   string // the commit HEAD is at, "" for a worktree whose HEAD is unborn (#177 review)
	Locked bool   // `git worktree lock`ed: git refuses to remove it (#177)
	// Bare: the repository's own directory in a bare layout (`git clone --bare`,
	// worktrees beside or inside it): listed first, with no work tree (#201
	// review).
	Bare bool
	// Prunable: git lists it as prunable: it can't reach the worktree's .git
	// file (the directory is gone, the .git file deleted, or a directory it
	// can't enter) and the worktree is not locked (#253 review). A locked one
	// whose directory is gone (an unmounted volume) is not.
	Prunable bool
}

// BareWorktreesIn lists the bare entries of `git worktree list` run in dir: a
// bare repository's own directory, which holds no repo paths (#201 review).
// nil when there is none or git can't say.
func BareWorktreesIn(dir string) []string {
	refs, err := WorktreeListIn(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, r := range refs {
		if r.Bare {
			out = append(out, r.Path)
		}
	}
	return out
}

// WorktreeList returns every worktree of this repo with its checked-out branch.
// Detached worktrees have Branch == "". (Companion to WorktreePaths /
// WorktreeBranchesUnder — this one pairs path↔branch, which `wt doctor`'s
// upstream check needs per-worktree, #76.)
func WorktreeList() ([]WorktreeRef, error) { return WorktreeListIn("") }

// WorktreeListIn is WorktreeList with git run in dir ("" = the current directory).
func WorktreeListIn(dir string) ([]WorktreeRef, error) {
	out, err := RunDir(dir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var refs []WorktreeRef
	var cur WorktreeRef
	flush := func() {
		if cur.Path != "" {
			refs = append(refs, cur)
		}
		cur = WorktreeRef{}
	}
	for _, ln := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(ln, "worktree "):
			flush()
			cur.Path = strings.TrimPrefix(ln, "worktree ")
		case strings.HasPrefix(ln, "branch "):
			cur.Branch = strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(ln, "branch ")), "refs/heads/")
		case strings.HasPrefix(ln, "HEAD "):
			if h := strings.TrimSpace(strings.TrimPrefix(ln, "HEAD ")); !AllZeroSHA(h) {
				cur.Head = h
			}
		case ln == "locked" || strings.HasPrefix(ln, "locked "):
			cur.Locked = true
		case ln == "bare":
			cur.Bare = true
		case ln == "prunable" || strings.HasPrefix(ln, "prunable "):
			cur.Prunable = true
		}
	}
	flush()
	return refs, nil
}

// pathUnder reports whether path is root itself or nested under it.
func pathUnder(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	sep := string(filepath.Separator)
	path = strings.TrimSuffix(path, sep)
	root = strings.TrimSuffix(root, sep)
	return path == root || strings.HasPrefix(path, root+sep)
}

// WorktreeRemove removes the worktree at path. force discards untracked/dirty
// files (git refuses otherwise). Ignored files go with the worktree either way,
// as git has always removed them.
//
// git's own refusal reads a status that honours status.showUntrackedFiles, so a
// repo set to `no` let a non-force remove delete untracked files (#208,
// measured on git 2.39): `wt clean -y`, merge-pr's auto-clean and `release
// --clean` all reach here after wt's own check (IsClean). The command therefore
// carries a scoped `-c status.showUntrackedFiles=normal`, which git hands to the
// status it runs: one command's setting, never the process environment (the #92
// env-scoping lesson). The error carries git's stderr.
func WorktreeRemove(path string, force bool) error { return WorktreeRemoveIn("", path, force) }

// withUntrackedShown prefixes a git command with `-c
// status.showUntrackedFiles=normal`, so any status it runs lists untracked files
// whatever the repo's config says (#208). Pure.
func withUntrackedShown(args ...string) []string {
	return append([]string{"-c", "status.showUntrackedFiles=normal"}, args...)
}

// BranchDelete force-deletes local branch (git branch -D). Safe to call after a
// squash-merge, where the branch is not fast-forward-merged into base.
func BranchDelete(branch string) error { return BranchDeleteIn("", branch) }

// BranchDeleteIn is BranchDelete with git run in dir ("" = the cwd): after a
// worktree removal the cwd may be the directory just removed (#230).
func BranchDeleteIn(dir, branch string) error {
	_, err := RunDir(dir, "branch", "-D", branch)
	return err
}

// MainCheckout is where git runs for the repository once a worktree is
// removed: the main working tree (the parent of the shared git dir when that
// is a `.git` directory), or, in a bare repository with linked worktrees, the
// repository itself (#230 review: there git can still remove a worktree and
// delete a branch). "" otherwise (a submodule's git dir, an unusual layout) or
// when cwd is in no repository. Resolve it BEFORE removing the worktree the
// process sits in (#230): afterwards git can't run from the cwd at all.
func MainCheckout() string {
	common, err := CommonDir()
	if err != nil {
		return ""
	}
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common)
	}
	if IsBareRepo(common) {
		return common
	}
	return ""
}

// IsBareRepo reports whether dir is a bare repository's git dir.
func IsBareRepo(dir string) bool {
	bare, err := RunDir(dir, "rev-parse", "--is-bare-repository")
	return err == nil && strings.TrimSpace(bare) == "true"
}

// Cherry returns `git cherry <base> <branchRef>` output (+/- lines).
func Cherry(base, branchRef string) (string, error) {
	return Run("cherry", base, branchRef)
}

// CommitSubjects returns the one-line subjects of commits on branchRef that are
// not on base (git log --format=%s base..branchRef), newest first. Used to tell
// whether a branch carries only WIP placeholder commits (#42).
func CommitSubjects(base, branchRef string) ([]string, error) {
	out, err := Run("log", "--format=%s", base+".."+branchRef)
	if err != nil {
		return nil, err
	}
	var subjects []string
	for _, ln := range strings.Split(out, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			subjects = append(subjects, ln)
		}
	}
	return subjects, nil
}

// WorktreePrune runs `git worktree prune`, dropping administrative metadata for
// worktrees whose directories were removed out-of-band (#42). Best-effort.
func WorktreePrune() error {
	_, err := Run("worktree", "prune")
	return err
}

// HasUpstream reports whether the checkout at dir has a configured upstream
// (@{u}). ⚠ That is NOT "has been pushed": a branch cut from origin/<base> (every
// `wt new` branch) gets origin/<base> as its upstream from birth, via git's
// default branch.autoSetupMerge. Pair it with UpstreamMergeRef and
// worktree.PushedUpstream to ask "was it pushed" (#175).
func HasUpstream(dir string) bool {
	_, err := RunDir(dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
	return err == nil
}

// UpstreamMergeRef returns branch's configured merge ref (branch.<b>.merge, e.g.
// "refs/heads/main" for a `wt new` branch, "refs/heads/<b>" once pushed with -u),
// read in dir, or "" when unset or unreadable (#175).
func UpstreamMergeRef(dir, branch string) string {
	out, err := RunDir(dir, "config", "--get", "branch."+branch+".merge")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// IsInsideWorktree reports whether dir is a live git worktree (its .git resolves
// and rev-parse succeeds). Distinguishes a real worktree from a leftover empty
// directory whose worktree was removed out-of-band (#62).
func IsInsideWorktree(dir string) bool {
	out, err := RunDir(dir, "rev-parse", "--is-inside-work-tree")
	return err == nil && strings.TrimSpace(out) == "true"
}

// IsTracked reports whether path is known to git — tracked in the index (so a
// path deleted in the working tree but still in git returns true). Used by
// `wt check` to distinguish a deleted/renamed path from a typo (#93). The path
// is that one file (literalPath, #204): read as a pattern, `sub/[y].md` was
// "tracked" because sub/y.md is, and `wt check` cleared a path that names
// nothing.
func IsTracked(path string) bool {
	_, err := Run("ls-files", "--error-unmatch", "--", literalPath(path))
	return err == nil
}

// IsTrackedIn is IsTracked with path read relative to dir instead of the
// current directory. MCP wt_check reads its paths from the repo root, whatever
// directory the server was started in (#181 review); both it and `wt check` ask
// the worktree that holds the repo path an argument resolves to (#201).
func IsTrackedIn(dir, path string) bool {
	_, err := RunDir(dir, "ls-files", "--error-unmatch", "--", literalPath(path))
	return err == nil
}

// TrackedFolded lists the index entries of the worktree at dir that path names
// when case is ignored (`:(literal,icase)`, #201): the file itself under any
// spelling of its name, or every file under a directory so spelled. On a
// case-insensitive filesystem a file renamed by case alone on disk (mv, not git
// mv) is still the index's spelling to git: status and diff report that one, so
// it is the name another window's edit is listed under. Read NUL-separated, never
// quoted (#200). nil when git tracks nothing there or can't say.
func TrackedFolded(dir, path string) []string {
	out, err := runRaw(dir, "ls-files", "-z", "--", ":(literal,icase)"+path)
	if err != nil {
		return nil
	}
	return splitNUL(out)
}

// IgnoreCaseIn is IgnoreCase for the repository at dir.
func IgnoreCaseIn(dir string) bool { return ignoreCaseIn(dir) }

// CountUnshipped counts cherry "+" lines (commits with no patch-equivalent on
// base). Zero means the branch is fully shipped (squash-merge safe).
func CountUnshipped(base, branchRef string) (int, error) {
	out, err := Cherry(base, branchRef)
	if err != nil {
		return -1, err
	}
	n := 0
	for _, ln := range strings.Split(out, "\n") {
		if strings.HasPrefix(ln, "+") {
			n++
		}
	}
	return n, nil
}

// AllZeroSHA reports whether ref is git's all-zero object id — the sentinel a
// pre-push line carries for the remote side of a brand-new branch (nothing on
// the remote yet) or the local side of a branch deletion.
func AllZeroSHA(ref string) bool {
	ref = strings.TrimSpace(ref)
	return ref != "" && strings.Trim(ref, "0") == ""
}

// RangeChangedPaths returns the repo-relative paths this branch CONTRIBUTES over
// `from` — `git diff --name-only from...to` (THREE-dot: the diff since the
// merge-base, i.e. what `to` added, ignoring whatever `from` advanced by). Used
// by the pre-push collision check (#74) to scope the check to the OUTGOING
// commits, not the whole worktree.
//
// Three-dot is load-bearing. With two-dot (`from..to`), a branch BEHIND `from`
// (you branched, base moved on, you did NOT rebase) diffs base's tree against
// yours and reports every file base gained as an outgoing change (a reversal),
// so the guard blocked on files the pusher never touched — the more behind, the
// more it invented — contradicting `wt check`/`status`, which scope with
// three-dot (TouchedFiles, "committed-on-branch vs base since merge-base"). This
// is the #106 family for the not-rebased case: #106 moved the `from` ref to base,
// but two-dot still diverged whenever base wasn't already an ancestor of `to`.
// For a fast-forward (from is an ancestor of to) three-dot == two-dot, so the FF
// case is unchanged. A move is listed by both paths (noRenames), and every path
// as it is, never C-quoted (nulPaths, #200). Runs in dir (empty → cwd).
// Best-effort.
func RangeChangedPaths(dir, from, to string) ([]string, error) {
	out, err := runRaw(dir, "diff", "--name-only", noRenames, nulPaths, from+"..."+to)
	if err != nil {
		return nil, err
	}
	return splitNUL(out), nil
}

// IsUntracked reports whether path exists in worktree but is NOT tracked by git
// ("?? path" in porcelain) — a new file never added/staged/committed there. Such
// a file has no diff and cannot be pushed, so it can't cause a merge collision
// until it's actually committed (#113). Scoped to the one path; "" worktree or
// any git error → false (fail-safe: don't claim untracked when we can't tell).
func IsUntracked(worktree, path string) bool {
	if worktree == "" {
		return false
	}
	// Read-only: this asks about ANOTHER window's worktree, once per prompt from
	// the agent banner, so it must not take that window's index.lock (#182).
	// literalPath (#204): as a pattern, "a[1].md" also listed an untracked a1.md
	// there, every line read "?? ", and a real collision on a committed a[1].md
	// was downgraded to advisory.
	out, err := runRawReadOnly(worktree, "status", "--porcelain", "--untracked-files=all", "--", literalPath(path))
	if err != nil {
		return false
	}
	// PURELY untracked only: every porcelain line for the path must be "?? ". A
	// coexisting index-side line means a pushable staged change is ALSO present —
	// e.g. `git rm --cached foo` (file kept on disk) emits BOTH "D  foo" (a staged,
	// committable deletion) and "?? foo". That deletion can collide (delete/modify)
	// with another window's edit, so it must NOT be downgraded (mirrors the #109
	// staged-deletion lesson). Any non-"?? " line → not purely untracked → false.
	// Only the status columns are read, so this stays line-based, unlike the
	// path listers (nulPaths): without -z every entry is one line, a newline in
	// its name quoted (#200).
	sawUntracked := false
	for _, ln := range strings.Split(out, "\n") {
		if ln == "" {
			continue
		}
		if !strings.HasPrefix(ln, "?? ") {
			return false
		}
		sawUntracked = true
	}
	return sawUntracked
}

// WorktreeBlob returns the git blob hash of the WORKING-TREE file at path inside
// worktree (`git hash-object`), and whether it could be hashed. Lets a caller
// compare a window's on-disk content against a ref without a diff (#109).
// hash-object takes a file, not a pathspec, so path is already literal.
func WorktreeBlob(worktree, path string) (string, bool) {
	out, err := RunDir(worktree, "hash-object", "--", path)
	if err != nil || out == "" {
		return "", false
	}
	return out, true
}

// RefBlob returns the git blob hash of path at ref inside worktree (`ref:path`),
// and whether it resolved. ref "" reads the STAGED blob, as `:0:path`: in the
// short `:path` form a name like "1:x.md" reads as stage 1 of x.md (#204).
// Absent ref or path → ("", false) via --verify --quiet, so the caller fails
// safe (#109). The path after a ref's colon is read literally, never as a
// pattern.
func RefBlob(worktree, ref, path string) (string, bool) {
	if ref == "" {
		ref = ":0"
	}
	out, err := RunDir(worktree, "rev-parse", "--verify", "--quiet", ref+":"+path)
	if err != nil || out == "" {
		return "", false
	}
	return out, true
}

// RefFileText returns the text of the regular file at path in commit ref and
// whether ref has an entry there (#223). path is from the repository's top
// (`--full-tree`, so the cwd doesn't matter) and compared exactly. Absent is
// only what `git ls-tree` says: no entry at path in a commit that resolves. An
// error when ref does not resolve to a commit, when the entry is a symlink (a
// blob read would hand back the link's target as if it were the file, #223
// review), a directory or a submodule, or when the blob can't be read: in a
// partial clone a blob never fetched is in the tree but not here, and git
// fetches it on the read (or fails offline), which is no ref without the file.
func RefFileText(ref, path string) (string, bool, error) {
	if _, err := Run("rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
		return "", false, fmt.Errorf("%s does not resolve to a commit here", ref)
	}
	out, err := runRaw("", "ls-tree", "-z", "--full-tree", ref, "--", path)
	if err != nil {
		return "", false, fmt.Errorf("cannot list %s in %s: %w", path, ref, err)
	}
	mode, kind, oid, ok := lsTreeEntry(out, path)
	if !ok {
		return "", false, nil
	}
	switch {
	case mode == "120000":
		return "", false, fmt.Errorf("%s in %s is a symlink, which wt does not follow", path, ref)
	case kind != "blob":
		return "", false, fmt.Errorf("%s in %s is a %s, not a file", path, ref, kind)
	}
	text, err := runRaw("", "cat-file", "blob", oid)
	if err != nil {
		return "", false, fmt.Errorf("cannot read %s in %s: %w", path, ref, err)
	}
	return text, true, nil
}

// lsTreeEntry finds the entry named exactly path in `git ls-tree -z` output
// (`<mode> SP <type> SP <oid> TAB <path> NUL` per entry): its mode, type and
// object id. A pattern git matched that is not path itself is skipped. Pure.
func lsTreeEntry(out, path string) (mode, kind, oid string, ok bool) {
	for _, e := range splitNUL(out) {
		meta, name, found := strings.Cut(e, "\t")
		if !found || name != path {
			continue
		}
		f := strings.Fields(meta)
		if len(f) != 3 {
			continue
		}
		return f[0], f[1], f[2], true
	}
	return "", "", "", false
}

// ResolveRemoteBase returns the best last-known base ref for offline base-drift
// checks (#78): the remote-tracking `origin/<base>` if it exists (what the PR
// will actually merge into), else the local `<base>`, else "" when neither
// resolves. No network — reads only refs already in the object store.
func ResolveRemoteBase(base string) string {
	if base == "" {
		return ""
	}
	for _, ref := range []string{"refs/remotes/origin/" + base, "refs/heads/" + base} {
		if _, err := Run("rev-parse", "--verify", "--quiet", ref); err == nil {
			return ref
		}
	}
	return ""
}

// RemoteURL returns the configured URL for a remote ("" when the remote does
// not exist). Used to work out which forge host this repo actually talks to,
// so gh-auth checks can be scoped to it rather than assuming github.com (#100).
func RemoteURL(remote string) string {
	if remote == "" {
		remote = "origin"
	}
	out, err := Run("remote", "get-url", remote)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// Remotes lists the configured remotes' names, in `git remote` order; nil on
// error.
func Remotes() []string {
	out, err := Run("remote")
	if err != nil {
		return nil
	}
	return strings.Fields(out)
}

// BehindCount returns how many commits base is ahead of head (`git rev-list
// --count head..base`) — the "behind main by N" signal (#78). -1 when it can't
// be computed (bad refs), so the caller can suppress the line rather than lie.
func BehindCount(head, base string) int {
	out, err := Run("rev-list", "--count", head+".."+base)
	if err != nil {
		return -1
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return -1
	}
	return n
}

// MergeTreeConflicts performs an in-memory 3-way merge of head into base via
// `git merge-tree --write-tree --name-only -z` — NO network, NO worktree
// mutation, NO index touch (git >= 2.38, which also has -z). It returns the
// conflicting repo-relative paths, verbatim (nulPaths, #200), empty when clean,
// whether the merge conflicted, and an error ONLY when merge-tree itself could
// not run (bad refs / ancient git) so the caller fails open rather than blocking
// a push on a tooling gap. Backs the #78 "this PR will get NO CI until rebased"
// warning.
func MergeTreeConflicts(base, head string) (paths []string, conflicted bool, err error) {
	cmd := exec.Command("git", "merge-tree", "--write-tree", "--name-only", nulPaths, base, head)
	cmd.Env = scopedEnv()
	out, runErr := cmd.Output()
	if runErr == nil {
		return nil, false, nil // exit 0 → clean merge
	}
	ee, ok := runErr.(*exec.ExitError)
	if !ok {
		return nil, false, runErr // couldn't exec git at all
	}
	if ee.ExitCode() != 1 {
		return nil, false, fmt.Errorf("git merge-tree exit %d", ee.ExitCode())
	}
	// Exit 1 = conflicts.
	return parseMergeTreeConflictPaths(string(out)), true, nil
}

// parseMergeTreeConflictPaths pulls the conflicted paths out of `git merge-tree
// --write-tree --name-only -z` stdout. The format is NUL-terminated records:
//
//	<toplevel-tree-oid>
//	<conflicted path>...        (one record each, verbatim)
//	                            (an empty record)
//	<informational messages>... (only with messages on, git's default)
//
// so we skip record 0 (the tree OID) and take records up to the first empty one
// (the separator before the messages). Pure — unit-tested.
func parseMergeTreeConflictPaths(out string) []string {
	recs := strings.Split(out, "\x00")
	if len(recs) <= 1 {
		return nil
	}
	var paths []string
	for _, r := range recs[1:] {
		if r == "" {
			break
		}
		paths = append(paths, r)
	}
	return paths
}

// TouchedFiles returns the union of (a) uncommitted changes in the worktree at
// dir and (b) files this branch changed vs base (merge-base diff). This is the
// "what is this window working on right now" set used for collision detection.
//
// err (an *UnreadError) is non-nil when (a) can't be read: `git status` fails,
// as it does for a branch holding an object the repo lacks or an unreadable
// index (an index.lock does not fail it; measured, git 2.39), or it succeeds
// but says it could not read some paths (Partial, statusMissed). The window
// is then unread, never "no changes" (#253); files holds what was read, and
// CommitsRead says whether (b) was. See statusError for the reasons (ErrNoDir,
// ErrGitDirOnly); Scan leaves out a bare repository, and a worktree git lists
// as prunable whose directory is gone. (b) failing alone is no error: it fails
// for a branch with no commits, with no base, or with no merge base with it,
// and those have nothing committed to list.
func TouchedFiles(dir, base string) (files []string, err error) {
	set := map[string]struct{}{}

	// (a) uncommitted (staged + unstaged + untracked) via porcelain, -z and
	// raw-read (nulPaths, #200): each path verbatim, never C-quoted, and the
	// positional "XY " status prefix intact. A rename/copy records BOTH sides
	// (#28, parsePorcelainZ): keeping only the new path misses a rename/modify
	// clash.
	//
	// --untracked-files=all (#27): git's DEFAULT untracked mode collapses a
	// fully-untracked directory to a single "dir/" entry, which never
	// string-matches another window's specific "dir/foo.go" in Overlaps — so a
	// collision under a freshly-created dir goes silently undetected. -uall
	// lists each new file at its full path. Gitignored files stay excluded, so
	// the cost is bounded to genuinely-new files.
	var unread error
	partial := false
	if out, stderr, serr := gitOutputStderr(dir, "status", "--porcelain", nulPaths, "--untracked-files=all"); serr == nil {
		for _, p := range parsePorcelainZ(string(out)) {
			set[p] = struct{}{}
		}
		if missed := statusMissed(dir, string(stderr)); missed != "" {
			unread, partial = fmt.Errorf("git status: %s", missed), true
		}
	} else {
		unread = statusError(dir, serr)
	}

	// (b) committed-on-branch vs base (three-dot = since merge-base). A COMMITTED
	// move records both paths too (noRenames), like the staged one above, and
	// every path is verbatim (nulPaths).
	commitsRead := false
	for _, ref := range []string{"origin/" + base, base} {
		if out, err := runRaw(dir, "diff", "--name-only", noRenames, nulPaths, ref+"...HEAD"); err == nil {
			for _, p := range splitNUL(out) {
				set[p] = struct{}{}
			}
			commitsRead = true
			break // first ref that resolves wins
		}
	}

	files = make([]string, 0, len(set))
	for f := range set {
		files = append(files, f)
	}
	if unread != nil {
		err = &UnreadError{Reason: unread, Partial: partial, CommitsRead: commitsRead}
	}
	return files, err
}

// UnreadError is TouchedFiles' error (#253): why the window's uncommitted
// changes were not (all) read, and what of it was (#254 review).
type UnreadError struct {
	Reason error
	// Partial: git status succeeded but said it could not read some paths;
	// the rest were read.
	Partial bool
	// CommitsRead: the branch's committed changes were listed. When git
	// failed before reading anything there (a directory it can't enter, a
	// checkout git no longer recognises, a branch at a missing object), they
	// were not.
	CommitsRead bool
}

func (e *UnreadError) Error() string { return e.Reason.Error() }
func (e *UnreadError) Unwrap() error { return e.Reason }

// statusMissed is what a successful `git status` says on stderr it could not
// read, condensed (capLines); "" when it read everything (#254 review).
// Measured, git 2.39: "warning: could not open directory 'd/': Permission
// denied" (a directory it can't list, so its untracked files are missing) and
// "d/k.txt: Permission denied" (a tracked file it can't stat, so its edit is
// missing). A "<path>: <text>" line counts only when its path (before the
// LAST ": ", so a path holding ": " stays whole) is in dir: its first
// component exists there, as git prints these relative to the work tree.
// Other stderr on a successful status (line endings, an fsmonitor hook's or
// a post-index-change hook's output, GIT_TRACE) names no path in the window,
// and counting it named a healthy window unread on every turn (review rounds
// 5, 6). The error text itself is not matched: musl words it differently
// from glibc and macOS ("Symbolic link loop").
func statusMissed(dir, stderr string) string {
	var missed []string
	for _, ln := range strings.Split(stderr, "\n") {
		ln = strings.TrimSpace(ln)
		switch {
		case strings.HasPrefix(ln, "warning: could not open directory "):
			missed = append(missed, ln)
		case ln == "" || strings.HasPrefix(ln, "warning:") || strings.HasPrefix(ln, "hint:") ||
			strings.HasPrefix(ln, "error:") || strings.HasPrefix(ln, "fatal:"):
		default:
			if i := strings.LastIndex(ln, ": "); i > 0 && pathInWindow(dir, ln[:i]) {
				missed = append(missed, ln) // "<path>: <error>"
			}
		}
	}
	return capLines(missed, 3)
}

// pathIn reports whether p, as git prints a work tree path (relative,
// slash-separated), names something in dir: its first component exists
// there. The rest may not be reachable, which is why git complained. Never
// under .git: git reports no missed read there, but a failing hook's own
// error names `.git/hooks/<hook>` (round 7).
func pathIn(dir, p string) bool {
	if p == "" || filepath.IsAbs(p) {
		return false
	}
	first, _, _ := strings.Cut(p, "/")
	if first == "" || first == "." || first == ".." || first == ".git" {
		return false
	}
	_, err := os.Lstat(filepath.Join(dir, first))
	return err == nil
}

// pathInWindow is pathIn for the window at dir or any submodule
// .gitmodules lists in it: git prints a path it could not read inside a
// submodule relative to that submodule (round 7). .gitmodules is read only
// here, after status printed a candidate line.
func pathInWindow(dir, p string) bool {
	if pathIn(dir, p) {
		return true
	}
	b, err := os.ReadFile(filepath.Join(dir, ".gitmodules"))
	if err != nil {
		return false
	}
	for _, ln := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(ln), "=")
		if ok && strings.TrimSpace(k) == "path" && pathIn(filepath.Join(dir, strings.TrimSpace(v)), p) {
			return true
		}
	}
	return false
}

// capLines joins at most max of lines with "; ", then says how many more:
// an unread reason rides on every hook and status line, and one unreadable
// directory of tracked files gave a line per file (#254 review).
func capLines(lines []string, max int) string {
	if len(lines) <= max {
		return strings.Join(lines, "; ")
	}
	return fmt.Sprintf("%s; and %d more", strings.Join(lines[:max], "; "), len(lines)-max)
}

// CommittedFilesAt is TouchedFiles' committed part for a branch at head,
// read from the current repository (#256): what a window git can't run in
// committed, by the head `git worktree list` records for it. An error when no
// base resolves or git can't read head (a missing object).
func CommittedFilesAt(base, head string) ([]string, error) {
	top := topDir() // diff.relative would list a subdirectory's paths only (#259 review)
	var err error
	for _, ref := range []string{"origin/" + base, base} {
		var out string
		if out, err = runRaw(top, "diff", "--name-only", noRenames, nulPaths, ref+"..."+head); err == nil {
			return splitNUL(out), nil
		}
	}
	return nil, err
}

// ChangedRangesAt is ChangedRanges for a window read at its commit head
// (#256): its committed changes only, in the base frame, measured from the
// current repository because git can't run in its directory. ok=false when
// no base resolves or git fails; callers grade that fail-safe, as nil from
// ChangedRanges.
func ChangedRangesAt(base, head, file string) ([]LineRange, bool) {
	top := topDir()
	ref, sha, hasBase := resolveBaseRef(top, base)
	if !hasBase {
		return nil, false
	}
	return changedRanges(top, ref, sha, file, &pendingSide{commit: head})
}

// topDir is the top of the work tree holding the current directory, "" when
// there is none: a `-- <path>` pathspec is read from git's working directory,
// so a repo-relative path diffed from a subdirectory named another file
// (#259 review: from a subdirectory the at-commit grade read clear).
func topDir() string {
	top, err := RepoRoot()
	if err != nil {
		return ""
	}
	return top
}

// ChangedDocEditsAt is ChangedDocEdits for a window read at its commit head
// (#256), from the current repository. Without a base, or when a diff fails,
// every section (All), as ChangedDocEdits does.
func ChangedDocEditsAt(base, head, file string) DocEdits {
	top := topDir()
	ref, sha, hasBase := resolveBaseRef(top, base)
	if !hasBase {
		return DocEdits{New: wholeFile, All: true}
	}
	if mb := behindMergeBaseFrom(top, ref, sha, file, head); mb != "" {
		if out, err := runRaw(top, gradeDiff([]string{mb, head}, file)...); err == nil {
			return withBaseClaims(top, ref, mb, file, out, docEditsFrom(top, mb+":"+file, out, false))
		}
	}
	out, err := runRaw(top, gradeDiff([]string{ref, head}, file)...)
	if err != nil {
		return DocEdits{New: wholeFile, All: true}
	}
	return docEditsFrom(top, ref+":"+file, out, false)
}

// CommitAge is how long ago commit rev was made, read from the current
// repository (#256: a window git can't run in, aged by its head).
func CommitAge(rev string, now time.Time) (time.Duration, error) {
	out, err := RunDir("", "log", "-1", "--format=%ct", rev)
	if err != nil {
		return 0, err
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return 0, err
	}
	return now.Sub(time.Unix(ts, 0)), nil
}

// TopLevelNames lists the names at the top of rev's tree, read from the
// current repository (#257), whatever the cwd (--full-tree; round 3: from a
// subdirectory it listed that directory).
func TopLevelNames(rev string) ([]string, error) {
	out, err := runRaw("", "ls-tree", "-z", "--name-only", "--full-tree", rev)
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 }), nil
}

// IndexHolds reports whether the index of the work tree at dir lists a path
// under any of names (top-level names) (#257 review). It reads `git ls-files`
// as it streams and stops at the first match: the names as pathspecs ran
// past the argument limit (9,000 long names), and the whole listing was read
// only to test it for one entry. false when it can't be read.
func IndexHolds(dir string, names []string) bool {
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	cmd := exec.Command("git", "ls-files", "-z", "--cached")
	cmd.Dir = dir
	cmd.Env = scopedEnv()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return false
	}
	if err := cmd.Start(); err != nil {
		return false
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	r := bufio.NewReader(out)
	for {
		p, err := r.ReadString(0)
		if top, _, _ := strings.Cut(strings.TrimSuffix(p, "\x00"), "/"); top != "" && want[top] {
			return true
		}
		if err != nil {
			return false
		}
	}
}

// HeadAt is what HEAD is in the work tree at dir: the branch it names, or
// the commit a detached HEAD is at; both "" when git can't say (#257 round
// 9: read from the file, a symlinked HEAD or a reftable stub said nothing).
func HeadAt(dir string) (branch, head string) {
	if ref, err := RunDir(dir, "symbolic-ref", "-q", "HEAD"); err == nil {
		if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			return b, ""
		}
		return "", ""
	}
	if h, err := RunDir(dir, "rev-parse", "--verify", "-q", "HEAD"); err == nil {
		return "", h
	}
	return "", ""
}

// SparseCheckout reports whether the work tree at dir is a sparse checkout,
// whose files may all be left out on purpose (#257).
func SparseCheckout(dir string) bool {
	out, err := RunDir(dir, "config", "--type=bool", "core.sparseCheckout")
	return err == nil && out == "true"
}

// ErrGitDirOnly is TouchedFiles' error for a worktree entry that is itself a
// git directory: a bare repository (Scan leaves those out: no work tree), or
// the main entry of a `--separate-git-dir` repository, whose work tree exists
// but git does not say where (#253 review).
var ErrGitDirOnly = errors.New("it is the repository's git directory, and git does not list where its work tree is (a --separate-git-dir layout)")

// ErrNoDir is TouchedFiles' error when git could not run in the directory at
// all (gone but locked, or one it can't enter, even one it may read): neither
// its uncommitted nor its committed changes were read (#254 review).
var ErrNoDir = errors.New("directory unreadable")

// statusError is why `git status` failed in dir (serr). When git never ran
// because of dir itself, it is ErrNoDir: Go's start-up stat of the directory
// failed ("chdir", e.g. it is gone), or the child could not enter it ("fork/
// exec" with permission denied, which a directory it may read but not enter
// also gives). Any other start failure (too many open files) keeps its own
// text. A dir that is itself a git directory with no work tree git knows is
// ErrGitDirOnly. A submodule's git dir has one (core.worktree), and a
// directory merely inside a git directory (a worktree nested in a bare
// repository that lost its .git file) is no git directory: both are real
// failures, with git's reason. Asked only after status fails.
func statusError(dir string, serr error) error {
	var ee *exec.ExitError
	if !errors.As(serr, &ee) {
		var pe *os.PathError
		switch {
		case errors.As(serr, &pe) && pe.Op == "chdir":
			return fmt.Errorf("%w: %v", ErrNoDir, pe)
		case errors.As(serr, &pe) && pe.Op == "fork/exec" && errors.Is(pe.Err, os.ErrPermission):
			return fmt.Errorf("%w: can't enter %s: %v", ErrNoDir, dir, pe.Err)
		}
		return fmt.Errorf("git status: %v", serr)
	}
	if gd, err := runPath(dir, "rev-parse", "--path-format=absolute", "--git-dir"); err == nil && resolvedPath(gd) == resolvedPath(dir) {
		if _, terr := runPath(dir, "rev-parse", "--show-toplevel"); terr != nil {
			return ErrGitDirOnly
		}
	}
	return fmt.Errorf("git status: %s", exitText(serr))
}

// exitText is a failed git call's error as git put it: the stderr an
// *exec.ExitError from Output carries, condensed by gitStderr, else err's
// own text.
func exitText(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if lines := gitStderrLines(string(ee.Stderr)); len(lines) > 0 {
			return capLines(lines, 3) // capped by line, never mid-path (round 6)
		}
	}
	return err.Error()
}

// LineRange is a 1-based inclusive span of lines. ChangedRanges emits these in
// BASE coordinates (the base ref's line numbers, #29) so two windows that fork
// from the same base can be compared in one frame.
//
// A base-frame range is one edit, with its shape: a CHANGE of lines Start..End
// (rewritten or deleted), or, with Gap set, a pure INSERTION into the gap
// between lines Start and End = Start+1 (Start 0 is above line 1). The shape is
// what git's 3-way rule needs (Conflicts, #199): two changes are one conflict
// region whenever no unchanged line separates them, while an insertion meets
// only a change to a line on either side of its gap, or another insertion at the
// same gap. Spans alone can't say that: an insertion spans both neighbours of its
// gap, so a touch rule over spans claims one line too many next to every
// insertion. A NEW-frame range (ChangedRangesNew, uncommittedRangesNew) never
// sets Gap; a pure deletion there spans the gap's neighbours, so a change rule
// over it errs toward flagging.
type LineRange struct {
	Start, End int
	Gap        bool `json:"Gap,omitempty"`
}

// Overlaps reports whether two line ranges intersect, as spans of lines (an
// insertion's span is its gap's two neighbours). For matching lines (a section
// heading, a display span), not for grading two edits: that is Conflicts.
func (r LineRange) Overlaps(o LineRange) bool {
	return r.Start <= o.End && o.Start <= r.End
}

// Conflicts reports whether the edits r and o, in one frame, are ONE conflict
// region in a git 3-way merge (#199): two changes that overlap or touch with no
// unchanged line between them (one window edits line 10, the other line 11), an
// insertion and a change that includes a line on either side of its gap, or two
// insertions at one gap. An insertion after line 10 and a change of line 12 stay
// apart, as do insertions after lines 10 and 11. It is hunksConflict on the two
// edits' old sides, the rule a behind branch's hunks are mapped by (#184), so
// every grader that compares two windows follows git there too. Pure.
func (r LineRange) Conflicts(o LineRange) bool {
	return hunksConflict(r.oldSide(), o.oldSide())
}

// oldSide is r as the old side of a diff hunk: a zero-count insertion after line
// Start for a Gap, else a change of its lines (at least one). Pure.
func (r LineRange) oldSide() diffHunk {
	if r.Gap {
		return diffHunk{oldStart: r.Start}
	}
	return diffHunk{oldStart: r.Start, oldCount: max(r.End-r.Start+1, 1)}
}

// gapAfter is the insertion into the gap below line p (0: above line 1).
func gapAfter(p int) LineRange { return LineRange{Start: p, End: p + 1, Gap: true} }

// parseHunkRanges extracts NEW-side line ranges from unified-diff (-U0) output.
// A side with no lines (a pure deletion) spans the surviving lines around its gap
// [start, start+1] and is not marked Gap: the new frame only attributes a diff to
// the current file's lines (sections), it never grades two windows.
func parseHunkRanges(diff string) []LineRange {
	var out []LineRange
	for _, h := range parseHunks(diff) {
		out = append(out, sideRange(h.newStart, h.newCount))
	}
	return out
}

// parseHunkRangesOld extracts BASE-side (OLD) ranges from -U0 output (#29), one
// edit per hunk with its shape: a pure insertion (no old line) is a Gap. Grading
// in base coordinates is what lets two windows' ranges be compared in a single
// shared frame: once either has an insert/delete before a shared region, their
// NEW-side numbers diverge and a same-base-line conflict grades disjoint.
func parseHunkRangesOld(diff string) []LineRange {
	var out []LineRange
	for _, h := range parseHunks(diff) {
		out = append(out, editRange(h.oldStart, h.oldCount))
	}
	return out
}

// editRange is one side of a hunk as an edit in that side's frame: count lines
// from start, or for a zero count the gap after start (git reports a side with no
// lines by the line before its gap). Pure.
func editRange(start, count int) LineRange {
	if count == 0 {
		return gapAfter(start)
	}
	return LineRange{Start: start, End: start + count - 1}
}

// ChangedRanges returns the edits made to file in the worktree at dir, expressed
// in BASE coordinates (#29): line numbers of the base ref's copy of the file.
// Every window is reported in that one shared frame, so the graders
// (collide.ConflictSpans) compare like-for-like even after one window has
// inserts/deletes before a shared edit region (the pre-#29 latent false
// negative: NEW-side numbers from separate diffs, in separate frames). Each edit
// keeps its shape, a change or an insertion (LineRange.Gap), which is what
// grading two windows by git's 3-way rule needs (#199).
//
// The ranges are the window's OWN edits (committed + staged + unstaged), never
// the base's. For a branch up to date with base that is the old side of one
// `git diff -U0 <base> -- <file>` (base commit vs the working tree). A branch
// BEHIND base still holds the old text of everything base changed after it
// forked, so that same diff reads base's later edits as the branch's: a block
// base inserted (#142), a line base modified (#184). Another window editing
// those lines then "overlapped" a branch that never touched them, a false HIGH
// that blocked the pre-push hook. So a behind branch is measured from its merge
// base instead: `git diff -U0 <merge-base> -- <file>` holds only the branch's
// own edits, in merge-base line numbers, and they are moved into base line
// numbers through base's own hunks since that merge base (mapHunksToBase).
// Where a branch edit and a base edit meet (they overlap, or touch with no
// unchanged line between: git's 3-way conflict rule), the branch's range also
// covers base's replacement text there, so a window editing that text still
// conflicts with it: a real conflict is never mapped away. A file absent at the
// merge base (each side added its own: an add/add) keeps the plain base diff,
// which compares the two versions directly (#142 review).
//
// nil when git could not measure the file at all (ChangedRangesChecked has the
// explicit ok): the graders read an empty side as indeterminate, so that grades
// HIGH, never disjoint.
//
// Fallback: when neither origin/<base> nor <base> resolves (a base-less repo,
// where cross-window base comparison is meaningless anyway), degrade to the
// NEW-side uncommitted hunks so a single window still self-reports.
func ChangedRanges(dir, base, file string) []LineRange {
	r, _ := ChangedRangesChecked(dir, base, file)
	return r
}

// ChangedRangesChecked is ChangedRanges with a failed measurement made explicit:
// ok=false when git could not diff the file at all. A caller that UNIONS these
// ranges with others (the pre-edit hooks add an agent's pending edit to them)
// must then fall back to a conservative grade: there an empty set would read as
// "no edits", where the graders read it as indeterminate.
//
// Every diff names file as that one file (literalPath, #204). Read as a
// pattern, "*.md" folded every .md file's hunks into this one's, and
// ":colon.md" measured colon.md instead, so its own edits never counted.
func ChangedRangesChecked(dir, base, file string) (ranges []LineRange, ok bool) {
	ref, sha, hasBase := resolveBaseRef(dir, base)
	if !hasBase {
		return uncommittedRangesNew(dir, file)
	}
	return changedRanges(dir, ref, sha, file, nil)
}

// ChangedRangesWith is ChangedRangesChecked as it will read once the worktree's
// copy of file holds content: an agent's edit, measured before it is made, so
// the pre-edit hooks grade exactly what `wt check` grades once it lands (#108,
// #199 review). It is the same measurement, the same diffs and the same
// merge-base mapping (changedRanges), with content in the working tree's place.
// content goes through the file's clean filters as a working-tree file does
// (hash-object --path) and is written to a throwaway object directory, so the
// repo's own objects are only read.
//
// ok=false when it can't be measured that way: no base ref (a base-less repo
// grades the index, which content can't stand in for), file absent from the
// commit it is measured from (the working tree's diff reports it as new, or not
// at all while it is untracked), or a git error. The caller then falls back to
// a file-level heads-up.
func ChangedRangesWith(dir, base, file string, content []byte) ([]LineRange, bool) {
	ref, sha, hasBase := resolveBaseRef(dir, base)
	if !hasBase {
		return nil, false
	}
	objects, err := run(dir, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	// The alternates list is ':'-separated; a quoted entry is git's escape, and
	// one simple refusal beats getting its quoting right.
	if err != nil || objects == "" || strings.ContainsAny(objects, ":\"") {
		return nil, false
	}
	tmp, err := os.MkdirTemp("", "wt-pending-")
	if err != nil {
		return nil, false
	}
	defer os.RemoveAll(tmp)
	env := []string{"GIT_OBJECT_DIRECTORY=" + tmp, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + objects}
	out, err := gitOutput(dir, env, content, "hash-object", "-w", "--stdin", "--path", file)
	blob := strings.TrimSpace(string(out))
	if err != nil || blob == "" {
		return nil, false
	}
	return changedRanges(dir, ref, sha, file, &pendingSide{blob: blob, env: env})
}

// pendingSide stands in for the working tree's copy of a file in a range
// measurement: a blob, read with env (ChangedRangesWith). nil = the working tree.
type pendingSide struct {
	blob string
	env  []string
	// commit: the window's side is this commit's tree, not a blob or its
	// working tree (#256: a window git can't run in, read at the head git
	// worktree list records for it).
	commit string
}

// diffFrom is the grading diff of file from commit old to the working tree, or
// to the pending blob in its place.
func (p *pendingSide) diffFrom(dir, old, file string) (string, error) {
	switch {
	case p == nil:
		return runRaw(dir, gradeDiff([]string{old}, file)...)
	case p.commit != "":
		return runRaw(dir, gradeDiff([]string{old, p.commit}, file)...)
	}
	out, err := gitOutput(dir, p.env, nil, gradeDiff([]string{old + ":" + file, p.blob}, "")...)
	return string(out), err
}

// changedRanges is ChangedRangesChecked's measurement from base ref (at sha),
// with the working tree's copy of file, or the pending one in its place.
func changedRanges(dir, ref, sha, file string, pending *pendingSide) ([]LineRange, bool) {
	tip := "HEAD"
	if pending != nil && pending.commit != "" {
		tip = pending.commit
	}
	if mb := behindMergeBaseFrom(dir, ref, sha, file, tip); mb != "" {
		own, ownErr := pending.diffFrom(dir, mb, file)
		moved, movedErr := runRaw(dir, gradeDiff([]string{mb, ref}, file)...)
		if ownErr == nil && movedErr == nil {
			return mapHunksToBase(parseHunks(own), parseHunks(moved)), true
		}
		// Can't measure from the merge base: fall through to the plain base diff,
		// which over-reports (base's own edits read as the branch's). A noisy
		// grade, never a hidden one.
	}
	out, err := pending.diffFrom(dir, ref, file)
	if err != nil {
		return nil, false
	}
	return parseHunkRangesOld(out), true
}

// gradeDiffFlags make every range-measuring diff align edits the way a merge
// does (#199 review). The conflicts wt predicts are merge-ort's (git merge,
// rebase, merge-tree, the forge's merge button), which compares each side with
// the merge base by histogram diff and without the indent heuristic, while a
// plain `git diff` uses myers, the indent heuristic and whatever diff.algorithm
// the user set. Where an edit can sit in more than one place (an inserted "}"
// or blank line beside an equal one, a rewrite among repeated lines), the two
// put it in different gaps, and graded by git's rule (an insertion meets only
// its gap's neighbours) one gap apart is clean while git conflicts: misses main
// caught with its looser spans. The rest pin hunks to -U0 whatever the config
// (diff.interHunkContext, color.diff=always, diff.external, a textconv driver);
// a flag beats config, GIT_CONFIG_PARAMETERS included, and GIT_DIFF_OPTS, which
// beats -U0, is stripped from scopedEnv.
var gradeDiffFlags = []string{
	"--diff-algorithm=histogram", "--no-indent-heuristic", "--inter-hunk-context=0",
	"--no-color", "--no-ext-diff", "--no-textconv",
}

// gradeDiff is the argument list of one range-measuring diff: `diff -U0` over
// revs (none: the index against the working tree), gradeDiffFlags, and file
// when given. The revs come first so args[2] is the first one, where the
// failure-injection tests match. Pure.
func gradeDiff(revs []string, file string) []string {
	args := append(append([]string{"diff", "-U0"}, revs...), gradeDiffFlags...)
	if file != "" {
		args = append(args, "--", literalPath(file))
	}
	return args
}

// wholeFile is what ChangedRangesNew reports when git can't measure the file: a
// span over every line, so a failed measurement grades as "edited every section"
// (HIGH against any window editing the doc), never as "edited nothing".
var wholeFile = []LineRange{{Start: 1, End: math.MaxInt32}}

// ChangedRangesNew is ChangedRanges but NEW-frame (current/`+` side). Use it to
// attribute a window's diff to its OWN current-content sections (#22 structured
// docs), where the section spans are parsed from the current file and so must
// share the current frame — base-frame ranges mis-attribute a section whenever an
// earlier edit shifts line counts (#123). NOT for cross-window line grading:
// that needs the base frame (ChangedRanges) so two windows' ranges are comparable
// (#108).
//
// It too reports only the window's OWN edits: a branch behind base is diffed from
// its merge base (#184), whose new side already IS the current file, so no
// mapping is needed. Diffed from base, the old text a behind branch still holds
// wherever base changed after it forked was attributed to the branch, so a
// section only base had touched graded "same section" HIGH against any window
// editing it (in both the #142 insert and the #184 modify shape). If that diff
// fails it falls back to the base diff (over-reports), and if git can't diff the
// file at all it reports wholeFile.
func ChangedRangesNew(dir, base, file string) []LineRange {
	return ChangedDocEdits(dir, base, file).New
}

// DocEdits is what a window changed in a structured doc, for the section
// grade (#237): New is ChangedRangesNew, its edits in its own copy's line
// numbers; Deleted is every line the same diff removed or replaced, numbered
// in Old, the copy it diffed from (the merge base's file for a branch behind
// base, else base's). A line deleted has no line in the window's copy, so New
// alone credited a deleted section to the section above it, or to nothing
// once the file was emptied or deleted: deleting another window's section
// read "disjoint" while git conflicts. Gaps are the diff's pure insertions,
// in Old's numbers too (Gap ranges: between Start and Start+1; Start 0 is the
// top), so an insertion can claim the line it lands after in Old (#237
// review: a new section's own lines have no section in Old, and deleting the
// section it was added to read "disjoint"). All: count every section,
// because the measurement failed (a diff git couldn't run, or an Old it
// couldn't read), never "no edits".
//
// Base and BaseCopy are a branch BEHIND base's edits in base's own line
// numbers and base's copy to read them in (#247; empty otherwise, and when
// base has no such file). Its copy and its merge base's still carry the
// headings it forked with, so where base renamed, added or removed a
// heading since, its edits counted under other sections than a current
// window's edits of the same lines, and read disjoint while git conflicts.
// They are ChangedRanges' claims (mapHunksToBase), with an insertion's
// shape (Gap).
type DocEdits struct {
	New, Deleted, Gaps []LineRange
	Old                string
	All                bool
	Base               []LineRange
	BaseCopy           string
}

// ChangedDocEdits is the section grade's measurement of file in the worktree
// at dir: ChangedRangesNew's one diff, both of its sides (#237), plus a
// behind branch's edits in base's frame (#247). Without a base it is one
// diff from HEAD, both sides too (#247: the uncommitted ranges' new side
// alone counted no deletion), and with no HEAD either the uncommitted
// ranges.
func ChangedDocEdits(dir, base, file string) DocEdits {
	ref, sha, hasBase := resolveBaseRef(dir, base)
	if !hasBase {
		head, err := headCommit(dir)
		if err != nil {
			return DocEdits{New: wholeFile, All: true}
		}
		if head {
			out, err := runRaw(dir, gradeDiff([]string{"HEAD"}, file)...)
			if err != nil {
				return DocEdits{New: wholeFile, All: true}
			}
			return docEditsFrom(dir, "HEAD:"+file, out, false)
		}
		if r, ok := uncommittedRangesNew(dir, file); ok {
			return DocEdits{New: r}
		}
		return DocEdits{New: wholeFile, All: true}
	}
	if mb := behindMergeBase(dir, ref, sha, file); mb != "" {
		if out, err := runRaw(dir, gradeDiff([]string{mb}, file)...); err == nil {
			return withBaseClaims(dir, ref, mb, file, out, docEditsFrom(dir, mb+":"+file, out, false))
		}
	}
	out, err := runRaw(dir, gradeDiff([]string{ref}, file)...)
	if err != nil {
		return DocEdits{New: wholeFile, All: true}
	}
	return docEditsFrom(dir, ref+":"+file, out, false)
}

// docEditsFrom reads a -U0 diff from the blob old (a "<rev>:<path>") into
// DocEdits. Old is read only when the diff deleted or inserted something
// (an old-frame claim to place): as stored (cat-file, no filters), the frame
// the diff's old side counts in. ⚠ oldMissing: the measured revision has no
// such file, so the window adds the doc whole; that is All, deliberately
// (#244 review): git conflicts one window's add with any other window's add
// of the same path (add/add) unless the copies are identical, and a new
// doc's sections have nothing in an old copy to be claimed in. The written
// measurement gets there because `cat-file blob <rev>:<path>` fails; the
// pending one names the missing side by the empty blob, which `cat-file` may
// well find, so it says so.
func docEditsFrom(dir, old, diff string, oldMissing bool) DocEdits {
	e := DocEdits{New: parseHunkRanges(diff), Deleted: parseDeletedRanges(diff), Gaps: parseInsertGaps(diff)}
	if len(e.Deleted) == 0 && len(e.Gaps) == 0 {
		return e
	}
	if oldMissing {
		e.All = true
		return e
	}
	content, err := runRaw(dir, "cat-file", "blob", old)
	if err != nil {
		e.All = true // unreadable, or (written) no such file: every section
	} else {
		e.Old = content
	}
	return e
}

// withBaseClaims adds to e a behind branch's edits in base's frame (#247):
// its own hunks (own, the -U0 diff from its merge base mb) moved into base's
// line numbers through base's hunks since mb, as ChangedRanges moves them,
// and base's copy of file. Base without the file adds nothing (there is no
// section of base's to claim), read from its tree (ls-tree, a literal path:
// cat-file can't tell a missing path from a failure). A listing, a copy or a
// diff that can't be read is All (#252 review: an unreadable copy read as "no
// such doc", the pre-#247 miss), and so is an entry that is no regular file
// (a symlink's blob is its target's name, not base's doc).
func withBaseClaims(dir, ref, mb, file, own string, e DocEdits) DocEdits {
	hunks := parseHunks(own)
	if len(hunks) == 0 || e.All {
		return e
	}
	listed, err := runRaw(dir, "ls-tree", "-z", "--full-tree", ref, "--", literalPath(file))
	if err != nil {
		e.All = true
		return e
	}
	mode, kind, oid, ok := lsTreeEntry(listed, file)
	if !ok {
		return e
	}
	if mode == "120000" || kind != "blob" {
		e.All = true
		return e
	}
	baseCopy, err := runRaw(dir, "cat-file", "blob", oid)
	if err != nil {
		e.All = true
		return e
	}
	moved, err := runRaw(dir, gradeDiff([]string{mb, ref}, file)...)
	if err != nil {
		e.All = true
		return e
	}
	e.Base, e.BaseCopy = mapHunksToBase(hunks, parseHunks(moved)), baseCopy
	return e
}

// BaseResolves reports whether origin/<base> or <base> names a commit in
// dir, the frame every window's committed changes are measured in. Without
// one, windows' uncommitted edits alone are compared (#247).
func BaseResolves(dir, base string) bool {
	_, _, ok := resolveBaseRef(dir, base)
	return ok
}

// headCommit reports whether HEAD names a commit in dir. An unborn branch
// is (false, nil); any other failure is an error (#252 review: read as
// unborn, it dropped the deletions the HEAD diff counts).
func headCommit(dir string) (bool, error) {
	s, err := RunDir(dir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err == nil {
		return s != "", nil
	}
	if unbornHEAD(dir) {
		return false, nil
	}
	return false, err
}

// unbornHEAD reports whether HEAD names a branch (symbolic-ref succeeds)
// that doesn't exist yet (rev-parse --verify --quiet HEAD exits 1). The
// HEAD^{commit} probe alone can't say: it exits 1 too for a branch holding a
// missing object, a tree or garbage, and for a bad symref (#252 review,
// measured on git 2.39). Those resolve (exit 0) or fail symbolic-ref (128).
func unbornHEAD(dir string) bool {
	_, err := RunDir(dir, "rev-parse", "--verify", "--quiet", "HEAD")
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 1 {
		return false
	}
	_, err = RunDir(dir, "symbolic-ref", "--quiet", "HEAD")
	return err == nil
}

// parseInsertGaps extracts the OLD-side gap of each pure insertion (#237
// review): a hunk with an old count of zero adds lines after old line Start
// (0: before the first). Pure.
func parseInsertGaps(diff string) []LineRange {
	var out []LineRange
	for _, h := range parseHunks(diff) {
		if h.oldCount == 0 {
			out = append(out, gapAfter(h.oldStart))
		}
	}
	return out
}

// parseDeletedRanges extracts the OLD-side lines each -U0 hunk removed or
// replaced (#237): a hunk with an old count of zero is a pure insertion and
// deletes nothing. Pure.
func parseDeletedRanges(diff string) []LineRange {
	var out []LineRange
	for _, h := range parseHunks(diff) {
		if h.oldCount > 0 {
			out = append(out, LineRange{Start: h.oldStart, End: h.oldStart + h.oldCount - 1})
		}
	}
	return out
}

// resolveBaseRef returns the ref every window's ranges are measured against —
// origin/<base>, else <base>, whichever first resolves to a commit in dir — and
// that commit's sha. ok=false when neither resolves (a base-less repo). One
// resolution for every caller keeps all windows in the same frame (#29/#108).
func resolveBaseRef(dir, base string) (ref, sha string, ok bool) {
	for _, r := range []string{"origin/" + base, base} {
		if s, err := RunDir(dir, "rev-parse", "--verify", "--quiet", r+"^{commit}"); err == nil && s != "" {
			return r, s, true
		}
	}
	return "", "", false
}

// behindMergeBase returns the merge base of ref (at sha) and the worktree's HEAD
// when the branch is BEHIND ref (the merge base is not ref itself) and file
// existed at that merge base. "" otherwise: up to date with base, no merge base
// (unrelated history, unborn HEAD), or a file new since the merge base, where
// "lines base changed under the branch" means nothing (each side added its own
// file, an add/add the plain base diff must keep seeing, #142 review).
func behindMergeBase(dir, ref, sha, file string) string {
	return behindMergeBaseFrom(dir, ref, sha, file, "HEAD")
}

// behindMergeBaseFrom is behindMergeBase for the branch at tip (a commit, or
// "HEAD" in dir), #256.
func behindMergeBaseFrom(dir, ref, sha, file, tip string) string {
	mb, err := RunDir(dir, "merge-base", ref, tip)
	if err != nil || mb == "" || mb == sha {
		return ""
	}
	if _, err := RunDir(dir, "cat-file", "-e", mb+":"+file); err != nil {
		return ""
	}
	return mb
}

// diffHunk is one `git diff -U0` hunk header: the OLD side's start + line count
// and the NEW side's. A side with count 0 holds no lines (a pure insertion on the
// old side, a pure deletion on the new), and its start is then the line BEFORE
// the gap (0 = above line 1), as git reports it.
type diffHunk struct{ oldStart, oldCount, newStart, newCount int }

// fullHunkRe captures both sides of a -U0 hunk header (#184).
var fullHunkRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// parseHunks extracts every hunk header from -U0 output, in file order. A count
// git omits is 1. Pure (#184).
func parseHunks(diff string) []diffHunk {
	count := func(s string) int {
		if s == "" {
			return 1
		}
		n, _ := strconv.Atoi(s)
		return n
	}
	var out []diffHunk
	for _, ln := range strings.Split(diff, "\n") {
		m := fullHunkRe.FindStringSubmatch(ln)
		if m == nil {
			continue
		}
		oldStart, _ := strconv.Atoi(m[1])
		newStart, _ := strconv.Atoi(m[3])
		out = append(out, diffHunk{oldStart, count(m[2]), newStart, count(m[4])})
	}
	return out
}

// sideRange is one side of a hunk as a span of lines: [start, start+count-1], or
// for a zero-count side the gap's two neighbours [start, start+1]. The NEW-frame
// convention (parseHunkRanges); a base-frame edit has a shape (editRange). Pure.
func sideRange(start, count int) LineRange {
	if count == 0 {
		return LineRange{Start: start, End: start + 1}
	}
	return LineRange{Start: start, End: start + count - 1}
}

// mapHunksToBase moves a branch's OWN hunks from MERGE-BASE line numbers (the old
// side of `git diff -U0 <merge-base> -- <file>` in its worktree) into BASE line
// numbers, given base's hunks since that merge base (old side = merge-base frame,
// new side = base frame), as edits with their shape (editRange). Pure (#184/#199).
//
// A hunk no base hunk meets keeps its shape and moves by the net size of the base
// hunks above it: a change of n lines stays one, an insertion stays an insertion
// (a Gap). A hunk that CONFLICTS with base hunks by git's 3-way rule
// (hunksConflict: they overlap, or touch with no unchanged line between) claims
// their whole replacement too: in a merge they are one conflict region, so a
// window editing base's text anywhere in it collides with this branch even on
// lines the branch never had. The chain shape: a stale branch edits line 11, base
// rewrites lines 12-13, another window edits line 13, and git merge-tree
// conflicts, so this must conflict. The claim is then one change over the
// branch's own lines base left alone and base's replacement lines (mapHunk).
func mapHunksToBase(own, base []diffHunk) []LineRange {
	out := make([]LineRange, 0, len(own))
	for _, o := range own {
		out = append(out, mapHunk(o, base)...)
	}
	return out
}

// mapHunk is mapHunksToBase for one hunk o. Its base-frame claim is exact under
// git's rule: another window's edit conflicts with it iff that edit conflicts
// with the branch's own lines, or merges with a conflicting base hunk into one
// hunk of the merge (it overlaps or touches that hunk's replacement), and that is
// the edit conflicting with the claim by LineRange.Conflicts. So:
//   - The claim spans the branch's own lines base left alone (keptEnds, moved by
//     shiftLine) and every conflicting base hunk's replacement lines: one
//     contiguous change, since those hunks meet the branch's lines.
//   - A conflicting base DELETION has no line to claim; its deletion point is a
//     gap, inside or at the edge of that span, which then adds nothing to it. Only
//     a branch change base deleted outright (no line left) claims the gap alone:
//     a window touching either neighbour of it merges with base's deletion.
//   - A branch insertion that meets a base hunk sits inside or at the edge of
//     that hunk's region, so it adds nothing to the hunk's claim. One no base
//     hunk meets moves to the same gap in base numbering.
//
// Spans that over-claim here (the gap's two neighbours instead of the gap) would
// flag a window editing the line just past them, a false HIGH (#199). Pure.
func mapHunk(o diffHunk, base []diffHunk) []LineRange {
	var claim LineRange
	have := false
	widen := func(start, end int) {
		if !have {
			claim, have = LineRange{Start: start, End: end}, true
			return
		}
		claim.Start, claim.End = min(claim.Start, start), max(claim.End, end)
	}
	var gaps []LineRange
	for _, h := range base {
		if !hunksConflict(o, h) {
			continue
		}
		if h.newCount == 0 {
			if g := gapAfter(h.newStart); !slices.Contains(gaps, g) {
				gaps = append(gaps, g)
			}
			continue
		}
		widen(h.newStart, h.newStart+h.newCount-1)
	}
	if o.oldCount == 0 {
		if !have && len(gaps) == 0 {
			return []LineRange{gapAfter(shiftLine(o.oldStart, base))}
		}
	} else if first, last, ok := keptEnds(o, base); ok {
		widen(shiftLine(first, base), shiftLine(last, base))
	}
	if have {
		return []LineRange{claim}
	}
	return gaps
}

// keptEnds returns the first and last of change o's old lines that no base hunk
// changed; ok=false when base changed (or deleted) every one of them. Pure.
func keptEnds(o diffHunk, base []diffHunk) (first, last int, ok bool) {
	first, last = o.oldStart, o.oldStart+o.oldCount-1
	for first <= last {
		h, in := changedBy(first, base)
		if !in {
			break
		}
		first = h.oldStart + h.oldCount
	}
	for last >= first {
		h, in := changedBy(last, base)
		if !in {
			break
		}
		last = h.oldStart - 1
	}
	return first, last, first <= last
}

// changedBy returns the hunk whose old side holds line, if any. Pure.
func changedBy(line int, hunks []diffHunk) (diffHunk, bool) {
	for _, h := range hunks {
		if h.oldCount > 0 && h.oldStart <= line && line < h.oldStart+h.oldCount {
			return h, true
		}
	}
	return diffHunk{}, false
}

// hunksConflict reports whether two hunks against the SAME old file are one
// conflict region in a 3-way merge. git (xdl_merge) keeps two changes apart only
// when an unchanged line separates them, so changed spans that overlap or are
// adjacent conflict, an insertion conflicts with a change that includes the line
// before or after its gap, and two insertions conflict at the same gap. (git
// also lets two IDENTICAL changes through; content isn't compared here, which
// only ever errs toward flagging.) Pure (#184).
func hunksConflict(a, b diffHunk) bool {
	switch {
	case a.oldCount == 0 && b.oldCount == 0:
		return a.oldStart == b.oldStart
	case a.oldCount == 0:
		return insertTouches(a.oldStart, b)
	case b.oldCount == 0:
		return insertTouches(b.oldStart, a)
	}
	return a.oldStart <= b.oldStart+b.oldCount && b.oldStart <= a.oldStart+a.oldCount
}

// insertTouches: an insertion after old line p sits in the gap between lines p
// and p+1, so it meets a change of old lines [start, start+count-1] that includes
// either of them. Pure.
func insertTouches(p int, h diffHunk) bool {
	return h.oldStart <= p+1 && p <= h.oldStart+h.oldCount-1
}

// shiftLine maps a merge-base line base left alone (or 0, above line 1) into base
// line numbers (#184): it moves by the net size change (newCount-oldCount) of
// every base hunk above it. A pure insertion (oldCount 0) sits AFTER old line
// oldStart, so it moves only the lines below that point. Pure.
func shiftLine(line int, hunks []diffHunk) int {
	shift := 0
	for _, h := range hunks {
		if h.oldCount == 0 {
			if line <= h.oldStart {
				break
			}
		} else if line < h.oldStart {
			break
		}
		shift += h.newCount - h.oldCount
	}
	return line + shift
}

// FileChangeSubsumed reports whether the worktree's branch contributes NOTHING
// new to base for path — its change to that file is already present on base, so
// the file is NOT contested even though the branch's commit history reads as
// unshipped (e.g. the branch's work landed via a DIFFERENT branch's squash and it
// never had its own PR, so neither PR-state nor `git cherry` can see it — #122).
//
// It 3-way merges the branch's CURRENT file (theirs — the worktree blob, so
// uncommitted edits count as live) into base (ours) using their merge-base as the
// ancestor: a CLEAN merge that reproduces base byte-for-byte means the branch adds
// nothing. Fail-safe: any unresolved ref/blob, a merge conflict, or a merge that
// changes base returns subsumed=false — an undeterminable case stays a collision
// (a missed collision is worse than a noisy one). known=false when it couldn't be
// evaluated at all.
func FileChangeSubsumed(worktree, base, path string) (subsumed, known bool) {
	if worktree == "" {
		return false, false // no worktree to evaluate — fail-safe (keep the collision)
	}
	return fileChangeSubsumed(worktree, base, "HEAD", path, func() (string, error) {
		b, err := os.ReadFile(filepath.Join(worktree, path))
		return string(b), err
	})
}

// FileChangeSubsumedAt is FileChangeSubsumed for a window read at its commit
// head (#256, #259 review): its change is head's copy of path, from this
// repository, never its directory.
func FileChangeSubsumedAt(base, head, path string) (subsumed, known bool) {
	top := topDir()
	return fileChangeSubsumed(top, base, head, path, func() (string, error) {
		return runRaw(top, "show", head+":"+path)
	})
}

// fileChangeSubsumed is FileChangeSubsumed's decision, for the branch at tip
// in dir, its copy of path from theirsFn.
func fileChangeSubsumed(dir, base, tip, path string, theirsFn func() (string, error)) (subsumed, known bool) {
	worktree := dir
	baseRef := "origin/" + base
	if _, err := RunDir(worktree, "rev-parse", "--verify", "--quiet", baseRef+"^{commit}"); err != nil {
		baseRef = base
		if _, err := RunDir(worktree, "rev-parse", "--verify", "--quiet", baseRef+"^{commit}"); err != nil {
			return false, false
		}
	}
	mb, err := RunDir(worktree, "merge-base", baseRef, tip)
	if err != nil || mb == "" {
		return false, false
	}
	// Untrimmed (runRaw): file content is newline-sensitive — trimming would break
	// both the merge and the byte comparison.
	ours, err := runRaw(worktree, "show", baseRef+":"+path)
	if err != nil {
		return false, false // base lacks the file — the branch adds a new one → contested
	}
	theirs, err := theirsFn()
	if err != nil {
		return false, false // no copy of its own (a deletion etc.) → contested
	}
	ancestor, aerr := runRaw(worktree, "show", mb+":"+path)
	if aerr != nil {
		ancestor = "" // file added since the merge-base → empty ancestor (add/add)
	}

	tmp, err := os.MkdirTemp("", "wt-subsumed-")
	if err != nil {
		return false, false
	}
	defer os.RemoveAll(tmp)
	write := func(name, content string) (string, bool) {
		p := filepath.Join(tmp, name)
		if werr := os.WriteFile(p, []byte(content), 0o600); werr != nil {
			return "", false
		}
		return p, true
	}
	oursP, ok1 := write("ours", ours)
	ancP, ok2 := write("anc", ancestor)
	theirsP, ok3 := write("theirs", string(theirs))
	if !ok1 || !ok2 || !ok3 {
		return false, false
	}
	// git merge-file -p prints the merged result; a non-zero exit (returned as
	// err) means a conflict → not subsumed. A clean merge that equals ours means
	// the branch's change is already on base.
	merged, err := runRaw(worktree, "merge-file", "-p", "-q", oursP, ancP, theirsP)
	if err != nil {
		return false, true // conflict → contested, but determinably so
	}
	return merged == ours, true
}

// uncommittedRangesNew is the base-less fallback of ChangedRanges and of
// ChangedDocEdits on an unborn HEAD (ChangedRangesNew's too, #247): the
// NEW-side hunks of the unstaged and the staged diff (index frame). With no
// base to be old-relative to, a single window still self-reports. ok=false
// when either diff fails.
func uncommittedRangesNew(dir, file string) (ranges []LineRange, ok bool) {
	ok = true
	for _, args := range [][]string{gradeDiff(nil, file), gradeDiff([]string{"--cached"}, file)} {
		out, err := runRaw(dir, args...)
		if err != nil {
			ok = false
			continue
		}
		ranges = append(ranges, parseHunkRanges(out)...)
	}
	return ranges, ok
}

// LastCommitUnix returns the committer timestamp (unix seconds) of HEAD in dir.
func LastCommitUnix(dir string) (int64, error) {
	out, err := RunDir(dir, "log", "-1", "--format=%ct")
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(out), 10, 64)
}

// LastCommitAge returns how long ago HEAD in dir was committed, relative to now.
func LastCommitAge(dir string, now time.Time) (time.Duration, error) {
	ts, err := LastCommitUnix(dir)
	if err != nil {
		return 0, err
	}
	return now.Sub(time.Unix(ts, 0)), nil
}

// IsClean reports whether the worktree at dir has NO uncommitted changes
// (staged, unstaged, or untracked-but-not-ignored). A dirty worktree means the
// window is actively editing, which keeps it out of the "stale" collision bucket
// even when its branch has no open PR. On error (dir gone, not a worktree) it
// returns false — i.e. treat an unknowable worktree as potentially active.
//
// It reads StatusEntries, so untracked files count whatever
// status.showUntrackedFiles says (#208). A plain porcelain status honours a
// `no` there: a worktree holding only untracked work read as clean, and `wt
// clean -y`, merge-pr's auto-clean and `release --clean`, which remove only a
// clean worktree, removed it, untracked files and all. An edit to a tracked file
// that git status skips (assume-unchanged, skip-worktree, core.ignoreStat)
// counts too (#210). Ignored files never counted, and still don't.
func IsClean(dir string) bool {
	entries, err := StatusEntries(dir)
	return err == nil && len(entries) == 0
}

// CommitEmpty makes an empty commit in dir with the given message, and only
// that: nothing staged goes into it (#198 review). `wt claim` makes its
// placeholder with it, also in a worktree it was handed back, and a plain
// `commit --allow-empty` committed whatever was staged there under the "WIP:
// claim" subject and pushed it; `release --clean`, which reads that subject,
// then took the branch for an abandoned placeholder and deleted it, locally and
// on origin. `--only` with no paths commits none of the index, and git refuses
// it in the middle of a merge or cherry-pick ("cannot do a partial commit"),
// where a plain commit would have concluded the merge. The error carries git's
// stderr.
func CommitEmpty(dir, msg string) error {
	_, err := runReporting(dir, "commit", "--allow-empty", "--only", "-m", msg)
	return err
}

// UndoCommit moves the worktree at dir's HEAD, and so its branch, from commit
// back to parent with `git reset --soft`: the index and the files stay as they
// are. `wt claim` uses it to take its placeholder commit back off a branch it
// did not create when the push fails (#198), instead of deleting the branch.
//
// It acts only on what a placeholder is: HEAD is still commit, parent is its
// only parent, and it changes nothing (its tree is parent's). Resetting a merge
// would drop its second parent with no MERGE_HEAD left to bring it back, and
// one that changes files is somebody's work, not the claim's (#198 review).
func UndoCommit(dir, commit, parent string) error {
	if commit == "" || parent == "" {
		return fmt.Errorf("undo needs a commit and its parent, got %q %q", commit, parent)
	}
	if cur := HeadCommit(dir); cur != commit {
		return fmt.Errorf("HEAD is at %s now, not %s", cur, commit)
	}
	if got, err := RunDir(dir, "rev-parse", "--verify", "--quiet", commit+"^1"); err != nil || got != parent {
		return fmt.Errorf("%s's parent is %q, not %s", commit, got, parent)
	}
	if _, err := RunDir(dir, "rev-parse", "--verify", "--quiet", commit+"^2"); err == nil {
		return fmt.Errorf("%s is a merge commit, not a placeholder", commit)
	}
	ct, err1 := RunDir(dir, "rev-parse", "--verify", "--quiet", commit+"^{tree}")
	pt, err2 := RunDir(dir, "rev-parse", "--verify", "--quiet", parent+"^{tree}")
	if err1 != nil || err2 != nil || ct != pt {
		return fmt.Errorf("%s changes files, so it is not an empty placeholder", commit)
	}
	_, err := RunDir(dir, "reset", "--soft", parent)
	return err
}

// PushSetUpstream pushes branch to origin and sets upstream, from dir. The error
// carries git's stderr (#198 review): a rejected push used to say only "exit
// status 1".
func PushSetUpstream(dir, branch string) error {
	_, err := runReporting(dir, "push", "-u", "origin", branch)
	return err
}

// DeleteRemoteBranch deletes branch on origin, from dir. `release --clean` uses it
// to drop the abandoned placeholder branch that claim pushed, so re-claiming the
// same issue pushes a fresh branch cleanly instead of hitting a non-fast-forward
// rejection (#159). Errors (e.g. the remote ref is already gone, or it moved
// from tip) are the caller's to treat as best-effort.
func DeleteRemoteBranch(dir, branch, tip string) error {
	// Only while origin's branch is still at tip (#230 review): a check and
	// a separate delete let a push landing in between be deleted. git applies
	// the lease to a delete too.
	if tip == "" {
		return fmt.Errorf("delete of origin/%s needs the tip it was checked at", branch)
	}
	_, err := runReporting(dir, "push", "origin", "--delete", "--force-with-lease=refs/heads/"+branch+":"+tip, branch)
	return err
}

// BranchTip returns the full sha refs/heads/<branch> points at, or "" when it does
// not resolve (no such branch, detached HEAD). Branches are shared by every
// worktree, so this reads from the current repo. Used by the #168 tip lookup.
func BranchTip(branch string) string {
	if branch == "" || branch == "HEAD" {
		return ""
	}
	out, err := Run("rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// IsAncestor reports whether commit a is reachable from ref b (`git merge-base
// --is-ancestor`). Exit 0 is true and exit 1 is false; any other outcome (a bad or
// missing ref) is an error, so a caller cannot read "could not tell" as "no".
func IsAncestor(a, b string) (bool, error) {
	if a == "" || b == "" {
		return false, fmt.Errorf("is-ancestor needs two refs, got %q and %q", a, b)
	}
	_, err := Run("merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// RemoteBranchTip returns the sha origin/branch points at (via ls-remote), or ""
// when the remote branch doesn't exist; an error means origin could not be asked.
// `release --clean` compares it to the local placeholder tip before deleting, so
// a remote that diverged with real commits is never force-deleted (#159 review).
// `wt new` and `wt claim` use it to tell a branch origin does not have (never
// pushed, or deleted there) from an origin they cannot reach (#198 review).
func RemoteBranchTip(dir, branch string) (string, error) {
	out, err := RunDir(dir, "ls-remote", "origin", "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	return pickLsRemote(out, "refs/heads/"+branch), nil
}

// pickLsRemote returns the sha of the `<sha>\t<ref>` line of ls-remote output
// whose ref is exactly ref, or "" (#198 review): ls-remote matches a pattern
// against the TAIL of a name, so the first line need not be that branch. Pure.
func pickLsRemote(out, ref string) string {
	for _, ln := range strings.Split(out, "\n") {
		if sha, name, ok := strings.Cut(strings.TrimSpace(ln), "\t"); ok && name == ref {
			return sha
		}
	}
	return ""
}

// FetchRemote fetches what remote's configured refspec covers, and never prunes
// (#177). `wt discard` fetches before it lists the commits it would drop. A
// prune deletes the remote-tracking refs of branches the remote has since
// deleted, and such a ref can be the only copy of someone's commits in this
// clone: --no-prune overrides fetch.prune / remote.<name>.prune, so discard
// never touches a ref it was not asked about. The error carries git's stderr.
func FetchRemote(remote string) error {
	_, err := runReporting("", "fetch", "--no-prune", remote)
	return err
}

// RemoteHeads returns every branch remote has right now, name → tip commit, via
// `git ls-remote --heads` (#177). An error means the remote could not be asked.
// Unlike the remote-tracking refs, the answer cannot hold a branch the remote
// has since deleted.
func RemoteHeads(remote string) (map[string]string, error) {
	out, err := runReporting("", "ls-remote", "--heads", remote)
	if err != nil {
		return nil, err
	}
	return parseRemoteHeads(out), nil
}

// parseRemoteHeads reads `ls-remote --heads` output, "<sha>\trefs/heads/<name>"
// per line, into name → sha. Anything else is skipped. Pure.
func parseRemoteHeads(out string) map[string]string {
	heads := map[string]string{}
	for _, ln := range strings.Split(out, "\n") {
		sha, ref, ok := strings.Cut(strings.TrimSpace(ln), "\t")
		if !ok || sha == "" || !strings.HasPrefix(ref, "refs/heads/") {
			continue
		}
		if name := strings.TrimPrefix(ref, "refs/heads/"); name != "" {
			heads[name] = sha
		}
	}
	return heads
}

// Commit is one commit: its full id and its subject line.
type Commit struct {
	SHA, Subject string
}

// CommitsOnlyOn lists the commits reachable from tip and from none of exclude,
// newest first: `git log <tip> --not <exclude>...` (#177). The excluded commits
// go in on stdin, so any number of them fit. One this clone does not have is
// skipped (--ignore-missing): a commit missing here is no ancestor of tip, so
// skipping it can only list more commits, never fewer.
//
// ⚠ tip must exist, and is checked first: under --ignore-missing a tip this
// clone lacks is skipped too, and the empty answer read as "no commits only
// on the branch" (measured, git 2.39), which is what lets `wt discard` drop
// them without --drop-commits.
func CommitsOnlyOn(tip string, exclude []string) ([]Commit, error) {
	if tip == "" {
		return nil, fmt.Errorf("no commit to list from")
	}
	if _, err := Run("rev-parse", "--verify", "--quiet", tip+"^{commit}"); err != nil {
		return nil, fmt.Errorf("%s is not a commit in this clone", tip)
	}
	var in strings.Builder
	for _, sha := range exclude {
		if sha = strings.TrimSpace(sha); sha != "" {
			in.WriteString("^" + sha + "\n")
		}
	}
	cmd := exec.Command("git", "log", "--no-decorate", "--format=%H%x09%s", "--ignore-missing", "--stdin", tip)
	cmd.Env = scopedEnv()
	cmd.Stdin = strings.NewReader(in.String())
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := gitStderr(stderr.String()); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}
	return parseCommitLines(string(out)), nil
}

// parseCommitLines reads "<sha>\t<subject>" lines. Pure.
func parseCommitLines(out string) []Commit {
	var commits []Commit
	for _, ln := range strings.Split(out, "\n") {
		if ln = strings.TrimRight(ln, "\r"); strings.TrimSpace(ln) == "" {
			continue
		}
		sha, subject, _ := strings.Cut(ln, "\t")
		commits = append(commits, Commit{SHA: strings.TrimSpace(sha), Subject: subject})
	}
	return commits
}

// StatusEntries returns the worktree at dir's `git status --porcelain` lines:
// one per uncommitted change, untracked-but-not-ignored files included (#177,
// #208). It is wt's one read of "what would a removal lose": IsClean and the
// dirty counts go through it. --untracked-files=normal overrides a
// status.showUntrackedFiles=no, which hides untracked files from a plain
// porcelain status, and from `git worktree remove`'s own check too: it deleted
// them with the worktree (measured, git 2.39). Ignored files are not listed.
// Submodule changes are (--ignore-submodules=none, as `git worktree remove`'s
// own check reads them), whatever submodule.<name>.ignore says.
//
// An edit git status never looks at is listed too (#210): a tracked file
// flagged assume-unchanged (core.ignoreStat=true flags every file it checks
// out) or skip-worktree whose content is not the index's (hiddenEdits). git
// status hid such an edit, and `git worktree remove` deleted it. Unreadable
// either way is an error, which IsClean reads as dirty. Read-only: it reads
// other windows' worktrees, and must not take their index.lock.
func StatusEntries(dir string) ([]string, error) {
	out, err := runRawReadOnly(dir, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, ln := range strings.Split(out, "\n") {
		if ln = strings.TrimRight(ln, "\r"); strings.TrimSpace(ln) != "" {
			lines = append(lines, ln)
		}
	}
	hidden, err := hiddenEdits(dir)
	if err != nil {
		return nil, err
	}
	return append(lines, hidden...), nil
}

// Abs resolves a possibly-relative path against the repo root.
func Abs(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	if root, err := RepoRoot(); err == nil {
		return filepath.Join(root, p)
	}
	return p
}
