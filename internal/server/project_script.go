package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

func effectiveProjectScripts(settings, project object) []any {
	id := rawString(project, "id")
	if a, ok := asObject(asObject(settings[projectOverrides])[id])["defaultProjectScripts"].([]any); ok {
		return a
	}
	defaults := arrayField(settings, "defaultProjectScripts")
	if settings["projectSettingsFolded"] == true {
		return defaults
	}
	if a, ok := asObject(settings["projectScriptOverrides"])[id]; ok {
		if a == nil {
			return defaults
		}
		if scripts, ok := a.([]any); ok {
			return scripts
		}
	}
	if scripts := arrayField(project, "scripts"); len(scripts) > 0 {
		return scripts
	}
	return defaults
}

func (s *Server) startSettlementScript(id string) error {
	s.settleScriptMu.Lock()
	defer s.settleScriptMu.Unlock()
	var raw string
	err := s.db.QueryRow("SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=? AND deleted_at IS NULL", id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	t, _ := legacyDecode("OrchestrationV2AppThreadJson", raw).(object)
	path := rawString(t, "worktreePath")
	at := rawString(t, "settledAt")
	if path == "" || t["settledOverride"] != "settled" || at == "" || s.settleScriptAt[id] == at {
		return nil
	}
	if origin := asObject(t["linkOrigin"]); origin != nil && origin["access"] != "full-access" {
		return nil
	}
	if _, err = os.Stat(path); err != nil {
		return err
	}
	if line := asObject(t["lineage"]); line["relationshipToParent"] == "subagent" && line["parentThreadId"] != nil {
		var parent sql.NullString
		err = s.db.QueryRow("SELECT json_extract(payload_json,'$.worktreePath') FROM orchestration_v2_projection_threads WHERE thread_id=?", line["parentThreadId"]).Scan(&parent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if parent.Valid && parent.String == path {
			return nil
		}
	}
	projects, err := objects(s.db, "SELECT "+projectFields+" FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", t["projectId"])
	if err != nil {
		return err
	}
	if len(projects) == 0 {
		return nil
	}
	settings, err := s.settings()
	if err != nil {
		return err
	}
	for _, entry := range effectiveProjectScripts(settings, projects[0]) {
		script := asObject(entry)
		if script["runOnSettle"] != true {
			continue
		}
		if err = s.launchSettlementScript(id, rawString(projects[0], "workspaceRoot"), path, script); err != nil {
			return err
		}
		break
	}
	if s.settleScriptAt == nil {
		s.settleScriptAt = map[string]string{}
	}
	s.settleScriptAt[id] = at
	return nil
}

var setupTerminalControl = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[ -/]*[0-~]|[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]`)
var scriptExitCode = regexp.MustCompile(`^-?[0-9]+`)

type scriptMonitor struct {
	setup                             *worktreeSetup
	echoed                            []string
	token                             string
	ready, busy, closed, done, prompt bool
	exit                              int
	carry, partial                    string
	activity                          time.Time
	wake                              chan struct{}
}

func (w *scriptMonitor) event(kind string, p object) {
	w.activity = time.Now()
	switch kind {
	case "output":
		data := rawString(p, "data")
		chunk := w.carry + data
		on, off := strings.LastIndex(chunk, "\x1b[?2004h"), strings.LastIndex(chunk, "\x1b[?2004l")
		if on > off {
			w.ready = true
		}
		w.carry = chunk[max(0, len(chunk)-8):]
		parts := strings.Split(strings.ReplaceAll(w.partial+data, "\r", "\n"), "\n")
		for _, line := range parts[:len(parts)-1] {
			if _, suffix, ok := strings.Cut(line, w.token); ok {
				suffix = scriptExitCode.FindString(suffix)
				if n, err := strconv.Atoi(suffix); err == nil {
					w.exit, w.done = n, true
				}
			} else if w.setup != nil && !w.done {
				clean := strings.TrimRight(setupTerminalControl.ReplaceAllString(line, ""), jsWhitespace)
				echo := slices.ContainsFunc(w.echoed, func(s string) bool { return s != "" && strings.HasSuffix(clean, s) })
				if clean != "" && !echo {
					w.setup.appendLine(utf16Prefix(clean, 400))
				}
			}
		}
		last := parts[len(parts)-1]
		w.partial = last[max(0, len(last)-4096):]
		if w.done && last != "" {
			w.prompt = true
		}
	case "started", "restarted":
		w.busy = false
	case "activity":
		w.busy = p["hasRunningSubprocess"] == true
	case "closed", "exited":
		w.closed = true
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (s *Server) startPullSetup(ctx context.Context, thread, root, path string) {
	var access sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT CASE WHEN json_type(payload_json,'$.linkOrigin')='object' THEN coalesce(json_extract(payload_json,'$.linkOrigin.access'),'') END FROM orchestration_v2_projection_threads WHERE thread_id=? AND deleted_at IS NULL`, thread).Scan(&access)
	if err != nil && !errors.Is(err, sql.ErrNoRows) || access.Valid && access.String != "full-access" {
		return
	}
	projects, err := objects(s.db, "SELECT "+projectFields+" FROM projection_projects WHERE workspace_root=? AND deleted_at IS NULL", root)
	if err != nil || len(projects) == 0 {
		return
	}
	script, err := s.worktreeSetupScript(projects[0])
	if err == nil && script != nil {
		_ = s.launchProjectScript(thread, root, path, script, true, nil, nil)
	}
}

func (s *Server) worktreeSetupScript(project object) (object, error) {
	settings, err := s.settings()
	if err != nil {
		return nil, err
	}
	for _, v := range effectiveProjectScripts(settings, project) {
		if script := asObject(v); script["runOnWorktreeCreate"] == true {
			return script, nil
		}
	}
	return nil, nil
}

func (s *Server) runRestoredSetup(ctx context.Context, thread object, restored *restoredWorktree) error {
	id := rawString(thread, "id")
	current, err := threadRow(s.exportReaders, id)
	if err != nil {
		return err
	}
	if origin := asObject(current["linkOrigin"]); origin != nil && origin["access"] != "full-access" {
		return nil
	}
	script, err := s.worktreeSetupScript(restored.project)
	if err != nil || script == nil {
		return err
	}
	done := make(chan error, 1)
	release, err := s.worktreeLeases.acquire(ctx, reservationPath(restored.path))
	if err != nil {
		return err
	}
	err = s.launchProjectScript(id, rawString(restored.project, "workspaceRoot"), restored.path, script, true, done, nil)
	release()
	if err != nil {
		return err
	}
	if script["async"] != false {
		return nil
	}
	select {
	case result := <-done:
		return result
	case <-ctx.Done():
		m := s.terminals
		m.mu.Lock()
		m.closeTerm(terminalKey{id, "setup-" + rawString(script, "id")}, false)
		m.mu.Unlock()
		return ctx.Err()
	}
}

func (s *Server) launchSettlementScript(thread, root, path string, script object) error {
	return s.launchProjectScript(thread, root, path, script, false, nil, nil)
}
func (s *Server) launchProjectScript(thread, root, path string, script object, setup bool, completion chan<- error, tracker *worktreeSetup) error {
	m := s.terminals
	key := terminalKey{thread, "setup-" + rawString(script, "id")}
	if !setup {
		key.id = "settle-" + rawString(script, "id") + "-" + uuid.NewString()[:8]
	}
	r := terminalInput{terminalKey: key, cwd: path, vars: map[string]string{"T3CODE_PROJECT_ROOT": root, "T3CODE_WORKTREE_PATH": path, "COLORTERM": "", "T3CODE_TERMINAL_SHELL": "", "NO_COLOR": "1", "FORCE_COLOR": "0"}}
	m.mu.Lock()
	if setup {
		m.closeTerm(key, false)
	}
	t, err := m.open(r, object{"worktreePath": path, "stopOnSettle": script["stopOnSettle"]})
	if err != nil || t.process == nil {
		m.mu.Unlock()
		if err == nil && completion != nil {
			completion <- fmt.Errorf("Setup script exited with no exit code in '%s'.", path)
		}
		return err
	}
	proc := t.process
	shell := strings.TrimSuffix(strings.ToLower(filepath.Base(proc.shell)), ".exe")
	if shell == "cmd" && completion != nil {
		m.mu.Unlock()
		m.closeIdleShells(thread, key.id, false)
		return errors.New("Project script completion is not supported in cmd.exe. Install PowerShell and retry.")
	}
	w := &scriptMonitor{setup: tracker, token: "__T3_SETUP_DONE___" + strings.ReplaceAll(uuid.NewString(), "-", "") + ":", wake: make(chan struct{}, 1), activity: time.Now()}
	cmd := rawString(script, "command")
	if !setup || completion != nil {
		cmd = projectScriptCommand(shell, cmd, w.token)
		w.echoed = strings.Split(cmd, "\r")
	}
	t.script = w
	m.mu.Unlock()
	s.jobs.Go(func() {
		var result error
		if completion != nil {
			result = fmt.Errorf("Setup script exited with no exit code in '%s'.", path)
			defer func() { completion <- result }()
		}
		defer func() {
			m.mu.Lock()
			if t.script == w {
				t.script = nil
			}
			m.mu.Unlock()
		}()
		if shell == "cmd" && !setup {
			m.closeIdleShells(thread, key.id, false)
			return
		}
		written := false
		var finished time.Time
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			m.mu.Lock()
			closed := w.closed || t.process != proc || m.stopped
			ready, busy, at, done, prompt, exit := w.ready, w.busy, w.activity, w.done, w.prompt, w.exit
			m.mu.Unlock()
			if closed && !done {
				return
			}
			if !written && (shell == "cmd" || shell == "pwsh" || shell == "powershell" || ready || !busy && time.Since(at) >= 3*time.Second) {
				if ready && shell != "fish" && shell != "nu" && shell != "pwsh" && shell != "powershell" && strings.Contains(cmd, "\r") {
					cmd = "\x1b[200~" + strings.ReplaceAll(cmd, "\r", "\n") + "\x1b[201~"
				}
				proc.writeMu.Lock()
				_, err := proc.Write([]byte(" " + cmd + "\r"))
				proc.writeMu.Unlock()
				if err != nil || setup && completion == nil {
					return
				}
				written = true
			}
			if done {
				if finished.IsZero() {
					finished = time.Now()
				}
				if closed || prompt || time.Since(finished) >= time.Second {
					if exit == 0 {
						result = nil
						m.closeIdleShells(thread, key.id, false)
					} else if completion != nil {
						result = fmt.Errorf("Setup script exited with %d in '%s'.", exit, path)
					}
					return
				}
			}
			select {
			case <-s.ctx.Done():
				return
			case <-w.wake:
			case <-ticker.C:
			}
		}
	})
	return nil
}

var nuScriptEscapes = regexp.MustCompile("[\"\\\\\\x00-\\x1f]")

func projectScriptCommand(shell, script, token string) string {
	body := strings.ReplaceAll(strings.ReplaceAll(script, "\r\n", "\n"), "\n", "\r")
	switch shell {
	case "pwsh", "powershell":
		return "$global:LASTEXITCODE = $null; & {\r" + body + "\r}; if ($null -ne $LASTEXITCODE) { $__t3c = $LASTEXITCODE } elseif ($?) { $__t3c = 0 } else { $__t3c = 1 }; Write-Host \"" + token + "$__t3c\""
	case "fish":
		return "begin\r" + body + "\rend; printf '\\n" + token + "%s\\n' $status"
	case "nu":
		escaped := nuScriptEscapes.ReplaceAllStringFunc(script, func(c string) string {
			if c == "\"" || c == "\\" {
				return "\\" + c
			}
			return "\\u{" + strconv.FormatInt(int64(c[0]), 16) + "}"
		})
		return `$env.LAST_EXIT_CODE = 0; let __t3f = try { mktemp --tmpdir-path $env.T3CODE_WORKTREE_PATH --suffix .nu .t3-setup-XXXXXXXX } catch {|e| print -e $e.msg; null }; if $__t3f == null { $env.LAST_EXIT_CODE = 1 } else { try { [$"rm --permanent ($__t3f | to nuon)" "` + escaped + `"] | str join (char newline) | save --force --raw $__t3f; ^$nu.current-exe --login --commands $"cd $env.T3CODE_WORKTREE_PATH; source ($__t3f | to nuon)" } catch {|e| if $e != null and $e.exit_code? == null { print -e $e.msg }; if $env.LAST_EXIT_CODE == 0 { $env.LAST_EXIT_CODE = 1 } } }; let __t3c = $env.LAST_EXIT_CODE; try { if $__t3f != null and ($__t3f | path exists) { rm --permanent $__t3f } } catch {|e| print -e $e.msg }; print $"\n` + token + `($__t3c)"`
	}
	return posixProjectScript(script, token)
}

func posixProjectScript(script, token string) string {
	script = strings.ReplaceAll(script, "\r\n", "\n")
	const appendPrefix = `__t3_command="$__t3_command"`
	const capacity = 1023 - len(appendPrefix) - 4
	var chunk strings.Builder
	var chunks []string
	for _, r := range script {
		encoded := string(r)
		switch {
		case r == '\'':
			encoded = `'\''`
		case r == '\\' || r <= 0x1f || r == 0x7f:
			encoded = "\\0" + string([]byte{'0' + byte(r>>6), '0' + byte(r>>3&7), '0' + byte(r&7)})
		}
		if chunk.Len()+len(encoded) > capacity {
			chunks = append(chunks, chunk.String())
			chunk.Reset()
		}
		chunk.WriteString(encoded)
	}
	chunks = append(chunks, chunk.String())
	evaluate := func(p string) string {
		return `( __t3_command=$(printf '%b_' ` + p + `); eval "${__t3_command%_}" ); printf '\n` + token + `%s\n' "$?"`
	}
	if len(chunks) == 1 {
		inline := evaluate("'" + chunks[0] + "'")
		if len(inline)+2 <= 1023 {
			return inline
		}
	}
	lines := make([]string, 0, len(chunks)+1)
	prefix := "__t3_command="
	for _, part := range chunks {
		lines = append(lines, prefix+"'"+part+"'")
		prefix = appendPrefix
	}
	lines = append(lines, evaluate(`"$__t3_command"`)+"; unset __t3_command")
	return strings.Join(lines, "\r ")
}
