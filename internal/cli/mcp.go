package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/eharriett0/wt/internal/collide"
	"github.com/eharriett0/wt/internal/config"
	"github.com/eharriett0/wt/internal/coord"
	"github.com/eharriett0/wt/internal/gitx"
	"github.com/eharriett0/wt/internal/todos"
)

// cmdMCP runs a stdio MCP (Model Context Protocol) server exposing wt's
// READ-ONLY surface as tools — wt_status / wt_check / wt_todos / wt_where (the
// collision half) + wt_inbox / wt_holds (the coordination half) — so a chat-style
// agent (Claude Desktop, Cursor, any MCP client) can ask "who else is touching
// this file?" or "is there a hold on merge-main?" without shelling out. It speaks
// newline-delimited
// JSON-RPC 2.0 over stdin/stdout (the MCP stdio transport) and single-sources
// every answer on the SAME collide.Scan / buildCheckReport / gradeStatusOverlaps
// pipeline the CLI uses, so the data can never drift from `wt status --json` etc.
// v1 is read-only by design: no tool mutates state.
func cmdMCP(_ []string) int {
	// bufio.Reader (not Scanner) so an arbitrarily long line never silently
	// terminates the server (Scanner caps token size), and a final line without a
	// trailing newline is still processed (#115 review).
	rd := bufio.NewReader(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()

	writeResp := func(r rpcResponse) {
		b, err := json.Marshal(r)
		if err != nil {
			return
		}
		out.Write(b)
		out.WriteByte('\n')
		out.Flush()
	}

	for {
		raw, err := rd.ReadBytes('\n')
		if line := bytes.TrimSpace(raw); len(line) > 0 {
			var req rpcRequest
			switch {
			case json.Unmarshal(line, &req) != nil:
				writeResp(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"),
					Error: &rpcError{Code: -32700, Message: "parse error"}})
			case len(req.ID) == 0:
				// JSON-RPC notification (no id) — no response (e.g.
				// notifications/initialized).
			default:
				writeResp(dispatchRPC(req)) // a request (even id:null) gets a reply
			}
		}
		if err != nil {
			return 0 // EOF or a stdin read error — the peer is gone; stop.
		}
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func dispatchRPC(req rpcRequest) rpcResponse {
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		resp.Result = mcpInitialize(req.Params)
	case "tools/list":
		resp.Result = map[string]any{"tools": mcpToolDescriptors()}
	case "tools/call":
		res, rerr := mcpToolsCall(req.Params)
		if rerr != nil {
			resp.Error = rerr
		} else {
			resp.Result = res
		}
	case "ping":
		resp.Result = map[string]any{}
	default:
		resp.Error = &rpcError{Code: -32601, Message: "method not found: " + req.Method}
	}
	return resp
}

func mcpInitialize(params json.RawMessage) map[string]any {
	ver := "2025-06-18"
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(params) > 0 && json.Unmarshal(params, &p) == nil && p.ProtocolVersion != "" {
		ver = p.ProtocolVersion // echo the client's version when it names one
	}
	return map[string]any{
		"protocolVersion": ver,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": "wt", "version": version()},
		"instructions": "wt exposes multi-window git-coordination state (read-only). " +
			"Call wt_status to see every active window + graded file overlaps, " +
			"wt_check before editing paths to see if another live window is in them, " +
			"wt_todos for what each window is working on, wt_where to resolve an " +
			"issue/branch to its worktree path, wt_inbox for un-acked announcements " +
			"from other windows, and wt_holds before advising a merge/rebase (another " +
			"window may hold that operation).",
	}
}

func mcpToolDescriptors() []map[string]any {
	obj := func(props map[string]any, required ...string) map[string]any {
		s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			s["required"] = required
		}
		return s
	}
	return []map[string]any{
		{
			"name": "wt_status",
			"description": "Every active window in this repo (worktree, branch, claimed issue, files touched) " +
				"plus graded cross-window overlaps. An overlap lists only live windows (merged, closed-PR and dormant ones are left out) " +
				"and is HIGH when some pair of them would each block in wt_check (hunks git would merge as one conflict: overlapping, or touching with no unchanged line between; or the same section of a structured doc); " +
				"a window whose copy is already on base, already landed, or untracked contests nothing. " +
				"Also `session` (the session this server reads as, fixed when the client started it) and `other_sessions`: other sessions that posted coordination records from this checkout in the last 24h (sessions_unread says the log could not be read). " +
				"A window git could not read carries `unread` (the reason) and `not_compared`: \"uncommitted\", \"some_uncommitted\", or \"all\" (its commits too), " +
				"and `live`, the live sessions working there to ask; `live_unknown` means who works there could not be told, so no `live` is not \"nobody there\". Read-only.",
			"inputSchema": obj(map[string]any{
				"blocking": map[string]any{"type": "boolean", "description": "return only HIGH-risk overlaps"},
			}),
		},
		{
			"name": "wt_check",
			"description": "Before editing: is any other live window touching these paths? Returns per-path " +
				"grading (HIGH: hunks that overlap or touch, which git merges as one conflict; low: disjoint/advisory). " +
				"`unread_windows` names other windows git could not read, with `not_compared` (\"uncommitted\", \"some_uncommitted\", or \"all\": their commits too), " +
				"`live` (the live sessions working there to ask) and `live_unknown` (who works there could not be told); a clear covers only what was read. Read-only.",
			"inputSchema": obj(map[string]any{
				"paths":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "repo-relative or absolute paths to check, matched exactly; a bare name that is no path in the repo (e.g. foo.go) matches any touched file with that basename. \".\" is the whole repository; an absolute path inside another worktree of this repository is checked as the same repo path; one outside every worktree is refused"},
				"include_stale":   map[string]any{"type": "boolean", "description": "include merged/dormant windows"},
				"include_missing": map[string]any{"type": "boolean", "description": "check a path that doesn't exist yet (one you're about to create); otherwise a nonexistent path is refused, not reported clear"},
			}, "paths"),
		},
		{
			"name":        "wt_todos",
			"description": "What every window is working on — each window's recorded TODO list (active item + pending). Read-only.",
			"inputSchema": obj(map[string]any{}),
		},
		{
			"name":        "wt_where",
			"description": "Resolve an issue number or branch name to that window's worktree path. Read-only.",
			"inputSchema": obj(map[string]any{
				"target": map[string]any{"type": "string", "description": "issue number (e.g. 42 or #42) or branch name"},
			}, "target"),
		},
		{
			"name": "wt_inbox",
			"description": "Un-acked coordination announcements from OTHER windows (a window signalling a " +
				"disruptive change — an incident, a roll, a deploy), plus records from THIS same checkout that are " +
				"not yours (same_checkout: true): attribution \"another_session\" is another agent session working " +
				"here; \"unattributable\" carries no session at all (written by a wt without session support), so " +
				"wt can't tell whose it is — treat it as possibly someone else's. Each carries an id to `wt ack`. " +
				"Read-only, local.",
			"inputSchema": obj(map[string]any{}),
		},
		{
			"name": "wt_holds",
			"description": "Active HOLDS from other windows, from another session in this same checkout, or from " +
				"a writer wt can't attribute (same_checkout / attribution as in wt_inbox) — an operation (e.g. " +
				"merge-main, rebase) someone asked you to avoid until they post all-clear. Check before advising a " +
				"merge/rebase. Read-only, local.",
			"inputSchema": obj(map[string]any{}),
		},
	}
}

func mcpToolsCall(params json.RawMessage) (any, *rpcError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &rpcError{Code: -32602, Message: "invalid params"}
	}
	text, isErr := runMCPTool(p.Name, p.Arguments)
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
		"isError": isErr,
	}, nil
}

// runMCPTool executes one read-only tool and returns (text, isError). Tool-level
// failures (not in a repo, bad args, scan error) come back as isError results —
// NOT JSON-RPC protocol errors — so the client surfaces them to the model.
func runMCPTool(name string, args json.RawMessage) (string, bool) {
	c, err := config.Load()
	if err != nil {
		return "not in a git repo (or wt config unavailable): " + err.Error(), true
	}
	switch name {
	case "wt_status":
		var a struct {
			Blocking bool `json:"blocking"`
		}
		_ = json.Unmarshal(args, &a)
		return mcpStatus(c, a.Blocking)
	case "wt_check":
		var a struct {
			Paths          []string `json:"paths"`
			IncludeStale   bool     `json:"include_stale"`
			IncludeMissing bool     `json:"include_missing"`
		}
		if err := json.Unmarshal(args, &a); err != nil || len(a.Paths) == 0 {
			return "wt_check requires a non-empty `paths` array", true
		}
		return mcpCheck(c, a.Paths, a.IncludeStale, a.IncludeMissing)
	case "wt_todos":
		return mcpTodos(c)
	case "wt_where":
		var a struct {
			Target string `json:"target"`
		}
		if err := json.Unmarshal(args, &a); err != nil || strings.TrimSpace(a.Target) == "" {
			return "wt_where requires a `target` (issue number or branch)", true
		}
		return mcpWhere(c, a.Target)
	case "wt_inbox":
		return mcpInbox(c)
	case "wt_holds":
		return mcpHolds(c)
	default:
		return "unknown tool: " + name, true
	}
}

func jsonText(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(b)
}

func mcpStatus(c *config.Config, blocking bool) (string, bool) {
	ws, err := collide.Scan(c)
	if err != nil {
		return "scan failed: " + err.Error(), true
	}
	ov := collide.Overlaps(ws)
	live := collide.ClassifyWindows(ws, c.Base, collide.OverlapWindowSet(ov), c.MaxAge)
	active, benign := collide.PartitionOverlaps(ov, live)
	graded := gradeStatusOverlaps(c, ws, active)
	p := buildStatusPayload(ws, graded, len(benign))
	nameUnreadLive(&p, ws, worktreeSessions(c, ws)) // #258
	p.Session, p.OtherSessions, p.SessionsUnread = statusSessions(c, time.Now())
	if blocking {
		kept := p.Overlaps[:0]
		for _, o := range p.Overlaps {
			if o.Category == CatBlocking {
				kept = append(kept, o)
			}
		}
		p.Overlaps = kept
	}
	return jsonText(p), false
}

func mcpCheck(c *config.Config, paths []string, includeStale, allowMissing bool) (string, bool) {
	ws, err := collide.Scan(c)
	if err != nil {
		return "scan failed: " + err.Error(), true
	}
	// #181: same exact-vs-fuzzy resolution as `wt check`, so an existing path
	// (e.g. the root README.md) matches exactly and only a name that is no path in
	// the repo is a fuzzy basename search. Unlike `wt check`, a relative path is
	// read from the repo ROOT, as the schema promises, not from wherever the
	// client started the server.
	root, _ := gitx.RepoRoot()
	args := resolveCheckArgs(paths, root, rootArgBase(root), ws)
	// #201: an absolute path (the schema invites them) that no worktree of this
	// repository holds has nothing to check; "clear" would be a claim about
	// nothing. A path in ANOTHER worktree is that repo path, and is checked.
	if out := outsideCheckPaths(args); len(out) > 0 {
		return "not in any worktree of this repository: " + strings.Join(out, ", ") +
			" (refusing to report 'clear' for a path wt cannot check; pass a repo-relative path, " +
			"or an absolute one inside a worktree of this repository).", true
	}
	// #93: refuse to report "clear" for a path that doesn't exist, isn't tracked,
	// and no window touches — a typo must NOT read as a false all-clear (the exact
	// failure this tool exists to prevent). Mirrors `wt check`'s guard so the MCP
	// answer can't diverge from `wt check --json`.
	if !allowMissing {
		if unk := unknownCheckPaths(args, ws); len(unk) > 0 {
			unread := collide.UnreadWindows(ws, root)
			msg := "no such path(s) — refusing to report 'clear' for path(s) that don't exist, " +
				"aren't tracked, and " + noWindowTouching(len(unread)) + " is touching: " + strings.Join(unk, ", ") +
				" (typo? or a path you're about to CREATE — re-call with include_missing:true)."
			if len(unread) > 0 { // #253 review: an unread window may be the one creating it
				msg += " " + collide.UnreadNoteWith(unread, worktreeSessionNotes(c, ws)) // #258
			}
			return msg, true
		}
	}
	entries := buildCheckReport(c, ws, root, checkQueries(args))
	p := buildCheckPayload(entries, includeStale)
	p.BaseUnresolved = !gitx.BaseResolves(root, c.Base) // #247
	// #253: unread windows named, each with its live sessions (#258).
	p.UnreadWindows = unreadWindowsPayload(collide.UnreadWindows(ws, root), worktreeSessions(c, ws))
	return jsonText(p), false
}

func mcpWhere(c *config.Config, target string) (string, bool) {
	target = strings.TrimSpace(target)
	norm := strings.TrimPrefix(target, "#")
	ws, err := collide.Scan(c)
	if err != nil {
		return "scan failed: " + err.Error(), true
	}
	for _, w := range ws {
		if (w.Issue != "" && w.Issue == norm) || w.Branch == target || w.Branch == norm {
			return jsonText(map[string]any{"target": target, "worktree": w.Worktree,
				"branch": w.Branch, "issue": w.Issue}), false
		}
	}
	return "no worktree found for " + target + " — call wt_status to see active windows", true
}

// mcpTodoWindow is one window's TODO summary in the wt_todos result.
type mcpTodoWindow struct {
	Label      string   `json:"label"`
	Branch     string   `json:"branch"`
	Title      string   `json:"title,omitempty"`
	Active     string   `json:"active,omitempty"`
	Pending    []string `json:"pending,omitempty"`
	Done       int      `json:"done"`
	InProgress int      `json:"in_progress"`
	PendingN   int      `json:"pending_count"`
	Updated    string   `json:"updated,omitempty"`
	HasTodos   bool     `json:"has_todos"`
}

// mcpCoordRecord is one coordination-log record in the wt_inbox / wt_holds result.
type mcpCoordRecord struct {
	ID      string   `json:"id"`
	Window  string   `json:"window"`
	Session string   `json:"session,omitempty"` // #163: the posting session
	Message string   `json:"message,omitempty"`
	Hold    []string `json:"hold,omitempty"`
	Issue   int      `json:"issue,omitempty"`
	TS      string   `json:"ts,omitempty"`
	// SameCheckout marks a record from this very checkout that isn't yours —
	// another session's (#163) or unattributable (#211): its window equals
	// "self", so a client can't tell it apart otherwise. Since #211 it no longer
	// means "another session" alone: read Attribution.
	SameCheckout bool `json:"same_checkout,omitempty"`
	// Attribution says whose a same-checkout record is: "another_session", or
	// "unattributable" when it carries no session at all and wt can't tell (#211).
	Attribution string `json:"attribution,omitempty"`
}

func toMCPCoord(r coord.Record, self coord.Self) mcpCoordRecord {
	tag := attributionTag(r, self)
	return mcpCoordRecord{ID: r.ID, Window: r.Window, Session: r.Session, Message: r.Message, Hold: r.Hold,
		Issue: r.Issue, TS: r.TS, SameCheckout: tag != "", Attribution: tag}
}

// mcpInbox returns un-acked announcements from other windows/sessions
// (coord.Inbox). Local-only — it never folds in the GitHub-issue mirror, so the
// tool does no network I/O. A missing coordination log is an empty inbox, not an
// error. "self" stays the window id (its pre-#163 shape); "session" is added.
func mcpInbox(c *config.Config) (string, bool) {
	logPath, self := coordCtx(c)
	recs, err := coord.Load(logPath)
	if err != nil {
		return "could not read coordination log: " + err.Error(), true
	}
	box := coord.Inbox(recs, self, time.Now())
	out := make([]mcpCoordRecord, 0, len(box))
	for _, r := range box {
		out = append(out, toMCPCoord(r, self))
	}
	res := map[string]any{"self": self.Window, "session": self.Session, "inbox": out}
	if len(box) == 0 {
		if msg, hedged := inboxClearMessage(recs, self, time.Now()); hedged {
			res["note"] = msg // #163: never a silent "clear" the session can't vouch for
		}
	}
	return jsonText(res), false
}

// mcpHolds returns the active holds from other windows/sessions
// (coord.PendingHolds) — the subset of the inbox carrying a hold on some
// operation. Local-only.
func mcpHolds(c *config.Config) (string, bool) {
	logPath, self := coordCtx(c)
	recs, err := coord.Load(logPath)
	if err != nil {
		return "could not read coordination log: " + err.Error(), true
	}
	holds := coord.PendingHolds(recs, self, time.Now())
	out := make([]mcpCoordRecord, 0, len(holds))
	for _, r := range holds {
		out = append(out, toMCPCoord(r, self))
	}
	return jsonText(map[string]any{"self": self.Window, "session": self.Session, "holds": out}), false
}

func mcpTodos(c *config.Config) (string, bool) {
	ws, err := collide.Scan(c)
	if err != nil {
		return "scan failed: " + err.Error(), true
	}
	out := make([]mcpTodoWindow, 0, len(ws))
	for _, w := range ws {
		tw := mcpTodoWindow{Label: w.Label(), Branch: w.Branch, Title: w.Title}
		rec, _ := todos.ForWorktree(w.Worktree)
		if w.NotOurs() { // #257: another checkout's list
			rec = nil
		}
		if rec != nil && len(rec.Todos) > 0 {
			tw.HasTodos = true
			tw.Updated = rec.Updated
			pending, inProgress, done := rec.Counts()
			tw.PendingN, tw.InProgress, tw.Done = pending, inProgress, done
			if a, ok := rec.Active(); ok {
				tw.Active = a.ActiveForm
			}
			for _, t := range rec.Todos {
				if t.Status == "pending" {
					tw.Pending = append(tw.Pending, t.Content)
				}
			}
		}
		out = append(out, tw)
	}
	return jsonText(map[string]any{"windows": out}), false
}
