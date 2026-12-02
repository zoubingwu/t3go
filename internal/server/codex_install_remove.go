package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
)

func (s *Server) protectsCodexInstall(base string, settings object) bool {
	root, err := filepath.EvalSymlinks(base)
	if err != nil {
		return false
	}
	for _, item := range providerEntries(settings) {
		entry := asObject(item)
		name := strings.TrimSpace(rawString(asObject(entry["config"]), "binaryPath"))
		if name == "" {
			continue
		}
		env := hostProviderEnvironment(map[string]string{})
		for _, field := range arrayField(entry, "environment") {
			v := asObject(field)
			if rawString(v, "name") == "PATH" && v["secret"] == nil {
				env["PATH"] = rawString(v, "value")
			}
		}
		bin := expandHome(name)
		if path, ok := terminalShellPath(bin, s.Cwd, env["PATH"]); ok {
			bin = path
		}
		if path, err := filepath.EvalSymlinks(bin); err == nil {
			bin = path
		}
		rel, err := filepath.Rel(root, absDir(bin))
		if err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

func (s *Server) removeCodexInstall(ctx context.Context, id string) (object, error) {
	if err := s.requireCodexInstall(id, "remove-install"); err != nil {
		return nil, err
	}
	settings, err := s.runtimeSettings()
	if err != nil {
		return nil, err
	}
	i := &s.codexInstall
	i.Lock()
	s.initInstall(ctx)
	if i.done != nil || i.leases != 0 {
		i.Unlock()
		return nil, providerAuthError(id, "remove", "Stop Codex sessions and sign-in flows before removing its managed runtime.")
	}
	base := s.codexInstallBase()
	if s.protectsCodexInstall(base, settings) {
		i.Unlock()
		return nil, providerAuthError(id, "remove", "A provider instance uses a custom path inside managed Codex. Clear that path before removing it.")
	}
	if err := os.RemoveAll(base); err != nil {
		i.Unlock()
		return nil, providerAuthError(id, "remove", "Could not remove the managed Codex runtime. Check for open processes and try again.")
	}
	_, version, total := releaseOffer("")
	state := i.patch(object{"version": version, "totalBytes": total, "operationId": nil, "phase": "idle", "downloadedBytes": 0, "installedVersion": nil, "executablePath": nil, "source": nil, "canRemove": false, "message": nil})
	if local := localCodexInstallation(ctx, s.codexVersionSupported); local.path != "" {
		state = i.patch(localInstallState(local))
	}
	i.Unlock()
	for key, e := range providerEntries(settings) {
		if asObject(e)["driver"] == "codex" {
			_, _ = s.refreshProviderRegistry(ctx, object{"instanceId": key}, true)
		}
	}
	return state, nil
}
