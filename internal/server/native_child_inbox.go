package server

import (
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

const nativeStepBytes = 1 << 20

func nativeNames(root *os.Root, rel string, include func(string) bool, limit int) ([]string, error) {
	d, err := openNativeEntry(root, rel, true)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	var names []string
	for {
		chunk, err := d.Readdirnames(64)
		for _, name := range chunk {
			if include(name) {
				names = append(names, name)
				if len(names) > limit {
					return nil, os.ErrInvalid
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(names)
	return names, nil
}
func nativeDocument(root *os.Root, rel string) (object, bool) {
	f, err := openNativeEntry(root, rel, false)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() > nativeStepBytes {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, nativeStepBytes+1))
	var doc object
	if err != nil || len(data) > nativeStepBytes || json.Unmarshal(data, &doc) != nil || doc == nil {
		return nil, false
	}
	return doc, true
}

func detachedLaunchMessage(root *os.Root, child, session, task string) (object, bool) {
	dir := nativeSystemPath(child, "messages")
	names, err := nativeNames(root, dir, func(s string) bool { return strings.HasSuffix(s, ".json") && s != "read.json" }, 256)
	if os.IsNotExist(err) {
		return nil, true
	}
	if err != nil {
		return nil, false
	}
	var matched object
	for _, name := range names {
		doc, ok := nativeDocument(root, filepath.Join(dir, name))
		if !ok || !optionalNativeStrings(doc, "content") {
			return nil, false
		}
		if _, ok := doc["sender"].(string); !ok {
			return nil, false
		}
		source := asObject(doc["sourceMetadata"])
		if _, exists := doc["sourceMetadata"]; exists && source == nil {
			return nil, false
		}
		tool := asObject(source["tool"])
		if _, exists := source["tool"]; exists && (tool == nil || !optionalNativeStrings(tool, "conversationId")) {
			return nil, false
		}
		call := asObject(tool["toolCall"])
		if _, exists := tool["toolCall"]; exists {
			_, idOK := call["id"].(string)
			_, nameOK := call["name"].(string)
			if !idOK || !nameOK || !optionalNativeStrings(call, "argumentsJson") {
				return nil, false
			}
		}
		if matched == nil && doc["sender"] == session && (tool["conversationId"] == nil || tool["conversationId"] == session) && (call["name"] == "invoke_subagent" || call["name"] == "swarm") && call["id"] == task {
			matched = doc
		}
	}
	return matched, true
}

type childLaunch struct{ role, prompt string }

func classicChildLaunch(o object) (childLaunch, bool) {
	role, ok := o["Role"].(string)
	prompt, ok2 := o["Prompt"].(string)
	return childLaunch{role, prompt}, ok && ok2
}
func nativeLaunchArgs(raw string) []childLaunch {
	var args object
	if json.Unmarshal([]byte(raw), &args) != nil {
		return nil
	}
	if batch := arrayField(args, "Subagents"); len(batch) > 0 {
		var out []childLaunch
		for _, v := range batch {
			l, ok := classicChildLaunch(asObject(v))
			if !ok {
				out = nil
				break
			}
			out = append(out, l)
		}
		if len(out) > 0 {
			return out
		}
	}
	if l, ok := classicChildLaunch(args); ok {
		return []childLaunch{l}
	}
	if !strings.EqualFold(strings.Trim(rawString(args, "action"), jsWhitespace), "add") || !optionalNativeStrings(args, "name", "role", "brief") {
		return nil
	}
	count := 1
	if n, ok := args["n"]; ok {
		v, ok := n.(float64)
		if !ok {
			return nil
		}
		count = int(min(64, max(1, math.Trunc(v))))
	}
	var tasks []string
	if v, ok := args["tasks"]; ok {
		entries, ok := v.([]any)
		if !ok {
			return nil
		}
		for _, v := range entries {
			task, ok := v.(string)
			if !ok {
				return nil
			}
			tasks = append(tasks, strings.Trim(task, jsWhitespace))
		}
	}
	count = min(64, max(count, len(tasks)))
	name := strings.TrimPrefix(strings.Trim(rawString(args, "name"), jsWhitespace), "@")
	brief := strings.Trim(rawString(args, "brief"), jsWhitespace)
	suffix := ""
	if r := rawString(args, "role"); r != "worker" && strings.Trim(r, jsWhitespace) != "" {
		suffix = " (" + strings.Trim(r, jsWhitespace) + ")"
	}
	launches := make([]childLaunch, count)
	for i := range launches {
		role := "Swarm worker"
		if name != "" {
			role = "@" + name
		}
		if count > 1 {
			sep := " "
			if name != "" {
				sep = "-"
			}
			role += sep + strconv.Itoa(i+1)
		}
		prompt := brief
		if i < len(tasks) && tasks[i] != "" {
			if prompt != "" {
				prompt += "\n\n"
			}
			prompt += tasks[i]
		}
		launches[i] = childLaunch{role + suffix, prompt}
	}
	return launches
}

func detachedChildren(root *os.Root, q *nativeChildQuery) []nativeChild {
	dir := nativeSystemPath(q.session, "subagents")
	names, err := nativeNames(root, dir, func(s string) bool {
		return strings.HasSuffix(s, ".json") && nativeChildID.MatchString(strings.TrimSuffix(s, ".json"))
	}, 64)
	if err != nil {
		return nil
	}
	var out []nativeChild
	allSwarm := true
	for _, name := range names {
		id := strings.TrimSuffix(name, ".json")
		msg, ok := detachedLaunchMessage(root, id, q.session, q.batch.task)
		if !ok {
			return nil
		}
		if msg == nil {
			continue
		}
		d, ok := nativeDocument(root, filepath.Join(dir, name))
		descriptor := asObject(d["subagentDescriptor"])
		_, hasDescriptor := d["subagentDescriptor"]
		if !ok || !optionalNativeStrings(d, "conversationId", "state") || d["conversationId"] != nil && d["conversationId"] != id || hasDescriptor && (descriptor == nil || !optionalNativeStrings(descriptor, "role")) {
			return nil
		}
		call := asObject(asObject(asObject(msg["sourceMetadata"])["tool"])["toolCall"])
		swarm := call["name"] == "swarm"
		allSwarm = allSwarm && swarm
		launches := nativeLaunchArgs(rawString(call, "argumentsJson"))
		role := rawString(descriptor, "role")
		label := ""
		if inner, ok := strings.CutPrefix(strings.Trim(role, jsWhitespace), "Swarm Worker ("); ok && strings.HasSuffix(inner, ")") && len(inner) > 1 && !strings.Contains(inner, "\n") {
			label = "@" + strings.Trim(strings.TrimSuffix(inner, ")"), jsWhitespace)
		}
		launch := childLaunch{role, rawString(msg, "content")}
		switch {
		case swarm && label != "":
			launch.role = label
			if msg["content"] == nil && len(launches) > 0 {
				launch.prompt = launches[0].prompt
			}
			for _, candidate := range launches {
				if strings.HasPrefix(candidate.role, label) {
					launch = candidate
					break
				}
			}
		case len(launches) > 0:
			launch = launches[0]
		case label != "":
			launch.role = label
		}
		out = append(out, nativeChild{id, launch.role, launch.prompt, nil})
	}
	if len(out) > 1 {
		if !allSwarm {
			return nil
		}
		order := collate.New(language.English, collate.Numeric)
		slices.SortStableFunc(out, func(a, b nativeChild) int { return order.CompareString(a.role, b.role) })
	}
	return out
}
