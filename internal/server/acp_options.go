package server

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"t3go/internal/codex"
)

func acpOpenSession(cli *codex.Client, method string, args, init object, authID string) (object, error) {
	session, err := cli.Call(method, args)
	var failure *codex.RequestError
	if !errors.As(err, &failure) || failure.Code != -32000 {
		return session, err
	}
	if init["authMethods"] == nil && authID != "" {
		if _, err = cli.Call("authenticate", object{"methodId": authID}); err != nil {
			return nil, err
		}
		return cli.Call(method, args)
	}
	for _, auth := range providerRows(init["authMethods"]) {
		id := rawString(auth, "id")
		if id == "" || (authID != "" && authID != id) {
			continue
		}
		if kind := rawString(auth, "type"); kind != "" && kind != "agent" {
			continue
		}
		if _, err = cli.Call("authenticate", object{"methodId": id}); err != nil {
			return nil, err
		}
		return cli.Call(method, args)
	}
	return nil, err
}

type acpOptions struct {
	cli     *codex.Client
	session string
	setup   object
}

func (a *acpOptions) option(id string) object {
	for _, opt := range providerRows(a.setup["configOptions"]) {
		if opt["id"] == id || opt["category"] == id {
			return opt
		}
	}
	return nil
}

func acpOffers(rows any, key, value string) bool {
	for _, o := range providerRows(rows) {
		if rawString(o, key) == value || acpOffers(o["options"], key, value) {
			return true
		}
	}
	return false
}

func (a *acpOptions) set(key, value string, force bool) error {
	opt := a.option(key)
	if !force && opt != nil && opt["currentValue"] == value {
		return nil
	}
	id := cmp.Or(rawString(opt, "id"), key)
	reply, err := a.cli.Call("session/set_config_option", object{"sessionId": a.session, "configId": id, "value": value})
	if err == nil && reply["configOptions"] != nil {
		a.setup["configOptions"] = reply["configOptions"]
	}
	return err
}

func (a *acpOptions) model(value string) error {
	if value == "" || value == "default" {
		return nil
	}
	if models := asObject(a.setup["models"]); a.option("model") == nil && models != nil {
		if models["currentModelId"] == value {
			return nil
		}
		_, err := a.cli.Call("session/set_model", object{"sessionId": a.session, "modelId": value})
		return err
	}
	return a.set("model", value, false)
}

func (a *acpOptions) fxMode(requested string) error {
	target := "ask"
	switch requested {
	case "auto", "full-access":
		target = requested
	}
	mode := a.option("mode")
	choices, key := mode["options"], "value"
	if mode == nil {
		choices, key = asObject(a.setup["modes"])["availableModes"], "id"
	}
	if target == "auto" && !acpOffers(choices, key, target) && acpOffers(choices, key, "code") {
		target = "code"
	}
	if !acpOffers(choices, key, target) {
		return fmt.Errorf("fx did not offer required session mode %q", target)
	}
	// fx can report ask after load while enforcing the previous mode until the first write.
	if mode != nil {
		return a.set("mode", target, true)
	}
	_, err := a.cli.Call("session/set_mode", object{"sessionId": a.session, "modeId": target})
	return err
}

func (t *turn) configureACP(cli *codex.Client, native string, setup, init object) error {
	a := acpOptions{cli: cli, session: native, setup: setup}
	model := rawString(t.selection, "model")
	switch t.driver {
	case "kiro":
		if a.option("autopilot") != nil {
			value := "off"
			if t.acpFullAccess() {
				value = "on"
			}
			if err := a.set("autopilot", value, false); err != nil {
				return err
			}
		}
	case "antigravity":
		if err := a.antigravityMode(t.s.policy.clampMode(rawString(t.thread, "runtimeMode"))); err != nil {
			return err
		}
		if model == "antigravity-default" {
			model = ""
		}
	case "grok":
		effort, _ := modelOption(t.selection, "reasoningEffort").(string)
		return a.grokModel(model, effort, init["protocolVersion"] == float64(1))
	case "fx":
		if err := a.fxMode(t.s.policy.clampMode(rawString(t.thread, "runtimeMode"))); err != nil {
			return err
		}
		if provider, id, ok := strings.Cut(model, ":"); ok && acpOffers(a.option("provider")["options"], "value", provider) {
			if err := a.set("provider", provider, false); err != nil {
				return err
			}
			model = id
		}
	}
	if err := a.model(model); err != nil {
		return err
	}
	if t.driver == "fx" {
		effort, _ := modelOption(t.selection, "effort").(string)
		if effort == "" && acpOffers(a.option("effort")["options"], "value", "medium") {
			effort = "medium"
		}
		if effort != "" {
			return a.set("effort", effort, false)
		}
	}
	return nil
}
