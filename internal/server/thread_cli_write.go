package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

func threadWriteCLI(ctx context.Context, c *cliArgs, opts cliAuthOptions, help string) error {
	enabled := map[string]bool{}
	for _, key := range []string{"--generate-title", "--wait"} {
		if c.values[key] == nil {
			continue
		}
		i := slices.Index(cliBooleans, c.first(key))
		if i < 0 {
			fmt.Print(help)
			return policyUserError("Invalid value for flag " + key + ": " + jsJSON(c.first(key)) + ". Expected \"" + strings.Join(cliBooleans, "\" | \"") + "\"")
		}
		enabled[key] = i < 5
	}
	id := strings.Trim(c.target, jsWhitespace)
	if c.sub == "send" && id == "" {
		return fmt.Errorf("'%s' is not a thread id.", c.target)
	}
	message := c.second
	if message == "-" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		message = strings.ToValidUTF8(strings.TrimPrefix(string(b), "\uFEFF"), "�")
	}
	if strings.Trim(message, jsWhitespace) == "" {
		return errors.New("The message is empty.")
	}
	in := object{"message": message}
	if c.values["--output-schema"] != nil {
		path := c.first("--output-schema")
		b, err := os.ReadFile(expandHome(path))
		var schema map[string]json.RawMessage
		if err != nil || json.Unmarshal(b, &schema) != nil || schema == nil {
			return fmt.Errorf("%s does not hold a JSON Schema object.", path)
		}
		in["outputSchema"] = json.RawMessage(b)
	}
	if c.sub == "start" {
		if err := threadLaunchOptions(c, in, enabled["--generate-title"]); err != nil {
			return err
		}
	} else {
		in["threadId"], in["mode"] = id, "queue"
	}
	return withCLITools(ctx, opts, c.level, "t3 thread cli", func(m *threadToolClient) error {
		if c.sub == "start" {
			project, err := m.projectID(ctx, c.target)
			if err != nil {
				return err
			}
			in["projectId"] = project
			var launched struct {
				ThreadID  string  `json:"threadId"`
				ProjectID string  `json:"projectId"`
				RunID     *string `json:"runId"`
			}
			if err := m.call(ctx, "t3_thread_launch", in, &launched); err != nil {
				return err
			}
			if launched.ThreadID == "" || launched.ProjectID == "" {
				return unexpectedTool("t3_thread_launch")
			}
			if enabled["--wait"] && launched.RunID != nil {
				if !opts.json {
					fmt.Fprintln(os.Stderr, "Thread "+launched.ThreadID)
				}
				return m.finishThreadRun(ctx, launched.ThreadID, *launched.RunID, opts.json, true)
			}
			if opts.json {
				fmt.Println(jsJSON(launched))
			} else {
				fmt.Println(launched.ThreadID)
			}
			return nil
		}
		follow := false
		if enabled["--wait"] {
			wait, err := m.waitThreadSlice(ctx, id, "", 1, true)
			if err != nil {
				return err
			}
			follow = !wait.TimedOut
		}
		var sent json.RawMessage
		if err := m.call(ctx, "t3_thread_send", in, &sent); err != nil {
			return err
		}
		var r struct{ ThreadID, RunID, MessageID, Delivery, Status string }
		if json.Unmarshal(sent, &r) != nil || r.ThreadID == "" || r.MessageID == "" || r.RunID == "" || r.Delivery == "" || r.Status == "" {
			return unexpectedTool("t3_thread_send")
		}
		if enabled["--wait"] {
			return m.finishThreadRun(ctx, id, r.RunID, opts.json, follow)
		}
		if opts.json {
			fmt.Println(jsJSON(sent))
		} else if r.Delivery == "queued" {
			fmt.Println("Queued.")
		} else {
			fmt.Println("Sent.")
		}
		return nil
	})
}

func threadLaunchOptions(c *cliArgs, in object, generate bool) error {
	if c.values["--worktree"] != nil {
		strategy := object{"type": "worktree", "baseRef": c.first("--worktree")}
		if c.values["--branch"] != nil {
			strategy["branch"] = c.first("--branch")
		}
		in["workspaceStrategy"] = strategy
	} else if c.values["--branch"] != nil {
		return errors.New("--branch needs --worktree <base-ref>.")
	}
	provider, model := c.values["--provider"], c.values["--model"]
	if (provider == nil) != (model == nil) {
		return errors.New("--provider and --model go together.")
	}
	if provider == nil && len(c.values["--option"]) > 0 {
		return errors.New("--option needs --provider and --model.")
	}
	if provider != nil {
		selection := object{"instanceId": provider[0], "model": model[0]}
		seen := map[string]bool{}
		var options []object
		for _, entry := range c.values["--option"] {
			k, v, ok := strings.Cut(entry, "=")
			k, v = strings.Trim(k, jsWhitespace), strings.Trim(v, jsWhitespace)
			if !ok || k == "" || v == "" {
				return fmt.Errorf("--option '%s' is not id=value.", entry)
			}
			if seen[k] {
				return fmt.Errorf("--option %s is given more than once.", k)
			}
			seen[k] = true
			var value any = v
			if v == "true" || v == "false" {
				value = v == "true"
			}
			options = append(options, object{"id": k, "value": value})
		}
		if len(options) > 0 {
			selection["options"] = options
		}
		in["modelSelection"] = selection
	}
	title := strings.Trim(c.first("--title"), jsWhitespace)
	if c.values["--title"] == nil {
		line, _, _ := strings.Cut(strings.Trim(in["message"].(string), jsWhitespace), "\n")
		title = strings.Trim(line, jsWhitespace)
		if utf16Prefix(title, 80) != title {
			title = strings.TrimRight(utf16Prefix(title, 79), jsWhitespace) + "…"
		}
	}
	if title == "" {
		return errors.New("The title is empty.")
	}
	in["title"] = title
	if generate {
		in["generateTitle"] = true
	}
	return nil
}
