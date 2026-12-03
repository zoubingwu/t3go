package server

import (
	"cmp"
	"context"
	"strings"
	"time"

	"t3go/internal/codex"
)

func (s *Server) probeLocalACP(ctx context.Context, driver string, entry, row object) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	row["status"] = "error"
	cmd, err := s.acpCommand(ctx, driver, entry, rawString(row, "instanceId"), s.Cwd, "")
	if err != nil {
		row["message"] = err.Error()
		return
	}
	cli, err := codex.StartStdio(cmd, true)
	if err != nil {
		row["message"] = err.Error()
		return
	}
	defer cli.Close()
	init, err := acpInitialize(cli, driver)
	if err != nil {
		row["message"] = err.Error()
		return
	}
	row["installed"] = true
	if version := rawString(asObject(init["agentInfo"]), "version"); version != "" {
		row["version"] = version
	}
	setup, err := acpOpenSession(cli, "session/new", object{"cwd": s.Cwd, "mcpServers": []object{}}, init, acpAuthMethod(driver, entry, cmd.Env))
	if err != nil {
		row["message"] = err.Error()
		return
	}
	slug, name := "default", "Default"
	if driver == "grok" {
		slug, name = "grok-build", "Grok Build"
	}
	models := acpSessionModels(setup, slug, name)
	if driver == "grok" {
		models = grokCatalog(setup, models)
		row["auth"] = object{"status": "authenticated"}
	}
	row["models"], row["status"] = models, "ready"
	delete(row, "message")
	id := rawString(setup, "sessionId")
	if id != "" && asObject(asObject(init["agentCapabilities"])["sessionCapabilities"])["close"] != nil {
		_, _ = cli.Call("session/close", object{"sessionId": id})
	}
}

func acpEnv(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		name, value, ok := strings.Cut(env[i], "=")
		if ok && name == key {
			return value
		}
	}
	return ""
}

func acpSessionModels(setup object, slug, name string) []object {
	opts := acpOptions{setup: setup}
	models := []object{{"slug": slug, "name": name, "isCustom": false, "isDefault": true, "capabilities": object{"optionDescriptors": []object{}}}}
	seen := map[string]bool{rawString(models[0], "slug"): true}
	add := func(id, name string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		models = append(models, object{"slug": id, "name": cmp.Or(name, id), "isCustom": false, "capabilities": models[0]["capabilities"]})
	}
	for _, m := range providerRows(asObject(setup["models"])["availableModels"]) {
		add(rawString(m, "modelId"), rawString(m, "name"))
	}
	for _, opt := range providerRows(opts.option("model")["options"]) {
		add(rawString(opt, "value"), rawString(opt, "name"))
		for _, child := range providerRows(opt["options"]) {
			add(rawString(child, "value"), rawString(child, "name"))
		}
	}
	return models
}
