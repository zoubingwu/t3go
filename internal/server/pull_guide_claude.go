package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

func claudeSettingsObject(raw []byte) object {
	var v object
	if json.Unmarshal(lenientJSON(raw), &v) != nil {
		return nil
	}
	return v
}

func mergeClaudeSettings(base, patch object) object {
	result := object{}
	maps.Copy(result, base)
	for k, v := range patch {
		if left, right := asObject(result[k]), asObject(v); left != nil && right != nil {
			result[k] = mergeClaudeSettings(left, right)
		} else {
			result[k] = v
		}
	}
	return result
}

func claudeLaunchSettings(config object, cwd string) (object, error) {
	var launch object
	if value, supplied := claudeSettingsArg(str(config, "launchArgs")); supplied {
		location := ""
		raw := []byte(value)
		if value != "" && !strings.HasPrefix(value, "{") {
			path := resolveFrom(cwd, expandHome(value))
			location = " at " + path
			raw, _ = os.ReadFile(path)
		}
		launch = claudeSettingsObject(raw)
		if launch == nil {
			return nil, fmt.Errorf("Claude could not read the --settings launch argument%s as a JSON object. Fix it in the Claude launch arguments, then send the message again.", location)
		}
	}
	return launch, nil
}

func guideClaudeSettings(config object, cwd string, user object) (object, error) {
	launch, err := claudeLaunchSettings(config, cwd)
	if err != nil {
		return nil, err
	}
	settings := mergeClaudeSettings(user, launch)
	delete(settings, "permissions")
	var deny []any
	seen := map[string]bool{}
	for _, doc := range []object{user, launch} {
		for _, v := range arrayField(asObject(doc["permissions"]), "deny") {
			key := jsJSON(v)
			if !seen[key] {
				deny = append(deny, v)
				seen[key] = true
			}
		}
	}
	if len(deny) > 0 {
		settings["permissions"] = object{"deny": deny}
	}
	settings["disableAllHooks"] = true
	return settings, nil
}

func readClaudeText(stdout, shape string) (object, error) {
	var value any
	if json.Unmarshal([]byte(stdout), &value) != nil {
		return nil, errors.New("Claude CLI returned unexpected output format.")
	}
	output, envelope := asObject(value)["structured_output"]
	if !envelope {
		messages, ok := value.([]any)
		if !ok {
			return nil, errors.New("Claude CLI returned unexpected output format.")
		}
		for _, raw := range messages {
			m := asObject(raw)
			kind, ok := m["type"].(string)
			if !ok {
				return nil, errors.New("Claude CLI returned unexpected output format.")
			}
			if kind == "result" {
				output = m["structured_output"]
			}
		}
	}
	if guide, ok := decodeStoredShape(storageContracts.Roots[shape], output, ""); ok {
		return asObject(guide), nil
	}
	return nil, errors.New("Claude returned invalid structured output.")
}

func claudeGuideFailure(stdout, stderr string, exit int) error {
	var value any
	if json.Unmarshal([]byte(stdout), &value) == nil {
		messages, ok := value.([]any)
		if !ok {
			messages = []any{value}
		}
		for _, raw := range slices.Backward(messages) {
			m := asObject(raw)
			if m["is_error"] != true {
				continue
			}
			reason, ok := m["result"].(string)
			if !ok {
				var lines []string
				for _, v := range arrayField(m, "errors") {
					if line, ok := v.(string); ok && !strings.HasPrefix(line, "[ede_diagnostic]") {
						lines = append(lines, line)
					}
				}
				reason = strings.Join(lines, "\n")
			}
			if detail := strings.TrimSpace(reason); detail != "" {
				return errors.New("Claude CLI command failed: " + detail)
			}
		}
	}
	if detail := cmp.Or(strings.TrimSpace(stderr), strings.TrimSpace(stdout)); detail != "" {
		return errors.New("Claude CLI command failed: " + detail)
	}
	return fmt.Errorf("Claude CLI command failed with code %d.", exit)
}

func claudeEnvironment(cwd string, cfg, instance object) (map[string]string, object, error) {
	env := hostProviderEnvironment(map[string]string{})
	for _, key := range strings.Fields("CLAUDECODE CLAUDE_CODE_SESSION_ID CLAUDE_CODE_HOST_SESSION_ID CLAUDE_CODE_CHILD_SESSION CLAUDE_CODE_SESSION_ATTENDED CLAUDE_CODE_MESSAGING_SOCKET CLAUDE_CODE_MESSAGING_TOKEN CLAUDE_CODE_EXECPATH CLAUDE_CODE_DESKTOP_APP_VERSION CLAUDE_EFFORT CLAUDE_PID CLAUDE_AGENT_SDK_VERSION ELECTRON_RUN_AS_NODE") {
		delete(env, key)
	}
	env["CLAUDE_CODE_ENTRYPOINT"] = "t3-code"
	if err := setInstanceEnvironment(env, instance); err != nil {
		return nil, nil, err
	}
	if home := str(cfg, "homePath"); home != "" {
		env["CLAUDE_CONFIG_DIR"] = absDir(expandHome(home))
	}
	home := resolveFrom(cwd, cmp.Or(strings.TrimSpace(env["CLAUDE_CONFIG_DIR"]), expandHome("~/.claude")))
	userData, _ := os.ReadFile(filepath.Join(home, "settings.json"))
	user := claudeSettingsObject(userData)
	if entrypoint := str(asObject(user["env"]), "CLAUDE_CODE_ENTRYPOINT"); entrypoint != "" {
		env["CLAUDE_CODE_ENTRYPOINT"] = entrypoint
	}
	env["DISABLE_TELEMETRY"], env["DISABLE_ERROR_REPORTING"] = "1", "1"
	return env, user, nil
}

func (s *Server) generateClaudeText(ctx context.Context, cwd, project, prompt, shape string, schema json.RawMessage, model object) (object, error) {
	settings, err := s.runtimeSettings()
	if err != nil {
		return nil, err
	}
	id := str(model, "instanceId")
	instance := asObject(asObject(settings["providerInstances"])[id])
	cfg := asObject(instance["config"])
	env, user, err := claudeEnvironment(cwd, cfg, instance)
	if err != nil {
		return nil, err
	}
	config, err := guideClaudeSettings(cfg, project, user)
	if err != nil {
		return nil, err
	}
	slug, effort := s.claudeGuideModelOptions(model, cfg, config)
	file, err := os.CreateTemp("", "t3go-claude-settings-*.json")
	if err != nil {
		return nil, errors.New("Failed to write Claude CLI settings")
	}
	defer os.Remove(file.Name())
	writeErr := json.NewEncoder(file).Encode(config)
	if closeErr := file.Close(); writeErr != nil || closeErr != nil {
		return nil, errors.New("Failed to write Claude CLI settings")
	}
	args := []string{"-p", "--output-format", "json", "--json-schema", string(schema), "--model", slug}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	args = append(args, "--settings", file.Name())
	if shape == "ReviewGuideOutput" {
		args = append(args, "--tools", "Read,Grep,Glob,Bash", "--allowedTools", "Read,Grep,Glob,Bash(git diff:*),Bash(git log:*),Bash(git show:*)", "--disallowedTools", "Bash(git * --output*),Bash(git * -o *)")
	} else {
		args = append(args, "--tools", "")
	}
	args = append(args, "--setting-sources", "", "--disable-slash-commands")
	_, managedErr := os.Stat(filepath.Join(claudeManagedConfigDir(), "managed-mcp.json"))
	binary := expandHome(cmp.Or(str(cfg, "binaryPath"), "claude"))
	if runtime.GOOS != "windows" {
		var found bool
		if binary, found = terminalShellPath(binary, s.Cwd, env["PATH"]); !found {
			return nil, errors.New("Claude CLI (`claude`) is required but not available on PATH.")
		}
	}
	return runClaudeGuide(ctx, binary, args, managedErr == nil, cwd, processEntries(env), prompt, shape)
}

func runClaudeGuide(ctx context.Context, binary string, args []string, managed bool, cwd string, env []string, prompt, shape string) (object, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	for persistFlag := true; ; persistFlag = false {
		flags := slices.Clone(args)
		if persistFlag {
			flags = append(flags, "--no-session-persistence")
		}
		if !managed {
			flags = append(flags, "--strict-mcp-config")
		}
		cmd := exec.CommandContext(ctx, binary, append(flags, "--permission-mode", "dontAsk")...)
		isolateWorktreeProcess(cmd)
		cmd.Dir, cmd.Env, cmd.Stdin = cwd, env, strings.NewReader(prompt)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if err == nil {
			return readClaudeText(stdout.String(), shape)
		}
		if ctx.Err() == context.DeadlineExceeded {
			return nil, errors.New("Claude CLI request timed out.")
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, exec.ErrNotFound) {
				return nil, errors.New("Claude CLI (`claude`) is required but not available on PATH.")
			}
			return nil, errors.New("Failed to spawn Claude CLI process")
		}
		if !persistFlag || !strings.Contains(stderr.String(), "error: unknown option '--no-session-persistence'") {
			return nil, claudeGuideFailure(stdout.String(), stderr.String(), exit.ExitCode())
		}
	}
}
