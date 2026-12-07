package server

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Pi loads this upstream extension into its own runtime for approvals and thread-scoped MCP.
//
//go:embed pi_extension.ts
var piExtensionSource string

var piExtension = []byte(strings.NewReplacer(
	`"__T3_ORCHESTRATION_INSTRUCTIONS__"`, jsJSON(orchestrationInstructions),
	`"__T3_PULL_REQUEST_LINKING_INSTRUCTIONS__"`, jsJSON(strings.TrimSpace(pullRequestInstructions)),
).Replace(piExtensionSource))

func piLaunchArgs(config object) ([]string, error) {
	args := providerArgs(rawString(config, "launchArgs"))
	valueFlags := strings.Fields("--api-key --append-system-prompt --exclude-tools -xt --extension -e --model --models --name -n --prompt-template --provider --session-dir --skill --system-prompt --theme --thinking --tools -t --tui-mode --use-theme")
	plainFlags := strings.Fields("--approve -a --no-approve -na --no-builtin-tools -nbt --no-context-files -nc --no-extensions -ne --no-prompt-templates -np --no-skills -ns --no-themes --no-tools -nt --offline --verbose")
	reserved := strings.Fields("--continue -c --export --fork --help -h --list-models --mode --no-session --print -p --resume -r --session --session-id --version -v")
	var out []string
	var provider, model bool
	for i := 0; i < len(args); i++ {
		arg := args[i]
		flag, value, joined := strings.Cut(arg, "=")
		if slices.Contains(reserved, flag) {
			return nil, fmt.Errorf("Pi launch argument '%s' is controlled by T3 Code and cannot be overridden.", flag)
		}
		if slices.Contains(valueFlags, flag) {
			if !joined {
				i++
				if i >= len(args) {
					return nil, fmt.Errorf("Pi launch argument '%s' requires a value.", flag)
				}
				value = args[i]
			}
			provider = provider || flag == "--provider"
			model = model || flag == "--model"
			out = append(out, flag, value)
			continue
		}
		if slices.Contains(plainFlags, arg) {
			out = append(out, arg)
			continue
		}
		if flag == "--" || !strings.HasPrefix(flag, "--") {
			return nil, fmt.Errorf("unsupported Pi launch argument %q", arg)
		}
		out = append(out, arg)
		if !joined && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && !strings.HasPrefix(args[i+1], "@") {
			i++
			out = append(out, args[i])
		}
	}
	if provider && !model {
		return nil, errors.New("Pi launch argument '--provider' requires '--model'.")
	}
	return out, nil
}

func (s *Server) piCommand(ctx context.Context, entry object, cwd, native string, ephemeral bool) (*exec.Cmd, error) {
	extra, err := piLaunchArgs(asObject(entry["config"]))
	if err != nil {
		return nil, err
	}
	args := []string{"--mode", "rpc"}
	if ephemeral {
		args = append(args, "--no-session")
	} else if native != "" {
		args = append(args, "--session", native)
	}
	args = append(args, extra...)
	if ephemeral && !slices.Contains(args, "--offline") {
		args = append(args, "--offline")
	}
	cmd, err := s.nativeProviderCommand(ctx, entry, cwd, "pi", args...)
	if err != nil {
		return nil, err
	}
	cmd.Env = slices.DeleteFunc(cmd.Env, func(v string) bool {
		k, _, _ := strings.Cut(v, "=")
		return k == "T3_MCP_URL" || k == "T3_MCP_BEARER_TOKEN" || k == "T3_PI_MCP_EXTENSION_PATH" || k == "T3_PI_RUNTIME_MODE"
	})
	return cmd, nil
}

func (s *Server) attachPiExtension(cmd *exec.Cmd, mode, token string) error {
	path := filepath.Join(s.dir, "providers", "pi", "pi-t3-mcp-extension.ts")
	if existing, _ := os.ReadFile(path); !bytes.Equal(existing, piExtension) {
		if err := writeConfigFileAtomically(path, piExtension); err != nil {
			return err
		}
	}
	if mode == "auto" || mode == "" {
		mode = "approval-required"
	}
	cmd.Args = append(cmd.Args, "--extension", path)
	cmd.Env = append(cmd.Env, "T3_PI_MCP_EXTENSION_PATH="+path, "T3_PI_RUNTIME_MODE="+mode, "T3_MCP_URL="+s.mcpEndpoint, "T3_MCP_BEARER_TOKEN="+token)
	return nil
}

type piRPC struct {
	cmd     *exec.Cmd
	input   io.WriteCloser
	output  *bufio.Scanner
	writeMu sync.Mutex
}

func startPi(cmd *exec.Cmd) (*piRPC, error) {
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		input.Close()
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		input.Close()
		stdout.Close()
		return nil, err
	}
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 65536), 32<<20)
	return &piRPC{cmd: cmd, input: input, output: scan}, nil
}

func (p *piRPC) close() {
	p.input.Close()
	if p.cmd.Cancel != nil {
		_ = p.cmd.Cancel()
	} else {
		_ = p.cmd.Process.Kill()
	}
	_ = p.cmd.Wait()
}
func (p *piRPC) send(body object) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return json.NewEncoder(p.input).Encode(body)
}
func (p *piRPC) read() (object, error) {
	for p.output.Scan() {
		var row object
		if json.Unmarshal(p.output.Bytes(), &row) == nil && rawString(row, "type") != "" {
			return row, nil
		}
	}
	if err := p.output.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("Pi RPC process exited")
}
func (p *piRPC) request(body object) (object, error) {
	id := uuid.NewString()
	body["id"] = id
	if err := p.send(body); err != nil {
		return nil, err
	}
	for {
		frame, err := p.read()
		if err != nil {
			return nil, err
		}
		if frame["type"] == "extension_error" {
			return nil, errors.New(cmp.Or(rawString(frame, "error"), "Pi extension failed"))
		}
		if frame["type"] != "response" || frame["id"] != id {
			continue
		}
		if frame["success"] != true {
			return nil, errors.New(cmp.Or(rawString(frame, "error"), "Pi RPC request failed"))
		}
		return asObject(frame["data"]), nil
	}
}

func (s *Server) probePi(ctx context.Context, entry, row object) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	row["status"] = "error"
	cmd, err := s.piCommand(ctx, entry, s.Cwd, "", true)
	if err != nil {
		row["message"] = err.Error()
		return
	}
	p, err := startPi(cmd)
	if err != nil {
		row["message"] = err.Error()
		return
	}
	defer p.close()
	row["installed"] = true
	state, err := p.request(object{"type": "get_state"})
	if err != nil {
		row["message"] = err.Error()
		return
	}
	data, err := p.request(object{"type": "get_available_models"})
	if err != nil {
		row["message"] = err.Error()
		return
	}
	models := slices.Clone(providerRows(providerCatalog["pi"]["models"]))
	seen := map[string]bool{}
	for _, m := range providerRows(data["models"]) {
		provider, model := rawString(m, "provider"), rawString(m, "id")
		id := provider + "/" + model
		if provider == "" || model == "" || seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, object{"slug": id, "name": cmp.Or(rawString(m, "name"), id), "subProvider": provider, "isCustom": false, "capabilities": object{"optionDescriptors": []object{}}})
	}
	row["models"] = models
	if len(seen) == 0 && asObject(state["model"]) == nil {
		row["status"], row["message"] = "warning", "Pi has no configured model."
		return
	}
	row["status"] = "ready"
}
