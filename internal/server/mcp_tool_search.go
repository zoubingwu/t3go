package server

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"slices"
	"strings"
	"sync"
)

//go:embed mcp_tool_search.json
var mcpSearchSchemaJSON []byte

var searchToolSchema = sync.OnceValue(func() object {
	var tool object
	if err := json.Unmarshal(mcpSearchSchemaJSON, &tool); err != nil {
		panic(err)
	}
	return tool
})

type mcpListedTool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type mcpToolExposure struct {
	mu       sync.Mutex
	sessions map[string]map[string]bool
	order    []string
}

func (ex *mcpToolExposure) list(session string, tools []object) []object {
	ex.mu.Lock()
	defer ex.mu.Unlock()
	listed := make([]object, 0, 4)
	for _, tool := range tools {
		name := rawString(tool, "name")
		switch name {
		case "orchestrator_capabilities", "delegate_task", "task_status":
			listed = append(listed, tool)
		default:
			if ex.sessions[session][name] {
				listed = append(listed, tool)
			}
		}
	}
	return append(listed, searchToolSchema())
}

func (ex *mcpToolExposure) load(session string, tools []mcpListedTool) {
	const maxSessions = 256
	ex.mu.Lock()
	defer ex.mu.Unlock()
	if ex.sessions == nil {
		ex.sessions = make(map[string]map[string]bool)
	}
	listed := ex.sessions[session]
	if listed == nil {
		listed = make(map[string]bool)
		ex.sessions[session] = listed
	} else if pos := slices.Index(ex.order, session); pos >= 0 {
		ex.order = slices.Delete(ex.order, pos, pos+1)
	}
	ex.order = append(ex.order, session)
	if len(ex.order) > maxSessions {
		delete(ex.sessions, ex.order[0])
		ex.order = slices.Delete(ex.order, 0, 1)
	}
	for _, tool := range tools {
		listed[tool.Name] = true
	}
}

func (ex *mcpToolExposure) search(session, query string, available []object) []mcpListedTool {
	terms := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_')
	})
	type match struct {
		tool  mcpListedTool
		score int
	}
	var matches []match
	for _, tool := range available {
		name, description := rawString(tool, "name"), rawString(tool, "description")
		lower := strings.ToLower(description)
		score := 0
		for _, term := range terms {
			switch {
			case term == name:
				score += 100
			case strings.Contains(name, term):
				score += 3
			case strings.Contains(lower, term):
				score++
			}
		}
		if score > 0 {
			matches = append(matches, match{mcpListedTool{name, description}, score})
		}
	}
	slices.SortStableFunc(matches, func(a, b match) int { return cmp.Compare(b.score, a.score) })
	found := make([]mcpListedTool, min(len(matches), 10))
	for i := range found {
		found[i] = matches[i].tool
	}
	if len(found) > 0 {
		ex.load(session, found)
	}
	return found
}
