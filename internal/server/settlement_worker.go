package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const settlementConcurrency = 8

type settlementWorker struct {
	mu               sync.Mutex
	key              string
	settings         object
	enabled          bool
	full, targeted   chan struct{}
	queue            []string
	pending, running map[string]bool
}

func (w *settlementWorker) update(settings object) {
	projectSettings := asObject(settings[projectOverrides])
	key := object{}
	for _, k := range settlementSettingNames {
		key[k] = settings[k]
	}
	overrides := object{}
	key[projectOverrides] = overrides
	enabled := settings["sidebarAutoSettleAfterDays"] != nil || settings["sidebarAutoSettleOnMerge"] == true
	for project, v := range projectSettings {
		o := asObject(v)
		policy := object{}
		for _, k := range settlementSettingNames {
			if val, ok := o[k]; ok {
				policy[k] = val
			}
		}
		if len(policy) > 0 {
			overrides[project] = policy
		}
		enabled = enabled || o["sidebarAutoSettleAfterDays"] != nil || o["sidebarAutoSettleOnMerge"] == true
	}
	signature := jsonValue(key)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.key == signature {
		return
	}
	w.key, w.settings, w.enabled = signature, key, enabled
	w.wakeFull()
}

func (w *settlementWorker) policy(project string) (settlementSettings, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return settlementSettings{}.overlay(w.settings).overlay(asObject(asObject(w.settings[projectOverrides])[project])), w.enabled
}

func (w *settlementWorker) wakeFull() {
	select {
	case w.full <- struct{}{}:
	default:
	}
}

func (w *settlementWorker) wakeThread(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pending[id] {
		return
	}
	w.pending[id] = true
	if !w.running[id] {
		w.queue = append(w.queue, id)
		w.signalThread()
	}
}

func (w *settlementWorker) signalThread() {
	select {
	case w.targeted <- struct{}{}:
	default:
	}
}

func (w *settlementWorker) nextThread() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.queue) == 0 {
		return ""
	}
	id := w.queue[0]
	w.queue[0] = ""
	w.queue = w.queue[1:]
	delete(w.pending, id)
	w.running[id] = true
	if len(w.queue) > 0 {
		w.signalThread()
	}
	return id
}

func (w *settlementWorker) finishThread(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.running, id)
	if w.pending[id] {
		w.queue = append(w.queue, id)
		w.signalThread()
	}
}

func (s *Server) startSettlement() {
	w := &s.settlement
	settings, _ := s.settings()
	w.update(settings)
	s.jobs.Go(func() {
		timer := time.NewTimer(time.Minute)
		defer timer.Stop()
		for s.ctx.Err() == nil {
			select {
			case <-s.ctx.Done():
				return
			case <-w.full:
				s.sweepSettlement("")
			case <-timer.C:
				s.sweepSettlement("")
				timer.Reset(time.Minute)
			}
		}
	})
	for range settlementConcurrency {
		s.jobs.Go(func() {
			for s.ctx.Err() == nil {
				select {
				case <-s.ctx.Done():
					return
				case <-w.targeted:
					if id := w.nextThread(); id != "" {
						s.sweepSettlement(id)
						w.finishThread(id)
					}
				}
			}
		})
	}
}

// A branch with no recorded link needs a host lookup before retention can release it.
// Local-only repositories and plain workspace folders have no host pull request.
func (s *Server) branchNeedsPRLookup(t object, local *sync.Map) bool {
	if t["branch"] == nil {
		return false
	}
	for _, entry := range arrayField(t, "pullRequests") {
		if asObject(entry)["source"] != "stack-dismissed" {
			return false
		}
	}
	cwd := rawString(t, "worktreePath")
	if _, err := os.Stat(filepath.Join(cwd, ".git")); cwd == "" || os.IsNotExist(err) {
		if err = s.exportReaders.QueryRowContext(s.ctx, "SELECT workspace_root FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", t["projectId"]).Scan(&cwd); err != nil {
			return true
		}
	}
	check := sync.OnceValue(func() bool {
		remotes := gitRun(s.ctx, cwd, 5*time.Second, "remote")
		return !(remotes.code == 0 && strings.TrimSpace(remotes.stdout) == "" || strings.Contains(remotes.stderr, "not a git repository"))
	})
	value, _ := local.LoadOrStore(cwd, check)
	return value.(func() bool)()
}

func (s *Server) sweepSettlement(id string) {
	threads, err := s.settlementCandidates(s.ctx, id)
	if err != nil {
		if s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "automatic thread settlement sweep:", err)
		}
		return
	}
	var localRepos sync.Map
	if len(threads) == 1 {
		s.settleCandidate(threads[0], &localRepos)
		return
	}
	work := make(chan object)
	var workers sync.WaitGroup
	for range min(len(threads), settlementConcurrency) {
		workers.Go(func() {
			for t := range work {
				s.settleCandidate(t, &localRepos)
			}
		})
	}
	for _, t := range threads {
		if s.ctx.Err() != nil {
			break
		}
		work <- t
	}
	close(work)
	workers.Wait()
}

func (s *Server) settleCandidate(t object, localRepos *sync.Map) {
	now := time.Now().UnixMilli()
	policy, enabled := s.settlement.policy(rawString(t, "projectId"))
	delegated := asObject(t["lineage"])["relationshipToParent"] == "subagent" || t["delegatedFrom"] != nil
	if (!delegated && !enabled) || settlementBlocked(t, now) {
		return
	}
	thread := rawString(t, "id")
	cmd := object{"type": "thread.auto-settle", "threadId": thread, "snapshotAt": t["updatedAt"]}
	if !delegated {
		due := policy.settledAt(t, now)
		if due == "" || policy.keepPR && s.branchNeedsPRLookup(t, localRepos) {
			return
		}
		cmd["settledAt"] = due
	}
	if s.terminals.hasActiveSubprocess(thread) {
		return
	}
	cmd["commandId"] = "server:auto-settle:" + thread + ":" + uuid.NewString()
	if _, err := s.changeThreadSidebar(cmd); err != nil {
		fmt.Fprintln(os.Stderr, "automatic thread settlement skipped:", thread, err)
	}
}
