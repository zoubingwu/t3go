package codex

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var modelWord = regexp.MustCompile(`-[a-z]`)

func stringField(m Object, key string) string { value, _ := m[key].(string); return value }

func readSkills(c *Client, cwd string, fresh bool) ([]Object, error) {
	input := Object{"cwds": []string{cwd}}
	if fresh {
		input["forceReload"] = true
	}
	result, err := c.Call("skills/list", input)
	if err != nil {
		return nil, err
	}
	rows, ok := result["data"].([]any)
	if !ok {
		return nil, errors.New("Invalid payload for method 'skills/list' during 'decode-payload'")
	}
	skills := []Object{}
	for _, v := range rows {
		row, _ := v.(Object)
		items, ok := row["skills"].([]any)
		if !ok {
			return nil, errors.New("Invalid payload for method 'skills/list' during 'decode-payload'")
		}
		match := row["cwd"] == cwd
		if match {
			skills = []Object{}
		}
		for _, v := range items {
			item, _ := v.(Object)
			skill := Object{"name": item["name"], "path": item["path"], "enabled": item["enabled"]}
			ui, _ := item["interface"].(Object)
			for key, value := range map[string]string{"description": stringField(item, "description"), "scope": stringField(item, "scope"), "displayName": stringField(ui, "displayName"), "shortDescription": cmp.Or(stringField(item, "shortDescription"), stringField(ui, "shortDescription"))} {
				if value != "" {
					skill[key] = value
				}
			}
			skills = append(skills, skill)
		}
		if match {
			break
		}
	}
	return skills, nil
}

func WorkspaceSkills(ctx context.Context, version string, command func(context.Context) (*exec.Cmd, error), cwd string) ([]Object, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd, err := command(ctx)
	if err != nil {
		return nil, err
	}
	client, err := Open(cmd, version, nil)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	return readSkills(client, cwd, true)
}

var effortLabels = map[string]string{"none": "None", "minimal": "Minimal", "low": "Low", "medium": "Medium", "high": "High", "xhigh": "Extra High", "max": "Max", "ultra": "Ultra"}

func serviceTierDescriptor(m Object, configured string) Object {
	tiers, _ := m["serviceTiers"].([]any)
	if len(tiers) == 0 {
		speeds, _ := m["additionalSpeedTiers"].([]any)
		for _, speed := range speeds {
			name := speed
			if speed == "fast" {
				name = "Fast"
			}
			tiers = append(tiers, Object{"id": speed, "name": name})
		}
	}
	options := []Object{{"id": "default", "label": "Standard"}}
	for _, value := range tiers {
		tier, _ := value.(Object)
		id := stringField(tier, "id")
		if id == "" {
			continue
		}
		option := Object{"id": id, "label": cmp.Or(stringField(tier, "name"), id)}
		description := stringField(tier, "description")
		if id == "ultrafast" {
			description = "Even faster, more expensive"
		}
		if description != "" {
			option["description"] = description
		}
		options = append(options, option)
	}
	if len(options) == 1 {
		return nil
	}
	selected := options[0]
	for _, option := range options {
		id := option["id"]
		if id == configured || configured == "fast" && id == "priority" {
			selected = option
			break
		}
		if id == m["defaultServiceTier"] {
			selected = option
		}
	}
	selected["isDefault"] = true
	return Object{"id": "serviceTier", "label": "Service Tier", "type": "select", "options": options, "currentValue": selected["id"]}
}

func DiscoveryModel(m Object, configuredTier string) Object {
	slug := stringField(m, "model")
	display := stringField(m, "displayName")
	if len(display) >= 3 && strings.EqualFold(display[:3], "gpt") {
		display = "GPT" + display[3:]
	}
	model := Object{"slug": slug, "name": modelWord.ReplaceAllStringFunc(display, strings.ToUpper), "isCustom": false}
	if m["isDefault"] == true {
		model["isDefault"] = true
	}
	options := []Object{}
	preset := stringField(m, "defaultReasoningEffort")
	if slug == "gpt-6-astra" {
		preset = "medium"
	}
	rows, _ := m["supportedReasoningEfforts"].([]any)
	reason := Object{"id": "reasoningEffort", "label": "Reasoning", "type": "select"}
	for _, v := range rows {
		row, _ := v.(Object)
		id := stringField(row, "reasoningEffort")
		option := Object{"id": id, "label": cmp.Or(effortLabels[id], id)}
		if preset == id {
			option["isDefault"] = true
			reason["currentValue"] = id
		}
		options = append(options, option)
	}
	descriptors := []Object{}
	if len(options) > 0 {
		reason["options"] = options
		descriptors = append(descriptors, reason)
	}
	if tier := serviceTierDescriptor(m, configuredTier); tier != nil {
		descriptors = append(descriptors, tier)
	}
	model["capabilities"] = Object{"optionDescriptors": descriptors}
	return model
}

func readModels(c *Client, configuredTier string) ([]Object, error) {
	models := []Object{}
	input := Object{}
	seen := map[string]bool{}
	for {
		page, err := c.Call("model/list", input)
		if err != nil {
			return nil, err
		}
		items, ok := page["data"].([]any)
		if !ok {
			return nil, errors.New("Invalid payload for method 'model/list' during 'decode-payload'")
		}
		for _, v := range items {
			if m, ok := v.(Object); ok && stringField(m, "model") != "" {
				models = append(models, DiscoveryModel(m, configuredTier))
			}
		}
		cursor := stringField(page, "nextCursor")
		if cursor == "" || seen[cursor] {
			return models, nil
		}
		input["cursor"] = cursor
		seen[cursor] = true
	}
}

// ChatGPT refreshes the shared CLI catalog asynchronously at app-server startup.
func waitForCatalog(ctx context.Context, home string, started time.Time) bool {
	if home == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	path := filepath.Join(home, "models_cache.json")
	for {
		var stamp struct {
			Fetched time.Time `json:"fetched_at"`
		}
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &stamp) == nil && stamp.Fetched.UnixMilli() >= started.UnixMilli() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

var commands = []Object{
	{"name": "compact", "description": "Summarize the conversation and reduce context usage"},
	{"name": "goal", "description": "Set a goal Codex keeps working toward until it is done", "input": Object{"hint": "Objective, or pause, resume, clear"}},
	{"name": "feedback", "description": "Send this thread and Codex logs to OpenAI", "input": Object{"hint": "Describe the issue (optional)"}},
}

func Discover(parent context.Context, version string, managed bool, validLimits func(Object) bool, command func(context.Context) (*exec.Cmd, error)) Object {
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	started := time.Now()
	ts := started.UTC().Format("2006-01-02T15:04:05.000Z")
	v := Object{"installed": false, "version": nil, "status": "error", "auth": Object{"status": "unknown"}, "models": []Object{}, "slashCommands": []Object{}, "skills": []Object{}, "checkedAt": ts}
	cmd, err := command(ctx)
	if err != nil {
		v["message"] = err.Error()
		return v
	}
	client, err := Open(cmd, version, nil)
	if err != nil {
		v["message"] = err.Error()
		return v
	}
	defer client.Close()
	v["installed"] = true
	if ver := client.Version(); ver != "" {
		v["version"] = ver
	}
	account, err := client.Call("account/read", Object{})
	if err != nil {
		v["message"] = "Codex app-server provider probe failed: " + err.Error() + "."
		return v
	}
	auth := Object{"status": "unknown"}
	info, _ := account["account"].(Object)
	if info != nil {
		auth["status"] = "authenticated"
		kind := stringField(info, "type")
		auth["type"] = kind
		if label := map[string]string{"apiKey": "OpenAI API Key", "amazonBedrock": "Amazon Bedrock"}[kind]; label != "" {
			auth["label"] = label
		}
		if email := stringField(info, "email"); email != "" {
			auth["email"] = email
		}
	} else if account["requiresOpenaiAuth"] == true {
		v["auth"] = Object{"status": "unauthenticated"}
		v["message"] = "Codex CLI is not authenticated. Run `codex login` and try again."
		v["slashCommands"] = commands
		v["usageLimits"] = Object{"checkedAt": ts, "windows": []Object{}, "unavailable": Object{"reason": "probeFailed", "message": v["message"]}}
		return v
	}
	skills, err := readSkills(client, cmd.Dir, false)
	if err == nil {
		cfg, _ := client.Call("config/read", Object{"includeLayers": false})
		route, _ := cfg["config"].(Object)
		tier := stringField(route, "service_tier")
		var models []Object
		models, err = readModels(client, tier)
		if err == nil {
			if info["type"] == "chatgpt" && waitForCatalog(ctx, stringField(client.Initialization, "codexHome"), started) {
				if fresh, e := readModels(client, tier); e == nil {
					models = fresh
				}
			}
			v["status"], v["auth"], v["skills"], v["models"], v["slashCommands"] = "ready", auth, skills, models, commands
			v["usageLimits"] = Object{"checkedAt": ts, "windows": []Object{}, "unavailable": Object{"reason": "unsupported"}}
			if !managed && account["requiresOpenaiAuth"] == true && info["type"] != "apiKey" && nativeQuotaRoute(route) {
				v["usageLimits"] = readQuota(client, ts, validLimits)
			}
			return v
		}
	}
	v["message"] = fmt.Sprintf("Codex app-server provider probe failed: %s.", err)
	return v
}
