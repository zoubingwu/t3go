package server

import (
	"cmp"
	"errors"
	"slices"
	"strings"

	"t3go/internal/codex"
)

func grokLaunchArgs(mode string) []string {
	switch mode {
	case "":
		return []string{"agent", "stdio"}
	case "auto":
		return []string{"--permission-mode", "auto", "agent", "stdio"}
	case "full-access":
		return []string{"agent", "--always-approve", "stdio"}
	default:
		return []string{"--permission-mode", "default", "agent", "stdio"}
	}
}

func acpAuthMethod(driver string, entry object, env []string) string {
	if driver != "grok" {
		return rawString(asObject(entry["config"]), "authMethodId")
	}
	if strings.TrimSpace(acpEnv(env, "XAI_API_KEY")) != "" {
		return "xai.api_key"
	}
	return "cached_token"
}

func (a *acpOptions) grokModel(model, effort string, legacy bool) error {
	if model == "grok-build" {
		model = ""
	}
	if models := asObject(a.setup["models"]); legacy || models != nil && a.option("model") == nil {
		current := rawString(models, "currentModelId")
		target := cmp.Or(model, current)
		if target == "" || (target == current && effort == "") {
			return nil
		}
		params := object{"sessionId": a.session, "modelId": target}
		if effort != "" {
			params["_meta"] = object{"reasoningEffort": effort}
			if _, err := a.cli.Call("session/set_model", params); err == nil {
				return nil
			} else {
				var rpcErr *codex.RequestError
				if !errors.As(err, &rpcErr) {
					return err
				}
			}
			delete(params, "_meta")
			if target == current {
				return nil
			}
		}
		_, err := a.cli.Call("session/set_model", params)
		return err
	}
	if err := a.model(model); err != nil {
		return err
	}
	opt := a.option("thought_level")
	if effort != "" && acpOffers(opt["options"], "value", effort) {
		err := a.set("thought_level", effort, false)
		var rejected *codex.RequestError
		if !errors.As(err, &rejected) {
			return err
		}
	}
	return nil
}

func grokPrompt(cli *codex.Client, params object, promptID string) (object, error) {
	params["_meta"] = object{"promptId": promptID, "requestId": promptID}
	return cli.CallUntil("session/prompt", params, func(f codex.Frame) (object, error) {
		if f.Params["sessionId"] != params["sessionId"] {
			return nil, nil
		}
		body := f.Params
		switch f.Method {
		case "x.ai/session/prompt_complete", "_x.ai/session/prompt_complete":
		case "x.ai/session_notification", "_x.ai/session_notification", "_x.ai/session/update":
			body = asObject(body["update"])
			if body["sessionUpdate"] != "turn_completed" || cmp.Or(rawString(body, "prompt_id"), rawString(body, "promptId")) != promptID {
				return nil, nil
			}
		default:
			return nil, nil
		}
		if id := rawString(body, "promptId"); id != "" && id != promptID {
			return nil, nil
		}
		reason := cmp.Or(rawString(body, "stopReason"), rawString(body, "stop_reason"))
		switch reason {
		case "error":
			return nil, errors.New(cmp.Or(rawString(body, "agentResult"), rawString(body, "agent_result"), "Grok ended the turn with an error."))
		case "rate_limit":
			return nil, errors.New("Grok usage limit reached. Try again later.")
		case "cancelled", "max_tokens", "max_turn_requests", "refusal":
		default:
			reason = "end_turn"
		}
		return object{"stopReason": reason}, nil
	})
}

func grokCatalog(setup object, fallback []object) []object {
	state := asObject(setup["models"])
	advertised := providerRows(state["availableModels"])
	if len(advertised) == 0 {
		return fallback
	}
	var models []object
	for _, m := range advertised {
		id := strings.TrimSpace(rawString(m, "modelId"))
		if id == "" {
			continue
		}
		descriptors := []object{}
		if desc := grokEffort(asObject(m["_meta"])); desc != nil {
			descriptors = append(descriptors, desc)
		}
		model := object{"slug": id, "name": cmp.Or(rawString(m, "name"), id), "isCustom": false, "capabilities": object{"optionDescriptors": descriptors}}
		if state["currentModelId"] == id {
			model["isDefault"] = true
		}
		models = append(models, model)
	}
	if len(models) == 0 {
		return fallback
	}
	return models
}

func grokEffort(meta object) object {
	if meta["supportsReasoningEffort"] == false {
		return nil
	}
	order := []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}
	var choices []object
	known := true
	seen := map[string]bool{}
	current := rawString(meta, "reasoningEffort")
	def := ""
	for _, row := range providerRows(meta["reasoningEfforts"]) {
		id := cmp.Or(rawString(row, "value"), rawString(row, "id"))
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		known = known && slices.Contains(order, id)
		choice := object{"id": id, "label": cmp.Or(rawString(row, "label"), id)}
		if d := rawString(row, "description"); d != "" {
			choice["description"] = d
		}
		if (row["isDefault"] == true || row["default"] == true) && (def == "" || id == current) {
			def = id
		}
		choices = append(choices, choice)
	}
	if len(choices) == 0 {
		return nil
	}
	if known {
		slices.SortStableFunc(choices, func(a, b object) int {
			return slices.Index(order, rawString(a, "id")) - slices.Index(order, rawString(b, "id"))
		})
	}
	for _, choice := range choices {
		if choice["id"] == def {
			choice["isDefault"] = true
		}
	}
	desc := object{"id": "reasoningEffort", "label": "Reasoning", "type": "select", "options": choices}
	if !seen[current] {
		current = def
	}
	if current != "" {
		desc["currentValue"] = current
	}
	return desc
}
