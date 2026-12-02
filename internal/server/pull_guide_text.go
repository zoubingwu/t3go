package server

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed review_guide_prompt.json
var guidePromptJSON []byte
var guideTemplate = func() (v struct {
	Prompt, Stack, Preferences string
	Schema                     json.RawMessage
}) {
	if err := json.Unmarshal(guidePromptJSON, &v); err != nil {
		panic(err)
	}
	return
}()

var reviewCommentMarkup = regexp.MustCompile("(?s)<!--.*?-->")

func guidePromptSection(v string, n int) string {
	if prefix := utf16Prefix(v, n); prefix != v {
		return prefix + "\n\n[truncated]"
	}
	return v
}

func buildGuidePrompt(detail, activity object, base string, layers []object, instructions string) string {
	var remarks []string
	for _, v := range arrayField(activity, "reviewThreads") {
		t := asObject(v)
		if t["isResolved"] != true && t["isOutdated"] != true {
			continue
		}
		comments := arrayField(t, "comments")
		if len(comments) == 0 {
			continue
		}
		c := asObject(comments[0])
		who := cmp.Or(str(asObject(c["author"]), "login"), "ghost")
		state := "outdated"
		if t["isResolved"] == true {
			state = "resolved"
		}
		body := strings.Join(strings.FieldsFunc(reviewCommentMarkup.ReplaceAllString(rawString(c, "body"), ""), func(r rune) bool { return strings.ContainsRune(jsWhitespace, r) }), " ")
		if cut := utf16Prefix(body, 200); cut != body {
			body = cut + "…"
		}
		remarks = append(remarks, fmt.Sprintf("- %s (%s, %s): %s", rawString(t, "path"), state, who, body))
	}
	prompt := strings.NewReplacer("{{baseCommit}}", base, "{{baseBranch}}", str(detail, "baseBranch"), "{{number}}", jsJSON(detail["number"]), "{{title}}", rawString(detail, "title"), "{{description}}", guidePromptSection(cmp.Or(str(detail, "body"), "(none)"), 8000), "{{settledReview}}", guidePromptSection(cmp.Or(strings.TrimSpace(strings.Join(remarks, "\n")), "(nothing)"), 8000)).Replace(guideTemplate.Prompt)
	if len(layers) > 1 {
		lines := make([]string, len(layers))
		for i, l := range layers {
			role, where, state := "", "", ""
			if l["number"] == detail["number"] {
				role = " (this change)"
			} else if l["headSha"] == nil {
				where = ", head not available"
			} else {
				where = ", head " + str(l, "headSha")
			}
			if l["state"] != "open" {
				state = ", " + str(l, "state")
			}
			lines[i] = fmt.Sprintf("%d. #%s%s: %s%s%s", i+1, jsJSON(l["number"]), role, cmp.Or(str(l, "title"), "(untitled)"), state, where)
		}
		prompt += strings.ReplaceAll(guideTemplate.Stack, "{{layers}}", strings.Join(lines, "\n"))
	}
	if p := strings.Trim(instructions, jsWhitespace); p != "" {
		prompt += "\n" + strings.ReplaceAll(guideTemplate.Preferences, "{{instructions}}", guidePromptSection(p, 4000))
	}
	return prompt
}

func (s *Server) guideModel(settings object, project string) object {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, field := range []string{"reviewGuideModelSelection", "sourceControlWriterModelSelection"} {
		model := asObject(settings[field])
		id := str(model, "instanceId")
		row := s.providers.byID[id]
		if id != "" && projectProviderEnabled(settings, project, id) && row["enabled"] == true && row["availability"] != "unavailable" && row["supportsTextGeneration"] != false {
			return model
		}
	}
	return asObject(settings["textGenerationModelSelection"])
}

func (s *Server) guideCodexModel(id, requested string, settings object) (string, bool) {
	s.mu.Lock()
	models := providerRows(s.providers.byID[id]["models"])
	s.mu.Unlock()
	for _, m := range models {
		if str(m, "slug") == requested {
			return requested, false
		}
	}
	cfg := asObject(asObject(asObject(settings["providerInstances"])[id])["config"])
	for _, v := range arrayField(cfg, "customModels") {
		if name, ok := v.(string); ok && name == requested || str(asObject(v), "slug") == requested {
			return requested, false
		}
	}
	var first, current, preferred string
	for _, m := range models {
		if m["isCustom"] == true {
			continue
		}
		slug := str(m, "slug")
		if codexFamily(slug) == codexFamily(requested) {
			return slug, false
		}
		if first == "" {
			first = slug
		}
		if current == "" && m["isLegacy"] != true {
			current = slug
		}
		if preferred == "" && m["isDefault"] == true {
			preferred = slug
		}
	}
	name := cmp.Or(preferred, current, first, requested)
	return name, name != requested
}

var guidePluginFlags = []string{"--config", "features.connectors=false", "--config", "features.plugins=false", "--config", "features.apps=false"}

func guideCodexArgs(raw []string, list bool) []string {
	var out []string
	for i := 0; i < len(raw); i++ {
		a := raw[i]
		if len(a) > 2 && (strings.HasPrefix(a, "-c") || strings.HasPrefix(a, "-p")) && a[2] != '=' {
			a = a[:2] + "=" + a[2:]
		}
		if !list && (a == "--strict-config" || a == "--oss") {
			out = append(out, a)
			continue
		}
		key, v, inline := strings.Cut(a, "=")
		if !slices.Contains([]string{"-c", "--config", "--disable", "--enable", "-p", "--profile"}, key) && (list || key != "--local-provider") {
			continue
		}
		if !inline {
			if i+1 == len(raw) || strings.HasPrefix(raw[i+1], "-") {
				continue
			}
			i++
			v = raw[i]
		}
		if key == "--enable" && (slices.Contains([]string{"apps", "plugins", "connectors"}, v) || !list && (v == "hooks" || v == "codex_hooks")) {
			continue
		}
		if inline {
			out = append(out, a)
		} else {
			out = append(out, key, v)
		}
	}
	return out
}

func (s *Server) guideCodexServers(ctx context.Context, id, cwd string) []string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd, err := s.codexProcess(ctx, id, func(args []string) []string {
		return append(append(guideCodexArgs(args, true), guidePluginFlags...), "mcp", "list", "--json")
	})
	if err != nil {
		return nil
	}
	cmd.Dir = cwd
	var rows []struct {
		Name    string
		Enabled bool
	}
	isolateWorktreeProcess(cmd)
	out := cappedOutput{limit: 4 << 20}
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil || out.truncated || json.Unmarshal(out.b.Bytes(), &rows) != nil {
		return nil
	}
	var names []string
	for _, r := range rows {
		if r.Enabled {
			names = append(names, r.Name)
		}
	}
	return names
}

func (s *Server) generateGuideText(ctx context.Context, cwd, projectRoot, prompt string, model, settings object) (object, error) {
	id := str(model, "instanceId")
	driver := instanceDriver(asObject(settings["providerInstances"]), id)
	if !s.policy.driverAllowed(driver) {
		return nil, errors.New("The selected provider is disabled by machine policy.")
	}
	if driver == "claudeAgent" {
		return s.generateClaudeGuide(ctx, cwd, projectRoot, prompt, model)
	}
	if driver != "codex" {
		return nil, fmt.Errorf("Review guide generation is unavailable for %s.", driver)
	}
	temp, err := os.MkdirTemp("", "t3go-guide-output-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temp)
	schemaPath, output := filepath.Join(temp, "schema.json"), filepath.Join(temp, "output.json")
	if err = os.WriteFile(schemaPath, guideTemplate.Schema, 0600); err != nil {
		return nil, err
	}
	if err = os.WriteFile(output, nil, 0600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	resolvedModel, fellBack := s.guideCodexModel(id, str(model, "model"), settings)
	servers := s.guideCodexServers(ctx, id, cwd)
	cmd, err := s.codexProcess(ctx, id, func(raw []string) []string {
		args := []string{"exec"}
		launch := guideCodexArgs(raw, false)
		table := ""
		if len(servers) > 0 {
			entries := make([]string, len(servers))
			for i, n := range servers {
				entries[i] = jsJSON(n) + "={enabled=false}"
			}
			table = "mcp_servers={" + strings.Join(entries, ",") + "}"
			args = append(args, "--config", table)
		}
		args = append(args, launch...)
		args = append(args, guidePluginFlags...)
		if table != "" && slices.ContainsFunc(launch, func(a string) bool { return strings.Contains(strings.ReplaceAll(a, " ", ""), "mcp_servers=") }) {
			args = append(args, "--config", table)
		}
		for _, n := range servers {
			if !strings.ContainsAny(n, ".=") {
				args = append(args, "--config", "mcp_servers."+n+".enabled=false")
			}
		}
		effort, _ := modelOption(model, "reasoningEffort").(string)
		if fellBack {
			effort = "low"
		}
		args = append(args, "--ephemeral", "--skip-git-repo-check", "-s", "read-only", "--model", resolvedModel, "--config", "model_reasoning_effort="+strconv.Quote(cmp.Or(effort, "low")), "--config", "features.codex_hooks=false", "--config", "features.hooks=false")
		if tier := codexServiceTier(model); !fellBack && tier != "" {
			args = append(args, "--config", "service_tier="+strconv.Quote(tier))
		}
		return append(args, "--output-schema", schemaPath, "--output-last-message", output, "-")
	})
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("Codex CLI is required but not available on PATH.")
		}
		return nil, err
	}
	isolateWorktreeProcess(cmd)
	cmd.Dir, cmd.Stdin = cwd, strings.NewReader(prompt)
	stdout, stderr := cappedOutput{limit: 1 << 20}, cappedOutput{limit: 1 << 20}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err = cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, errors.New("Codex CLI request timed out.")
		}
		if d := cmp.Or(strings.TrimSpace(stderr.b.String()), strings.TrimSpace(stdout.b.String())); d != "" {
			return nil, errors.New("Codex CLI command failed: " + d)
		}
		if x, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("Codex CLI command failed with code %d.", x.ExitCode())
		}
		return nil, err
	}
	raw, err := os.ReadFile(output)
	if err != nil {
		return nil, errors.New("Failed to read Codex output file.")
	}
	var value any
	if json.Unmarshal(raw, &value) == nil {
		if v, ok := decodeStoredShape(storageContracts.Roots["ReviewGuideOutput"], value, ""); ok {
			return asObject(v), nil
		}
	}
	return nil, errors.New("Codex returned invalid structured output.")
}
