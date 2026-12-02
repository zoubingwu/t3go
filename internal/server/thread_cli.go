package server

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

//go:embed thread_cli_help.json
var threadCLIHelpJSON []byte

func ThreadCLI(ctx context.Context, args []string, version string) error {
	help := cliHelpText(threadCLIHelpJSON)
	cmd, err := parseCLIGroup(args, version, "t3go thread", help, map[string]cliSubcommand{
		"send":  {argument: "thread", secondArgument: "message", flags: strings.Fields("--base-dir --output-schema --wait --json"), boolean: strings.Fields("--wait --json")},
		"start": {argument: "project", secondArgument: "message", flags: strings.Fields("--base-dir --title --generate-title --provider --model --option --worktree --branch --output-schema --wait --json"), boolean: strings.Fields("--generate-title --wait --json"), repeated: []string{"--option"}},
		"show":  {argument: "thread", flags: strings.Fields("--base-dir --messages --json"), boolean: []string{"--json"}, expected: map[string]string{"--messages": "integer"}},
		"list":  {flags: strings.Fields("--base-dir --project --json"), boolean: []string{"--json"}},
	})
	if err != nil || cmd == nil {
		return err
	}
	opts, err := authOptions(cmd, help, "")
	if err != nil {
		return err
	}
	if cmd.sub == "start" || cmd.sub == "send" {
		return threadWriteCLI(ctx, cmd, opts, help[cmd.sub])
	}
	count := 10
	if v := cmd.values["--messages"]; len(v) > 0 {
		n, reason := traceInteger(v[0])
		if reason == "" && n < 0 {
			reason = "Expected: Schema validation failed: Expected a value greater than or equal to 0"
		}
		if reason != "" {
			fmt.Print(help[cmd.sub])
			return policyUserError("Invalid value for flag --messages: " + jsJSON(v[0]) + ". " + reason)
		}
		count = n
	}
	id := strings.Trim(cmd.target, jsWhitespace)
	if cmd.sub == "show" && id == "" {
		return fmt.Errorf("'%s' is not a thread id.", cmd.target)
	}
	return withCLITools(ctx, opts, cmd.level, "t3 thread cli", func(m *threadToolClient) error {
		if cmd.sub == "show" {
			return m.showThread(ctx, id, count, opts.json)
		}
		project := "."
		if cmd.values["--project"] != nil {
			project = cmd.first("--project")
		}
		return m.listThreads(ctx, project, opts.json)
	})
}

func withCLITools(ctx context.Context, opts cliAuthOptions, level, label string, use func(*threadToolClient) error) error {
	var cfg Config
	if err := cfg.LoadManagedPolicy(); err != nil {
		return err
	}
	quiet := opts.json || slices.Contains([]string{"warn", "warning", "error", "fatal", "none"}, level)
	s, err := openCLIAuth(ctx, opts.dir, cfg, quiet)
	if err != nil {
		return err
	}
	defer s.store.close()
	state := liveRuntimeRecord(opts.dir, nil)
	if state == nil {
		return fmt.Errorf("No running T3 Code server uses %s. Start T3 Code, then retry.", filepath.Dir(opts.dir))
	}
	c, err := s.issueMcpSession(ctx, label, "full-access", false, cliClient{}, time.Now())
	if err != nil {
		return err
	}
	defer func() {
		_, _ = s.db.Exec("UPDATE auth_sessions SET revoked_at=? WHERE session_id=? AND revoked_at IS NULL", now(), c.ID)
	}()
	m := newThreadToolClient(rawString(state, "origin"), signed(s.key, c))
	defer m.close()
	if err := m.initialize(ctx); err != nil {
		return err
	}
	return use(m)
}

type cliThreadProject struct{ ID, Title, WorkspaceRoot string }

func (m *threadToolClient) projectID(ctx context.Context, identifier string) (string, error) {
	var projects []cliThreadProject
	for cursor := 0; ; {
		var page struct {
			Projects   []cliThreadProject
			NextCursor *int
		}
		if err := m.call(ctx, "t3_project_list", object{"cursor": cursor, "limit": 100}, &page); err != nil {
			return "", err
		}
		if page.Projects == nil {
			return "", unexpectedTool("t3_project_list")
		}
		projects = append(projects, page.Projects...)
		if page.NextCursor == nil {
			break
		}
		if *page.NextCursor <= cursor {
			return "", unexpectedTool("t3_project_list")
		}
		cursor = *page.NextCursor
	}
	return resolveThreadProject(ctx, identifier, projects)
}

func (m *threadToolClient) listThreads(ctx context.Context, identifier string, asJSON bool) error {
	id, err := m.projectID(ctx, identifier)
	if err != nil {
		return err
	}
	var lines []string
	for cursor := 0; ; {
		var page struct {
			Threads    []json.RawMessage
			NextCursor *int
		}
		if err := m.call(ctx, "t3_thread_list", object{"projectId": id, "includeSubagents": true, "limit": 100, "cursor": cursor}, &page); err != nil {
			return err
		}
		if page.Threads == nil {
			return unexpectedTool("t3_thread_list")
		}
		for _, raw := range page.Threads {
			var t struct{ ThreadID, Status, Title, RelationshipToParent string }
			if json.Unmarshal(raw, &t) != nil || t.ThreadID == "" || t.Status == "" {
				return unexpectedTool("t3_thread_list")
			}
			if t.RelationshipToParent == "subagent" {
				continue
			}
			if asJSON {
				line, err := legacyJSONStringify(raw)
				if err != nil {
					return err
				}
				lines = append(lines, line)
			} else {
				lines = append(lines, fmt.Sprintf("%s  %-11s  %s", t.ThreadID, t.Status, t.Title))
			}
		}
		if page.NextCursor == nil {
			break
		}
		if *page.NextCursor <= cursor {
			return unexpectedTool("t3_thread_list")
		}
		cursor = *page.NextCursor
	}
	if asJSON {
		fmt.Println("[" + strings.Join(lines, ",") + "]")
	} else if len(lines) > 0 {
		fmt.Println(strings.Join(lines, "\n"))
	}
	return nil
}

func resolveThreadProject(ctx context.Context, id string, projects []cliThreadProject) (string, error) {
	for i, p := range projects {
		if p.ID == id {
			return id, nil
		}
		projects[i].WorkspaceRoot = realOrClean(p.WorkspaceRoot)
	}
	path, err := filepath.Abs(expandHome(id))
	if err != nil {
		return "", err
	}
	target := realOrClean(path)
	deepest := func(path string) *cliThreadProject {
		var match *cliThreadProject
		for i, p := range projects {
			if inDirectory(p.WorkspaceRoot, path) && (match == nil || len(p.WorkspaceRoot) > len(match.WorkspaceRoot)) {
				match = &projects[i]
			}
		}
		return match
	}
	if p := deepest(target); p != nil {
		return p.ID, nil
	}
	dir := target
	if st, err := os.Stat(target); err == nil && st.Mode().IsRegular() {
		dir = filepath.Dir(target)
	}
	checkouts := cliGitCheckouts(ctx, dir)
	own := ""
	for _, path := range checkouts {
		if inDirectory(path, target) && len(path) > len(own) {
			own = path
		}
	}
	if own != "" {
		rel, _ := filepath.Rel(own, target)
		var matches []*cliThreadProject
		for _, path := range checkouts {
			if path == own {
				continue
			}
			if p := deepest(filepath.Join(path, rel)); p != nil && !slices.Contains(matches, p) {
				matches = append(matches, p)
			}
		}
		if len(matches) == 1 {
			return matches[0].ID, nil
		}
		if len(matches) > 1 {
			var names []string
			for _, p := range matches {
				names = append(names, p.Title+" ("+p.ID+")")
			}
			return "", fmt.Errorf("'%s' is in a git worktree shared by several projects: %s. Pass a project id instead.", id, strings.Join(names, ", "))
		}
	}
	return "", fmt.Errorf("No T3 Code project matches '%s'. Pass a project id or a path inside a project.", id)
}

func cliGitCheckouts(ctx context.Context, dir string) []string {
	read := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = serverGitEnvironment()
		b, err := cmd.Output()
		return string(b), err
	}
	out, err := read("worktree", "list", "--porcelain", "-z")
	if err != nil && !errors.Is(err, context.Canceled) {
		out, _ = read("worktree", "list", "--porcelain")
		out = strings.ReplaceAll(out, "\n", "\x00")
	}
	var paths []string
	for part := range strings.SplitSeq(out, "\x00\x00") {
		fields := strings.Split(part, "\x00")
		if path, ok := strings.CutPrefix(fields[0], "worktree "); ok && !slices.Contains(fields[1:], "bare") {
			paths = append(paths, realOrClean(path))
		}
	}
	return paths
}
