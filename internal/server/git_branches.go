package server

import (
	"context"
	"fmt"
	"hash/maphash"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const refWhitespace = " \t\n\r\v\f"

type gitInput struct {
	setup                                  *worktreeSetup
	cwd, name, query, kind                 string
	newRef, baseRef, path                  string
	force                                  bool
	cursor, limit                          int
	refresh, matching, checkout, localOnly bool
}

func parseGitInput(tag string, p object) (r gitInput, err error) {
	if r.cwd, err = inputString(p, "cwd", true, true, 0); err != nil {
		return
	}
	flag := func(key string) (bool, error) {
		if p[key] == nil {
			return false, nil
		}
		b, ok := p[key].(bool)
		if !ok {
			return false, fmt.Errorf("Expected boolean | null\n  at [%q]", key)
		}
		return b, nil
	}
	switch tag {
	case "subscribeVcsStatus":
		if p["includeRemote"] != nil {
			var remote bool
			remote, err = flag("includeRemote")
			r.localOnly = !remote
		}
		return
	case "vcs.refreshStatus":
		r.localOnly, err = flag("localOnly")
		return
	case "vcs.pull", "vcs.refreshBranch", "subscribeVcsBranch":
		return
	case "vcs.removeWorktree":
		if r.path, err = inputString(p, "path", true, true, 0); err == nil {
			r.force, err = flag("force")
		}
	case "vcs.createWorktree":
		for _, field := range []struct {
			key  string
			dest *string
		}{{"refName", &r.name}, {"newRefName", &r.newRef}, {"baseRefName", &r.baseRef}} {
			if field.key != "refName" && p[field.key] == nil {
				continue
			}
			if _, ok := p[field.key].(string); !ok && p[field.key] != nil && field.key != "refName" {
				return r, fmt.Errorf("Expected string | null\n  at [%q]", field.key)
			}
			v, e := inputString(p, field.key, false, false, 0)
			if e != nil {
				return r, e
			}
			*field.dest = strings.Trim(v, refWhitespace)
			if *field.dest == "" {
				return r, fmt.Errorf("Expected a non-blank string\n  at [%q]", field.key)
			}
		}
		if _, ok := p["path"]; !ok {
			return r, fmt.Errorf("Missing key\n  at [\"path\"]")
		}
		if p["path"] != nil {
			return r, fmt.Errorf("Expected null\n  at [\"path\"]")
		}
	case "vcs.listRefs":
		if r.query, err = optionalString(p, "query", true, 256); err != nil {
			return
		}
		if r.cursor, err = terminalNumber(p, "cursor", false, 0, 0); err != nil {
			return
		}
		if r.matching, err = flag("includeMatchingRemoteRefs"); err != nil {
			return
		}
		if p["refKind"] != nil {
			var isString bool
			r.kind, isString = p["refKind"].(string)
			if !slices.Contains([]string{"all", "local", "remote"}, r.kind) {
				suffix := " | null"
				if isString {
					suffix = ""
				}
				err = fmt.Errorf("Expected \"all\" | \"local\" | \"remote\"%s\n  at [\"refKind\"]", suffix)
				return
			}
		}
		if r.refresh, err = flag("refresh"); err != nil {
			return
		}
		r.limit = 100
		if p["limit"] != nil {
			r.limit, err = terminalNumber(p, "limit", false, 1, 200)
		}
	case "vcs.init":
		if p["kind"] != nil {
			r.kind, _ = p["kind"].(string)
			if !slices.Contains([]string{"git", "jj", "unknown"}, r.kind) {
				err = fmt.Errorf("Expected \"git\" | \"jj\" | \"unknown\"\n  at [\"kind\"]")
			}
		}
	default:
		r.name, err = inputString(p, "refName", false, false, 0)
		if err != nil {
			return
		}
		r.name = strings.Trim(r.name, refWhitespace)
		if r.name == "" {
			err = fmt.Errorf("Expected a non-blank string\n  at [\"refName\"]")
			return
		}
		if tag == "vcs.createRef" {
			r.checkout, err = flag("switchRef")
		} else {
			r.checkout = true
		}
	}
	return
}

type gitOutput struct {
	signal         string
	stdout, stderr string
	code           int
	clipped        bool
	outputClipped  bool
	outputBytes    int
	timedOut       bool
}

func gitRun(ctx context.Context, cwd string, timeout time.Duration, args ...string) gitOutput {
	return gitExec(ctx, cwd, timeout, gitOptions{limit: 16 << 20}, args...)
}

type gitOptions struct {
	unsetEnv               []string
	stdoutLine, stderrLine func(string)
	limit                  int
	stdin                  string
	env                    []string
	config                 [][2]string
	worktreeProcess        bool
}

var vcsProcesses = make(chan struct{}, 8)
var nonGitProcesses = make(chan struct{}, 4)

func gitExec(ctx context.Context, cwd string, timeout time.Duration, options gitOptions, args ...string) gitOutput {
	return gitProcess(ctx, "", timeout, options, append([]string{"-C", cwd}, args...)...)
}

func gitProcess(ctx context.Context, dir string, timeout time.Duration, options gitOptions, args ...string) gitOutput {
	if dir != "" || (timeout > 0 && timeout <= 30*time.Second) {
		select {
		case vcsProcesses <- struct{}{}:
			defer func() { <-vcsProcesses }()
		case <-ctx.Done():
			return gitOutput{code: -1}
		}
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if options.worktreeProcess {
		isolateWorktreeProcess(cmd)
	}
	cmd.Env = serverGitEnvironment(options.config...)
	if len(options.unsetEnv) > 0 {
		cmd.Env = slices.DeleteFunc(cmd.Env, func(e string) bool { key, _, _ := strings.Cut(e, "="); return slices.Contains(options.unsetEnv, key) })
	}
	cmd.Env = append(cmd.Env, options.env...)
	if options.stdin != "" {
		cmd.Stdin = strings.NewReader(options.stdin)
	}
	out, diag := cappedOutput{limit: options.limit}, cappedOutput{limit: 1 << 20}
	cmd.Stdout, cmd.Stderr = &out, &diag
	if options.stdoutLine != nil {
		lines := gitLineWriter{emit: options.stdoutLine}
		cmd.Stdout = io.MultiWriter(&out, &lines)
		defer lines.flush(lines.emit)
	}
	if options.stderrLine != nil {
		lines := gitLineWriter{emit: options.stderrLine}
		cmd.Stderr = io.MultiWriter(&diag, &lines)
		defer lines.flush(lines.emit)
	}
	code := 0
	var signal string
	if err := cmd.Run(); err != nil {
		code = -1
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
			if code < 0 {
				signal = processSignal(cmd.ProcessState)
			}
		}
	}
	return gitOutput{signal: signal, stdout: out.b.String(), stderr: diag.b.String(), code: code, clipped: diag.truncated, outputClipped: out.truncated, outputBytes: out.total, timedOut: ctx.Err() == context.DeadlineExceeded}
}

func gitRead(ctx context.Context, cwd string, args ...string) string {
	o := gitRun(ctx, cwd, 5*time.Second, args...)
	if o.code != 0 {
		return ""
	}
	return strings.TrimSuffix(o.stdout, "\n")
}

var sshDenial = regexp.MustCompile(`(?i)permission denied \((?:publickey|password|keyboard-interactive)|permission denied, please try again`)
var gitRemoteUnavailable = regexp.MustCompile(`(?i)could not read from remote repository|does not appear to be a git repository|repository .+ not found`)

// Remote hooks can print arbitrary text. Only Git and SSH diagnostics classify transport failures.
func gitTransportFailure(stderr string) string {
	var reason string
	for raw := range strings.SplitSeq(stderr, "\n") {
		line := strings.ToLower(raw)
		if strings.HasPrefix(line, "remote:") {
			continue
		}
		if sshDenial.MatchString(line) {
			return "authentication_failed"
		}
		if strings.Contains(line, "host key verification failed") {
			reason = "host_key_unverified"
			continue
		}
		if !strings.HasPrefix(line, "fatal:") && !strings.HasPrefix(line, "error:") {
			continue
		}
		if strings.Contains(line, "authentication failed") || strings.Contains(line, "could not read username") || strings.Contains(line, "could not read password") {
			return "authentication_failed"
		}
		if reason == "" && gitRemoteUnavailable.MatchString(line) {
			reason = "remote_unreachable"
		}
	}
	return reason
}

func (o gitOutput) failure(op, cwd, detail string, argc int) *rpcFailure {
	v := object{"_tag": "GitCommandError", "operation": op, "command": "git", "cwd": cwd, "detail": detail, "argumentCount": argc, "stdoutLength": jsLength(o.stdout), "stderrLength": jsLength(o.stderr)}
	if o.code >= 0 {
		v["exitCode"] = o.code
	}
	for line := range strings.SplitSeq(o.stderr, "\n") {
		if !strings.HasPrefix(line, "fatal:") && !strings.HasPrefix(line, "error:") {
			continue
		}
		switch {
		case strings.Contains(line, "is already used by worktree at"), strings.Contains(line, "is already checked out at"):
			v["reason"] = "branch_checked_out_in_worktree"
		case strings.Contains(line, "a branch named ") && strings.Contains(line, " already exists"):
			v["reason"] = "branch_already_exists"
		case strings.Contains(line, "exists; cannot create 'refs/"):
			v["reason"] = "ref_name_conflict"
		case strings.Contains(line, "could not lock config file") && strings.Contains(line, "File exists"):
			v["reason"] = "config_locked"
		case strings.HasPrefix(line, "fatal: invalid reference: "), strings.HasPrefix(line, "fatal: not a valid object name"), strings.HasPrefix(line, "fatal: bad revision "):
			v["reason"] = "ref_not_found"
		case strings.HasPrefix(line, "error: Your local changes to the following files would be overwritten by checkout:"):
			v["detail"] = "Your local changes would be overwritten by switching branches. Commit, stash, or discard them, then switch again."
		}
	}
	if v["reason"] == nil {
		if reason := gitTransportFailure(o.stderr); reason != "" {
			v["reason"] = reason
		}
	}
	return &rpcFailure{v}
}

type gitBranchSlot struct {
	sync.Mutex
	key         string
	snapshot    *gitRefSnapshot
	invalidated atomic.Bool
	fetched     atomic.Bool
}
type gitBranches struct {
	slots   [64]gitBranchSlot
	mu      sync.Mutex
	watches map[string]*branchWatch
}

var gitSlotSeed = maphash.MakeSeed()

func (b *gitBranches) slot(common string) *gitBranchSlot {
	return &b.slots[maphash.String(gitSlotSeed, common)%uint64(len(b.slots))]
}

func (s *Server) gitBranchCall(ctx context.Context, tag string, r gitInput) (any, error) {
	if tag == "vcs.refreshBranch" {
		s.refreshBranch(r.cwd)
		return nil, nil
	}
	if tag == "vcs.init" {
		switch r.kind {
		case "unknown":
			return nil, &rpcFailure{object{"_tag": "VcsUnsupportedOperationError", "operation": "VcsProvisioningService.resolveRequestedKind", "kind": r.kind, "detail": "A concrete VCS driver kind is required for repository provisioning."}}
		case "jj":
			return nil, &rpcFailure{object{"_tag": "VcsUnsupportedOperationError", "operation": "VcsDriverRegistry.get", "kind": r.kind, "detail": "No jj VCS driver is registered."}}
		}
		o := gitRun(ctx, r.cwd, 10*time.Second, "init")
		if o.code != 0 {
			return nil, &rpcFailure{object{"_tag": "VcsProcessExitError", "operation": "GitVcsDriver.initRepository", "command": "git", "cwd": r.cwd, "argumentCount": 3, "exitCode": o.code, "detail": "Process exited with a non-zero status.", "failureKind": "command-failed", "stderrLength": jsLength(o.stderr), "stderrTruncated": o.clipped}}
		}
		s.refreshBranch(r.cwd)
		s.changedStatus(r.cwd)
		return nil, nil
	}
	op := "GitWorkflowService." + strings.TrimPrefix(tag, "vcs.")
	common := gitRead(ctx, r.cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	root := gitRead(ctx, r.cwd, "rev-parse", "--show-toplevel")
	if common == "" || root == "" {
		if tag == "vcs.listRefs" {
			return object{"isRepo": false, "refs": []object{}, "hasPrimaryRemote": false, "nextCursor": nil, "totalCount": 0}, nil
		}
		return nil, gitRouteFailure(op, r.cwd)
	}
	if r.checkout {
		release, err := s.worktreeLeases.acquire(ctx, reservationPath(root))
		if err != nil {
			return nil, err
		}
		defer release()
	}
	common = filepath.Clean(common)
	slot := s.branches.slot(common)
	slot.Lock()
	defer slot.Unlock()
	if slot.invalidated.Swap(false) || slot.key != common {
		slot.key = common
		slot.snapshot = nil
	}
	if tag == "vcs.listRefs" {
		return slot.list(ctx, r, root)
	}
	if r.checkout {
		if err := s.checkIdleCheckout(ctx, op, r.cwd, root); err != nil {
			return nil, err
		}
	}
	defer func() { slot.snapshot = nil }()
	if tag == "vcs.createRef" {
		o := gitRun(ctx, r.cwd, 10*time.Second, "branch", "--", r.name)
		if o.code != 0 {
			return nil, o.failure("GitVcsDriver.createRef", r.cwd, "git branch create failed", 3)
		}
		if !r.checkout {
			s.changedStatus(r.cwd)
			return object{"refName": r.name}, nil
		}
	}
	result, err := gitCheckout(ctx, r)
	if err == nil {
		s.changedStatus(r.cwd)
		s.refreshBranch(r.cwd)
	}
	return result, err
}

func (s *Server) checkIdleCheckout(ctx context.Context, op, cwd, root string) error {
	rows, e := s.db.QueryContext(ctx, `SELECT t.title,json_extract(t.payload_json,'$.worktreePath'),coalesce(p.workspace_root,'')
	FROM orchestration_v2_projection_threads t LEFT JOIN projection_projects p ON t.project_id=p.project_id AND p.deleted_at IS NULL
	WHERE t.deleted_at IS NULL AND EXISTS(SELECT 1 FROM orchestration_v2_projection_runs r WHERE r.thread_id=t.thread_id AND r.status IN ('preparing','starting','running','waiting')) ORDER BY t.updated_at,t.thread_id`)
	if e != nil {
		return e
	}
	defer rows.Close()
	var titles []string
	for rows.Next() {
		var title, project string
		var worktree *string
		if e := rows.Scan(&title, &worktree, &project); e != nil {
			return e
		}
		occupied := false
		if worktree != nil {
			occupied = *worktree == cwd || *worktree == root
		} else {
			occupied = project == cwd || (root != "" && (project == root || (strings.HasPrefix(project, root+string(filepath.Separator)) && gitRead(ctx, project, "rev-parse", "--show-toplevel") == root)))
		}
		if occupied {
			titles = append(titles, "'"+title+"'")
		}
	}
	if e = rows.Err(); e != nil {
		return e
	}
	if len(titles) == 0 {
		return nil
	}
	names := strings.Join(titles, " and ")
	verb, pronoun := "are", "them"
	if len(titles) == 1 {
		verb, pronoun = "is", "it"
	} else if len(titles) > 2 {
		names = fmt.Sprintf("%s, %s and %d more", titles[0], titles[1], len(titles)-2)
	}
	return &rpcFailure{object{"_tag": "GitCommandError", "operation": op, "command": "git checkout", "cwd": cwd, "detail": names + " " + verb + " still working in this checkout. Wait for " + pronoun + " to finish, or use a worktree for a separate branch."}}
}

func remoteOf(name string, remotes []string) string {
	longest := ""
	for _, r := range remotes {
		if r != "" && len(r) > len(longest) && strings.HasPrefix(name, r+"/") {
			longest = r
		}
	}
	return longest
}

func gitCheckoutArgs(ctx context.Context, r gitInput) ([]string, error) {
	exists := func(ref string) bool {
		return gitRun(ctx, r.cwd, 5*time.Second, "show-ref", "--verify", "--quiet", ref).code == 0
	}
	remoteRef := "refs/remotes/" + r.name
	if exists("refs/heads/"+r.name) || !exists(remoteRef) {
		return []string{"checkout", r.name}, nil
	}
	for line := range strings.SplitSeq(gitRead(ctx, r.cwd, "for-each-ref", "--format=%(refname:lstrip=2)%09%(upstream)", "refs/heads"), "\n") {
		name, upstream, _ := strings.Cut(line, "\t")
		if upstream == remoteRef {
			return []string{"checkout", name}, nil
		}
	}
	remote := remoteOf(r.name, strings.Split(gitRead(ctx, r.cwd, "remote"), "\n"))
	_, candidate, _ := strings.Cut(r.name, "/")
	if remote != "" {
		candidate = strings.TrimPrefix(r.name, remote+"/")
	}
	switch {
	case candidate == "":
		return []string{"checkout", "--track", r.name}, nil
	case exists("refs/heads/" + candidate):
		return []string{"checkout", "--track", "-b", candidate, remoteRef}, nil
	case strings.HasPrefix(candidate, "-") && candidate != "-":
		return nil, gitOptionRef(r.cwd)
	}
	if err := createTrackingBranch(ctx, r.cwd, candidate, remoteRef); err != nil {
		return nil, err
	}
	return []string{"checkout", candidate}, nil
}

func createTrackingBranch(ctx context.Context, cwd, name, upstream string) error {
	create := []string{"branch", "--no-track", "--", name, upstream}
	if o := gitRun(ctx, cwd, 10*time.Second, create...); o.code != 0 {
		return o.failure("GitVcsDriver.switchRef.createTrackingBranch", cwd, "git branch create failed", len(create))
	}
	set := []string{"branch", "--set-upstream-to=" + upstream, "--", name}
	for attempt := 0; ; attempt++ {
		o := gitRun(ctx, cwd, 10*time.Second, set...)
		if o.code == 0 {
			return nil
		}
		e := o.failure("GitVcsDriver.switchRef.trackRemote", cwd, "Git command exited with a non-zero status.", len(set))
		if e.value["reason"] != "config_locked" || attempt == 10 || ctx.Err() != nil {
			gitRun(ctx, cwd, 5*time.Second, "update-ref", "-d", "refs/heads/"+name, upstream)
			return e
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func gitCheckout(ctx context.Context, r gitInput) (object, error) {
	args, err := gitCheckoutArgs(ctx, r)
	if err != nil {
		return nil, err
	}
	last := args[len(args)-1]
	if strings.HasPrefix(last, "-") && last != "-" {
		return nil, gitOptionRef(r.cwd)
	}
	args = append(args, "--")
	o := gitRun(ctx, r.cwd, 0, args...)
	if o.code != 0 {
		return nil, o.failure("GitVcsDriver.switchRef.checkout", r.cwd, "git checkout failed", len(args))
	}
	name := gitRead(ctx, r.cwd, "branch", "--show-current")
	if name == "" {
		return object{"refName": nil}, nil
	}
	return object{"refName": name}, nil
}
func gitOptionRef(cwd string) error {
	return &rpcFailure{object{"_tag": "GitCommandError", "operation": "GitVcsDriver.switchRef", "command": "git", "cwd": cwd, "detail": "Ref names cannot start with '-'."}}
}

func gitRouteFailure(op, cwd string) error {
	return &rpcFailure{object{"_tag": "GitCommandError", "operation": op, "command": "vcs-route", "cwd": cwd, "detail": "Failed to resolve the VCS driver for this Git command.", "cause": namedCause("VcsUnsupportedOperationError", "VCS operation is unsupported for unknown in VcsDriverRegistry.resolve: No supported VCS repository was detected at "+cwd+".", nil)}}
}
