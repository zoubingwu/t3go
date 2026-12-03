package server

import (
	"cmp"
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sync/semaphore"
)

type providerMaintenance struct {
	active sync.Map // instance IDs currently updating
	locks  sync.Map // installation lock key to a one-slot command semaphore
	gates  sync.Map // provider instance ID to a shared installation gate
}

const providerGateSize = 1 << 30

func (m *providerMaintenance) enter(ctx context.Context, id string, weight int64) (func(), error) {
	value, ok := m.gates.Load(id)
	if !ok {
		value, _ = m.gates.LoadOrStore(id, semaphore.NewWeighted(providerGateSize))
	}
	gate := value.(*semaphore.Weighted)
	if err := gate.Acquire(ctx, weight); err != nil {
		return nil, err
	}
	return func() { gate.Release(weight) }, nil
}

func (s *Server) lockProviderInstall(ctx context.Context, id string, install *providerInstall) (func(), error) {
	settings, err := s.runtimeSettings()
	if err != nil {
		return nil, err
	}
	ids := []string{id}
	for other := range providerEntries(settings) {
		if other == id {
			continue
		}
		if owner := s.providerInstallation(settings, other); owner != nil && owner.lockKey == install.lockKey {
			ids = append(ids, other)
		}
	}
	slices.Sort(ids)
	var releases []func()
	unlock := func() {
		for _, release := range slices.Backward(releases) {
			release()
		}
	}
	for _, id := range ids {
		release, err := s.maintenance.enter(ctx, id, providerGateSize)
		if err != nil {
			unlock()
			return nil, err
		}
		releases = append(releases, release)
	}
	return unlock, nil
}

func providerUpdateError(driver, reason string) error {
	return &rpcFailure{object{"_tag": "ServerProviderUpdateError", "provider": driver, "reason": reason}}
}

func (s *Server) updateProvider(ctx context.Context, input object) (object, error) {
	driver := str(input, "provider")
	id := cmp.Or(str(input, "instanceId"), driver)
	settings, err := s.runtimeSettings()
	if err != nil {
		return nil, err
	}
	install := s.providerInstallation(settings, id)
	if install == nil || configuredProvider(settings, id).driver != driver {
		return nil, providerUpdateError(driver, "This provider does not support one-click updates.")
	}
	if _, busy := s.maintenance.active.LoadOrStore(id, true); busy {
		return nil, providerUpdateError(driver, "An update is already running for this provider.")
	}
	type reply struct {
		rows []object
		err  error
	}
	done := make(chan reply, 1)
	s.jobs.Go(func() {
		rows, err := s.runProviderUpdate(s.ctx, id, driver, str(input, "targetVersion"), install)
		s.maintenance.active.Delete(id)
		done <- reply{rows, err}
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-done:
		return object{"providers": result.rows}, result.err
	}
}

func (s *Server) setUpdateState(ctx context.Context, id string, state object) ([]object, error) {
	reg := &s.providers
	select {
	case reg.refresh <- struct{}{}:
		defer func() { <-reg.refresh }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.mu.Lock()
	rows := slices.Clone(reg.ordered)
	for i, row := range rows {
		if row["instanceId"] == id {
			updated := maps.Clone(row)
			updated["updateState"] = state
			rows[i] = updated
			reg.byID = maps.Clone(reg.byID)
			reg.byID[id] = updated
			break
		}
	}
	reg.ordered = rows
	s.mu.Unlock()
	s.publishConfig(object{"version": 1, "type": "providerStatuses", "payload": object{"providers": rows}})
	return rows, nil
}

func (s *Server) runProviderUpdate(ctx context.Context, id, driver, target string, install *providerInstall) ([]object, error) {
	var start any
	state := func(status, message string, end, output any) ([]object, error) {
		return s.setUpdateState(ctx, id, object{"status": status, "startedAt": start, "finishedAt": end, "message": message, "output": output})
	}
	sem, _ := s.maintenance.locks.LoadOrStore(install.lockKey, make(chan struct{}, 1))
	lock := sem.(chan struct{})
	select {
	case lock <- struct{}{}:
	default:
		if _, err := state("queued", "Waiting for another provider update to finish.", nil, nil); err != nil {
			return nil, err
		}
		select {
		case lock <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	defer func() { <-lock }()
	start = now()
	running := func(message string) { _, _ = state("running", message, nil, nil) }
	running("Checking for the latest version")
	currentInstall := func() bool {
		settings, err := s.runtimeSettings()
		if err != nil {
			return false
		}
		fresh := s.providerInstallation(settings, id)
		return fresh != nil && fresh.lockKey == install.lockKey && fresh.executable == install.executable && fresh.packageName == install.packageName
	}
	if !currentInstall() {
		return state("failed", "Provider installation changed. Refresh and try again.", now(), nil)
	}
	refresh := func() (object, error) {
		rows, err := s.refreshProviderRegistry(ctx, object{"instanceId": id, "updateCheck": true}, true)
		for _, row := range rows {
			if row["instanceId"] == id {
				return row, err
			}
		}
		return nil, err
	}
	before, err := refresh()
	if err != nil {
		return state("failed", err.Error(), now(), nil)
	}
	advisory := asObject(before["versionAdvisory"])
	candidate := cmp.Or(target, rawString(advisory, "latestVersion"))
	compat := s.manifest.current.Load().advisory(driver, candidate, s.UpstreamVersion)
	if target != "" {
		if install.packageName == "" || !stableProviderVersion.MatchString(target) || compat["status"] != "supported" || compat["recommendedVersion"] != target {
			return state("failed", "This version is no longer recommended or this installer cannot install a specific version. Refresh provider settings.", now(), nil)
		}
	} else if compat["status"] == "broken" || compat["status"] == "unsupported" {
		return state("failed", "The latest provider version is incompatible with this T3 Code release. Review provider settings.", now(), nil)
	} else if before["installed"] == true && before["status"] != "error" && advisory["status"] == "current" {
		return state("succeeded", "Already up to date.", now(), nil)
	}

	running("Waiting for running provider work to finish.")
	release, err := s.lockProviderInstall(ctx, id, install)
	if err != nil {
		return nil, err
	}
	defer release()
	if !currentInstall() {
		return state("failed", "Provider installation changed. Refresh and try again.", now(), nil)
	}
	args := install.updateArgs(target)
	running("Running " + filepath.Base(install.displayName) + " " + strings.Join(args, " "))
	output, failure := runProviderInstaller(install.command(ctx, args), running)
	end := now()
	if failure != "" {
		return state("failed", failure, end, output)
	}
	running("Verifying the installed version")
	after, err := refresh()
	if err != nil {
		return state("failed", err.Error(), end, output)
	}
	failedProbe := after["status"] == "error" && (asObject(after["auth"])["status"] != "unauthenticated" || after["version"] == nil)
	wrongVersion := target != "" && strings.TrimPrefix(str(after, "version"), "v") != target
	if after["installed"] != true || failedProbe || wrongVersion {
		return state("unchanged", "Update command completed, but T3 Code could not verify the provider version.", end, output)
	}
	if target == "" && asObject(after["versionAdvisory"])["status"] == "behind_latest" {
		return state("unchanged", "Update command completed, but T3 Code still detects an outdated provider version.", end, output)
	}
	return state("succeeded", "Provider updated.", end, output)
}
