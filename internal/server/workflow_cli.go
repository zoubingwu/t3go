package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

func WorkflowCLI(ctx context.Context, args []string, version string) error {
	help := cliGroupHelp("workflow")
	spec := func(argument, flags string, jsonFlag bool) cliSubcommand {
		cmd := cliSubcommand{argument: argument, flags: strings.Fields("--base-dir " + flags)}
		if jsonFlag {
			cmd.flags = append(cmd.flags, "--json")
			cmd.boolean = []string{"--json"}
		}
		return cmd
	}
	start := spec("workflow", "--input --key", true)
	start.requiredFlags = []string{"--key"}
	withdraw := spec("", "--run --wait --reason", true)
	withdraw.requiredFlags = []string{"--run", "--wait"}
	storeList := spec("prefix", "", true)
	storeList.optionalArgument = true
	storeSet := spec("key", "", false)
	storeSet.secondArgument = "value"
	list := spec("", "--status --tag --subject --before --limit", true)
	list.expected = map[string]string{"--status": strings.Join(workflowStatuses, " | ")}
	cmd, err := parseCLIGroup(args, version, "t3go workflow", help, map[string]cliSubcommand{
		"list": list, "show": spec("run", "", true), "questions": spec("", "--kind", true), "hooks": spec("", "", true),
		"start": start, "cancel": spec("run", "--reason", true), "resume": spec("run", "", true), "withdraw": withdraw,
		"signal":     spec("value", "--run --wait --workflow --channel --id", false),
		"store list": storeList, "store set": storeSet, "store delete": spec("key", "", false),
	})
	if err != nil || cmd == nil {
		return err
	}
	if cmd.sub == "store" {
		fmt.Print(help["store"])
		return nil
	}
	opts, err := authOptions(cmd, help, "")
	if err != nil {
		return err
	}
	input, err := workflowCLIInput(cmd, help)
	if err != nil {
		return err
	}
	label := "t3 thread cli"
	if cmd.sub == "signal" {
		label = "t3 workflow signal"
		if thread := strings.Trim(os.Getenv("T3CODE_THREAD_ID"), jsWhitespace); thread != "" {
			quiet := opts
			quiet.json = true
			_ = withCLITools(ctx, quiet, cmd.level, "t3 thread cli", func(m *threadToolClient) error {
				var out struct{ Thread struct{ Title string } }
				if err := m.call(ctx, "t3_thread_read", object{"threadId": thread, "view": "summary", "runLimit": 1}, &out); err != nil {
					return err
				}
				if title := strings.Trim(out.Thread.Title, jsWhitespace); title != "" {
					label = title
				}
				return nil
			})
		}
	}
	return withCLITools(ctx, opts, cmd.level, label, func(m *threadToolClient) error { return m.workflowCLI(ctx, cmd, input, opts.json) })
}

func workflowCLIInput(cmd *cliArgs, help map[string]string) (object, error) {
	actions := map[string]string{"show": "read", "store list": "store", "store set": "store_set", "store delete": "store_delete"}
	action := actions[cmd.sub]
	if action == "" {
		action = cmd.sub
	}
	p := object{"action": action}
	for flag, key := range map[string]string{"--run": "runId", "--wait": "wait", "--workflow": "workflow", "--channel": "channel", "--id": "signalId", "--status": "status", "--tag": "tag", "--before": "before", "--subject": "subject", "--kind": "kind", "--reason": "reason", "--key": "idempotencyKey"} {
		if v := cmd.values[flag]; len(v) > 0 {
			p[key] = v[0]
		}
	}
	switch cmd.sub {
	case "list":
		if cmd.values["--limit"] != nil {
			limit, err := strconv.Atoi(cmd.first("--limit"))
			if err != nil || limit < 1 || limit > 500 {
				return nil, policyUserError("Expected --limit to be an integer from 1 to 500.")
			}
			p["limit"] = limit
		}
		if status, ok := p["status"].(string); ok && !slices.Contains(workflowStatuses, status) {
			fmt.Print(help[cmd.sub])
			return nil, policyUserError("Invalid value for flag --status: " + jsJSON(status) + `. Expected: "` + strings.Join(workflowStatuses, `" | "`) + `"`)
		}
	case "show", "resume", "cancel":
		p["runId"] = cmd.target
	case "store list":
		if cmd.target != "" {
			p["key"] = cmd.target
		}
	case "store delete", "store set":
		p["key"] = cmd.target
	case "start":
		p["workflow"] = cmd.target
	}
	var raw, key, label string
	switch cmd.sub {
	case "start":
		raw = cmd.first("--input")
		if cmd.values["--input"] == nil {
			raw = "{}"
		}
		key, label = "input", "--input"
	case "signal":
		raw, key, label = cmd.target, "value", "The value"
	case "store set":
		raw, key, label = cmd.second, "value", "The value"
	}
	if key != "" {
		text, err := legacyJSONStringify([]byte(raw))
		if err != nil {
			return nil, errors.New(label + " is not valid JSON.")
		}
		p[key] = json.RawMessage(text)
	}
	if cmd.sub == "start" && strings.Trim(cmd.first("--key"), jsWhitespace) == "" {
		return nil, errors.New("--key cannot be blank.")
	}
	if cmd.sub == "signal" {
		if (p["runId"] != nil || p["wait"] != nil) && (p["workflow"] != nil || p["channel"] != nil) {
			return nil, errors.New("Address a signal with --run and --wait, or with --workflow and --channel, not both.")
		}
		if !(p["runId"] != nil && p["wait"] != nil || p["workflow"] != nil && p["channel"] != nil) {
			return nil, errors.New("Address a signal with --run and --wait, or with --workflow and --channel.")
		}
	}
	return p, nil
}

type workflowCLIResult struct {
	AlreadyDelivered bool              `json:"alreadyDelivered"`
	More             bool              `json:"more"`
	Run              json.RawMessage   `json:"run"`
	Steps            []json.RawMessage `json:"steps"`
	Runs             []json.RawMessage `json:"runs"`
	Questions        []json.RawMessage `json:"questions"`
	Hooks            []json.RawMessage `json:"hooks"`
	Entries          []json.RawMessage `json:"entries"`
	Delivery         string            `json:"delivery"`
	Withdrawal       string            `json:"withdrawal"`
}

func (m *threadToolClient) workflowCLI(ctx context.Context, cmd *cliArgs, input object, asJSON bool) error {
	const tool = "t3_workflow"
	var reply workflowCLIResult
	if cmd.sub == "resume" || cmd.sub == "cancel" {
		if err := m.call(ctx, tool, object{"action": "read", "runId": cmd.target}, &reply); err != nil {
			return err
		}
		var run struct {
			RunID, Status string
			EndedAt       *string
		}
		if json.Unmarshal(reply.Run, &run) != nil || run.RunID == "" {
			return unexpectedTool(tool)
		}
		if cmd.sub == "resume" && run.Status != "paused" || cmd.sub == "cancel" && run.EndedAt != nil {
			fmt.Fprintf(os.Stderr, "Run %s is %s; nothing to %s.\n", run.RunID, run.Status, cmd.sub)
			return printWorkflowRun(reply, asJSON)
		}
	}
	if err := m.call(ctx, tool, input, &reply); err != nil {
		return err
	}
	switch cmd.sub {
	case "list":
		if reply.Runs == nil {
			return unexpectedTool(tool)
		}
		if reply.More && len(reply.Runs) > 0 {
			var last cliWorkflowRun
			if json.Unmarshal(reply.Runs[len(reply.Runs)-1], &last) != nil || last.RunID == "" {
				return unexpectedTool(tool)
			}
			fmt.Fprintf(os.Stderr, "More runs follow: pass --before %s for the next page.\n", last.RunID)
		}
		listed := []json.RawMessage{}
		for _, raw := range reply.Runs {
			var run cliWorkflowRun
			if json.Unmarshal(raw, &run) != nil || run.RunID == "" {
				return unexpectedTool(tool)
			}
			if cmd.values["--status"] == nil && run.Status == "skipped" && run.ParentRunID == nil {
				continue
			}
			listed = append(listed, raw)
			if !asJSON {
				fmt.Println(run.line())
			}
		}
		if asJSON {
			fmt.Println(jsJSON(listed))
		}
	case "show", "start", "resume", "cancel", "withdraw":
		if cmd.sub == "withdraw" && reply.Withdrawal == "not_open" {
			fmt.Fprintf(os.Stderr, "Run %s has no open question \"%s\"; nothing to withdraw.\n", cmd.first("--run"), cmd.first("--wait"))
		}
		return printWorkflowRun(reply, asJSON)
	case "signal":
		if reply.AlreadyDelivered {
			fmt.Println("Already delivered.")
			return nil
		}
		switch reply.Delivery {
		case "delivered":
			fmt.Println("Delivered.")
		case "buffered":
			fmt.Println("Kept until a run waits for it.")
		default:
			return unexpectedTool(tool)
		}
	case "store set", "store delete":
		if reply.Entries == nil {
			return unexpectedTool(tool)
		}
		if cmd.sub == "store set" {
			fmt.Printf("Set %s.\n", cmd.target)
		} else {
			fmt.Printf("Deleted %s.\n", cmd.target)
		}
	case "questions", "hooks", "store list":
		rows := reply.Questions
		if cmd.sub == "hooks" {
			rows = reply.Hooks
		} else if cmd.sub == "store list" {
			rows = reply.Entries
		}
		if rows == nil {
			return unexpectedTool(tool)
		}
		if asJSON {
			fmt.Println(jsJSON(rows))
			return nil
		}
		for _, raw := range rows {
			var r struct {
				RunID, Name, Kind, Workflow, Path, Key string
				Request, Value                         json.RawMessage
			}
			if err := json.Unmarshal(raw, &r); err != nil {
				return unexpectedTool(tool)
			}
			switch cmd.sub {
			case "questions":
				fmt.Println(strings.TrimRight(r.RunID+"  "+r.Name+"  "+r.Kind, jsWhitespace))
				fmt.Println(jsJSON(r.Request))
			case "hooks":
				fmt.Printf("%s  %s  %s\n", r.Workflow, r.Name, r.Path)
			case "store list":
				fmt.Println(r.Key)
				fmt.Println(jsJSON(r.Value))
			}
		}
	}
	return nil
}

type cliWorkflowRun struct {
	RunID, Status, Workflow, Title, Detail string
	ParentRunID                            *string
	Result                                 json.RawMessage
}

func (r cliWorkflowRun) line() string {
	return strings.TrimRight(fmt.Sprintf("%s  %-9s  %s  %s  %s", r.RunID, r.Status, r.Workflow, r.Title, r.Detail), jsWhitespace)
}

func printWorkflowRun(reply workflowCLIResult, asJSON bool) error {
	var run cliWorkflowRun
	if json.Unmarshal(reply.Run, &run) != nil || run.RunID == "" || reply.Steps == nil {
		return unexpectedTool("t3_workflow")
	}
	if asJSON {
		fmt.Println(orderedIdentityJSON(object{"run": reply.Run, "steps": reply.Steps}, "run", "steps"))
		return nil
	}
	fmt.Println(run.line())
	for _, raw := range reply.Steps {
		var step struct {
			Status, Kind, Name    string
			Attempts              int
			EnvironmentID, Detail *string
		}
		if json.Unmarshal(raw, &step) != nil {
			return unexpectedTool("t3_workflow")
		}
		line := fmt.Sprintf("  %-9s  %-5s  %s", step.Status, step.Kind, step.Name)
		if step.Attempts > 1 {
			line += fmt.Sprintf("  (%d tries)", step.Attempts)
		}
		if step.EnvironmentID != nil {
			line += "  in " + *step.EnvironmentID
		}
		if step.Detail != nil {
			line += "  " + *step.Detail
		}
		fmt.Println(line)
	}
	if len(run.Result) > 0 && string(run.Result) != "null" {
		fmt.Println(jsJSON(run.Result))
	}
	return nil
}
