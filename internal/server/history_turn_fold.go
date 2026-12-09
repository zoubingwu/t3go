package server

import (
	"regexp"
	"slices"
	"strings"
)

type foldReply struct {
	kind, id, text, phase, tool string
	async                       bool
}
type foldRun struct {
	terminal, fallback        int
	hasAsync, live, streaming bool
	entries                   []foldReply
	keep                      map[string]bool
}

var foldRich = regexp.MustCompile("(?m)^#{1,6}\\s+\\S|^```|^\\|.+\\|\\s*$")
var foldList = regexp.MustCompile(`(?m)^\s*(?:[-*+]|\d+\.)\s+\S`)
var foldQuestion = regexp.MustCompile(`(?i)(?:^|[._:/-])(?:askuserquestion|ask_question)$`)
var foldPause = regexp.MustCompile(`(?i)(?:^|[._:/-])(?:askuserquestion|ask_question|request_secret)$`)
var foldHousekeeping = regexp.MustCompile(`(?i)(?:^|[._:/-])(?:watch_pull_request|unwatch_pull_request|link_pull_requests?|link_issue|t3_background_wait|taskstop|manage_task|t3_preview_close|preview_close|device_close|t3_thread_organize)$`)

func interimReply(text string) bool {
	return jsLength(text) < 320 && !strings.Contains(text, "\n\n") && !foldRich.MatchString(text) && !foldList.MatchString(text) && foldNarration.MatchString(text) && !foldAnswer.MatchString(text)
}

func retainFoldReplies(entries []foldReply, keep map[string]bool) {
	before := func(i int, skip func(foldReply) bool) *foldReply {
		for j := i - 1; j >= 0; j-- {
			e := &entries[j]
			if e.kind == "reasoning" || skip(*e) {
				continue
			}
			if e.kind == "assistant" {
				return e
			}
			break
		}
		return nil
	}
	candidate := ""
	waiting := false
	terminal := -1
	for i, e := range entries {
		if e.async {
			keep[e.id] = true
			continue
		}
		if e.kind == "reasoning" {
			continue
		}
		if e.kind == "assistant" {
			terminal = i
			if candidate != "" {
				keep[candidate], keep[e.id] = true, true
			}
		}
		candidate = ""
		switch e.kind {
		case "steer":
			waiting = true
			paused := false
			r := before(i, func(x foldReply) bool {
				if x.async {
					return true
				}
				if x.kind == "pause" || x.kind == "answer" || foldPause.MatchString(x.tool) {
					paused = true
					return true
				}
				return false
			})
			if r != nil && r.phase != "commentary" && (paused || jsLength(r.text) >= 120 && !interimReply(r.text)) {
				keep[r.id] = true
			}
		case "answer":
			r := before(i, func(x foldReply) bool { return x.async || foldQuestion.MatchString(x.tool) })
			if r != nil && r.phase != "commentary" {
				keep[r.id] = true
			}
		case "assistant":
			if waiting {
				candidate = e.id
				waiting = false
			}
		}
	}
	if terminal < 0 {
		return
	}
	text := entries[terminal].text
	if jsLength(text) > 260 || foldRich.MatchString(text) || len(foldList.FindAllStringIndex(text, 2)) >= 2 {
		return
	}
	tools := 0
	r := before(terminal, func(x foldReply) bool {
		if x.kind == "assistant" {
			return x.async || jsLength(x.text) < 180
		}
		if foldHousekeeping.MatchString(x.tool) {
			tools++
			return tools <= 4
		}
		return false
	})
	if r != nil && r.phase == "" && float64(jsLength(r.text)) >= float64(jsLength(text))*1.5 && !interimReply(r.text) {
		keep[r.id] = true
	}
}

type foldRunKey struct{ source, run string }

func foldKey(row object) foldRunKey {
	return foldRunKey{rawString(row, "sourceThreadId"), rawString(asObject(row["item"]), "runId")}
}

func foldRunInfo(rows []object) map[foldRunKey]*foldRun {
	runs := map[foldRunKey]*foldRun{}
	for i, row := range rows {
		item := asObject(row["item"])
		if item["runStatus"] != "completed" {
			continue
		}
		key := foldKey(row)
		r := runs[key]
		if r == nil {
			r = &foldRun{terminal: -1, fallback: -1, keep: map[string]bool{}}
			runs[key] = r
		}
		e := foldReply{kind: "work", id: rawString(row, "sourceItemId")}
		switch item["type"] {
		case "assistant_message":
			raw := rawString(item, "foldText")
			e.text = strings.Trim(raw, jsWhitespace)
			e.phase = rawString(item, "phase")
			e.async = item["delivery"] == "async"
			e.kind = "assistant"
			attached := item["attached"] == float64(1)
			stream := item["stream"] == float64(1)
			r.streaming = r.streaming || stream
			if e.phase == "final_answer" {
				r.keep[e.id] = true
			}
			if item["status"] == "cancelled" && raw == "" && !attached {
				continue
			}
			if !e.async {
				r.fallback = i
			}
			if !stream && !attached && e.text == "" {
				continue
			}
			if e.async {
				r.hasAsync = true
			} else {
				r.terminal = i
			}
		case "user_message":
			if item["inputIntent"] != "steer" && item["inputIntent"] != "promoted_queued_to_steer" {
				continue
			}
			e.kind = "steer"
		case "checkpoint", "system_notice", "todo_list":
			continue
		case "reasoning":
			e.kind = "reasoning"
		case "user_input_request":
			if item["answered"] == float64(1) {
				e.kind = "answer"
			} else {
				e.kind = "pause"
			}
		case "approval_request", "secret_request", "link_request", "feedback_request", "handoff_request":
			e.kind = "pause"
		case "command_execution":
			if item["prep"] == float64(1) {
				continue
			}
		case "subagent":
			r.live = r.live || !slices.Contains([]string{"completed", "failed", "cancelled", "interrupted"}, rawString(item, "status"))
		case "dynamic_tool":
			e.tool = rawString(item, "toolName")
		}
		r.entries = append(r.entries, e)
	}
	for _, r := range runs {
		if r.terminal < 0 && !r.hasAsync {
			r.terminal = r.fallback
		}
		retainFoldReplies(r.entries, r.keep)
	}
	return runs
}

func latestStartedRun(p object) string {
	id := ""
	ordinal := -1.0
	for _, r := range p["runs"].([]object) {
		n := queueNumber(r, "ordinal")
		if r["status"] != "rolled_back" && r["startedAt"] != nil && n > ordinal {
			ordinal = n
			id = rawString(r, "id")
		}
	}
	return id
}

var foldNarration = regexp.MustCompile(`(?i)^(?:now )?(?:let me|i(?:['’]ll| will| am|['’]m) (?:now |going to )?(?:check|read|look|inspect|run|search|edit|update|fix|test|verify|start|open|create|write|build|investigate|fetch|pull|push|commit|wait|watch|review|compare|trace|find|grep|scan|query|continue|proceed|try|clean|kill|stop)|i(?:['’]m| am) (?:now |still |currently )?(?:checking|reading|looking|inspecting|running|searching|editing|updating|fixing|testing|verifying|starting|opening|creating|writing|building|investigating|fetching|pulling|pushing|committing|waiting|watching|reviewing|comparing|tracing|finding|grepping|scanning|querying|continuing|proceeding|trying|cleaning|killing|stopping))\b`)
var foldAnswer = regexp.MustCompile(`(?i)^(?:now )?let me\s+(?:just |briefly )?(?:take a (?:moment|second) to )?(?:know|be (?:clear|honest|direct|upfront|explicit)|summarize|explain|clarify|recap|answer|restate|reiterate)\b`)
