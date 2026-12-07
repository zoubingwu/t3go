package server

import (
	"strings"

	"t3go/internal/codex"
)

const acpDefaultInstructions = `## T3 Code interaction mode: Default

Prefer making reasonable assumptions and carrying out the user's request. Ask a concise question only when a missing user decision would materially change the result. Treat this mode as active until T3 Code supplies a different interaction-mode instruction.`

const acpPlanInstructions = `## T3 Code interaction mode: Plan

Investigate with read-only actions and do not edit files or otherwise execute the implementation. Resolve discoverable facts before asking questions. When the requirements are decision complete, return a concrete implementation plan and do not start implementing it. Treat this mode as active until T3 Code supplies a different interaction-mode instruction.`

type acpInstructionState struct {
	providerSession, native string
	mode, runtime           string
	browser                 bool
	compactions             map[string]bool
}

func (s *acpInstructionState) observeCompaction(frame codex.Frame) {
	if frame.Method != "session/update" || frame.Params["sessionId"] != s.native {
		return
	}
	update := asObject(frame.Params["update"])
	if update["sessionUpdate"] != "compaction_update" || update["status"] != "completed" {
		return
	}
	if id := rawString(update, "compactionId"); id != "" {
		if s.compactions[id] {
			return
		}
		if s.compactions == nil {
			s.compactions = make(map[string]bool)
		}
		s.compactions[id] = true
	}
	s.mode, s.runtime = "", ""
}

func (t *turn) acpPrompt(prompt string, state *acpInstructionState, browser bool) ([]object, error) {
	blocks, err := t.s.attachmentInput("acp", outputPrompt(prompt, t.run["outputSchema"]), t.attachments)
	if err != nil || strings.HasPrefix(strings.TrimLeft(prompt, jsWhitespace), "/") {
		return blocks, err
	}
	mode := acpDefaultInstructions
	if t.thread["interactionMode"] == "plan" {
		mode = acpPlanInstructions
	}
	if state.mode != mode || state.browser != browser {
		instructions := mode
		if browser {
			instructions += "\n\n" + strings.TrimSpace(browserInstructions)
		}
		instructions += "\n\n" + orchestrationInstructions
		if len(blocks) == 0 || blocks[0]["type"] != "text" {
			blocks = append([]object{{"type": "text", "text": ""}}, blocks...)
		}
		blocks[0]["text"] = "<t3_code_instructions>\n" + instructions + "\n</t3_code_instructions>\n\n<user_request>\n" + rawString(blocks[0], "text") + "\n</user_request>"
		state.mode, state.browser = mode, browser
	}
	harness := t.driver
	switch t.driver {
	case "antigravity":
		harness = "Antigravity"
	case "grok":
		harness = "Grok"
	case "kiro":
		harness = "Kiro"
	}
	runtime := t.runtimeInstructions(harness, rawString(t.selection, "model"), "")
	if runtime != state.runtime {
		blocks = append(blocks, object{"type": "text", "text": runtime})
		state.runtime = runtime
	}
	return blocks, nil
}
