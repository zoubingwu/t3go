package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"

	"github.com/google/uuid"
)

type installEvent struct {
	state   object
	changed chan struct{}
	next    *installEvent
}

type codexInstaller struct {
	leases int
	sync.Mutex
	event  *installEvent
	cancel context.CancelFunc
	done   chan struct{}
}

func (i *codexInstaller) set(state object) object {
	next := &installEvent{state: state, changed: make(chan struct{})}
	if i.event != nil {
		i.event.next = next
		close(i.event.changed)
	}
	i.event = next
	return state
}
func (i *codexInstaller) patch(fields object) object {
	state := maps.Clone(i.event.state)
	maps.Copy(state, fields)
	return i.set(state)
}

func (s *Server) codexInstallBase() string { return filepath.Join(s.Base, "tools", "codex") }
func (s *Server) codexVersionSupported(v string) bool {
	return stableProviderVersion.MatchString(v) && s.manifest.current.Load().advisory("codex", v, s.UpstreamVersion)["status"] == "supported"
}

func releaseOffer(current string) (release codexRelease, version, total any) {
	pin := hostCodexRelease()
	known, _ := policyVersion(current)
	offered, _ := policyVersion(pin.version)
	if pin.version != "" && (current == "" || slices.Compare(offered[:], known[:]) > 0) {
		return pin, pin.version, pin.size
	}
	if current != "" {
		return codexRelease{}, current, nil
	}
	return codexRelease{}, nil, nil
}

func (s *Server) initInstall(ctx context.Context) {
	i := &s.codexInstall
	if i.event != nil {
		return
	}
	base := s.codexInstallBase()
	files, err := os.ReadDir(base)
	_, v, total := releaseOffer("")
	state := object{"driver": "codex", "phase": "idle", "version": v, "operationId": nil, "downloadedBytes": 0, "totalBytes": total, "installedVersion": nil, "executablePath": nil, "canRemove": len(files) > 0 || err != nil && !errors.Is(err, os.ErrNotExist), "message": nil}
	if local := localCodexInstallation(ctx, s.codexVersionSupported); local.path != "" {
		maps.Copy(state, localInstallState(local))
	} else if _, err := os.Stat(filepath.Join(base, "active.json")); err == nil {
		active := str(installRecord(filepath.Join(base, "active.json")), "version")
		if stableProviderVersion.MatchString(active) && packagedCodex(base, active) != "" {
			_, v, total = releaseOffer(active)
			state["version"], state["totalBytes"], state["source"], state["installedVersion"], state["executablePath"] = v, total, "managed", active, packagedCodex(base, active)
		} else {
			state["phase"], state["message"] = "failed", "The managed Codex runtime is incomplete. Remove it and reinstall."
		}
	}
	i.set(state)
}

func localInstallState(local codexInstallation) object {
	return object{"phase": "succeeded", "source": "local", "operationId": nil, "installedVersion": local.version, "executablePath": local.path, "downloadedBytes": 0, "totalBytes": nil, "message": nil}
}

func (s *Server) requireCodexInstall(id, op string) error {
	settings, err := s.runtimeSettings()
	if err != nil {
		return providerAuthError(id, op, "Could not read provider installation settings.")
	}
	if pkg := configuredProvider(settings, id); pkg.driver != "codex" || !s.policy.driverAllowed("codex") {
		return providerAuthError(id, op, "Managed installation is not available for this provider instance.")
	}
	entry := asObject(asObject(settings["providerInstances"])[id])
	cfg := asObject(entry["config"])
	if cfg["setupMode"] != "managed" {
		return providerAuthError(id, op, "Choose managed setup to install Codex in T3 Code.")
	}
	if path := rawString(cfg, "binaryPath"); (op == "install" || op == "remove-install") && path != "" && path != "codex" {
		return providerAuthError(id, op, "This instance uses a custom executable. Clear its binary path to manage installation in T3 Code.")
	}
	return nil
}

func (s *Server) startCodexInstall(ctx context.Context, id string) (object, error) {
	if err := s.requireCodexInstall(id, "install"); err != nil {
		return nil, err
	}
	i := &s.codexInstall
	i.Lock()
	defer i.Unlock()
	s.initInstall(ctx)
	if i.done != nil {
		return i.event.state, nil
	}
	if local := localCodexInstallation(ctx, s.codexVersionSupported); local.path != "" {
		return i.patch(localInstallState(local)), nil
	}
	current := ""
	if v := str(i.event.state, "installedVersion"); i.event.state["source"] == "managed" && s.codexVersionSupported(v) {
		current = v
	}
	release, version, total := releaseOffer(current)
	if version == nil {
		return nil, providerAuthError(id, "start", fmt.Sprintf("OpenAI does not publish a Codex runtime for %s-%s. Use a supported remote environment or a custom executable.", runtime.GOOS, runtime.GOARCH))
	}
	phase, msg := "downloading", "Downloading Codex."
	if release.version == "" {
		phase, msg = "verifying", "Checking Codex."
	}
	state := i.patch(object{"phase": phase, "message": msg, "operationId": uuid.NewString(), "downloadedBytes": 0, "version": version, "totalBytes": total})
	work, cancel := context.WithCancel(s.ctx)
	i.cancel, i.done = cancel, make(chan struct{})
	s.jobs.Go(func() { defer cancel(); s.runCodexInstall(work, id, current, release) })
	return state, nil
}

func (s *Server) runCodexInstall(ctx context.Context, id, current string, release codexRelease) {
	i := &s.codexInstall
	base := s.codexInstallBase()
	var bin string
	var err error
	if release.version == "" {
		bin = packagedCodex(base, current)
		err = validateCodex(ctx, bin, current)
	} else {
		bin, err = prepareCodexRelease(ctx, base, release, func(fields object) { i.Lock(); defer i.Unlock(); i.patch(fields) })
		current = release.version
	}
	i.Lock()
	if err == nil && ctx.Err() == nil && release.version != "" {
		err = atomicFile(filepath.Join(base, "active.json"), []byte(jsonValue(object{"version": current})))
	}
	switch {
	case ctx.Err() != nil:
		i.patch(object{"phase": "cancelled", "message": "Installation cancelled. The previous runtime is unchanged."})
	case err != nil:
		msg := err.Error()
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			msg = "Could not install Codex. Check disk space and directory access, then try again."
		}
		i.patch(object{"phase": "failed", "message": msg})
	default:
		_, v, total := releaseOffer(current)
		i.patch(object{"phase": "succeeded", "source": "managed", "version": v, "totalBytes": total, "installedVersion": current, "executablePath": bin, "message": nil})
	}
	close(i.done)
	i.done, i.cancel = nil, nil
	i.Unlock()
	if err == nil && ctx.Err() == nil {
		_, _ = s.refreshProviderRegistry(s.ctx, object{"instanceId": id}, true)
	}
}

func (s *Server) cancelCodexInstall(ctx context.Context, id, operation string) (object, error) {
	if err := s.requireCodexInstall(id, "cancel-install"); err != nil {
		return nil, err
	}
	i := &s.codexInstall
	i.Lock()
	defer i.Unlock()
	s.initInstall(ctx)
	if i.event.state["operationId"] != operation {
		return nil, providerAuthError(id, "cancel", "This installation is no longer current. Refresh its status before cancelling.")
	}
	if done := i.done; done != nil {
		event := i.event
		i.cancel()
		i.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		i.Lock()
		for event.next != nil && event.next.state["operationId"] == operation {
			event = event.next
		}
		return event.state, ctx.Err()
	}
	return i.event.state, nil
}

func (c *socket) streamCodexInstall(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	id := str(f.Payload, "instanceId")
	if err := c.requireCodexInstall(id, "observe-install"); err != nil {
		c.failError(f.ID, err)
		return
	}
	i := &c.codexInstall
	i.Lock()
	c.initInstall(ctx)
	event := i.event
	i.Unlock()
	var win chunkWindow
	for {
		if acks != nil && !win.acquire(ctx, acks) {
			return
		}
		if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []object{event.state}}) != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-event.changed:
			event = event.next
		}
	}
}
