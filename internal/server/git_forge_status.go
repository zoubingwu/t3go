package server

import (
	"container/list"
	"context"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

type forgeStatusHead struct {
	branch, remote, project, owner, remoteKey string
	cross                                     bool
}

func (h forgeStatusHead) matches(pr *forgePull) bool {
	if pr.summary["headBranch"] != h.branch {
		return false
	}
	if h.project != "" && pr.sourceProject != "" && !strings.EqualFold(h.project, pr.sourceProject) {
		return false
	}
	if h.owner != "" && pr.owner != "" && !strings.EqualFold(h.owner, pr.owner) {
		return false
	}
	hasExpected := h.project != "" || h.owner != ""
	hasActual := pr.sourceProject != "" || pr.owner != ""
	if h.cross {
		return (!pr.crossSpecified || pr.cross) && (!hasExpected || hasActual)
	}
	return !pr.cross || hasExpected && hasActual
}

func statusProjectName(raw string) string {
	var path string
	if _, tail, ok := strings.Cut(raw, "://"); ok {
		_, path, _ = strings.Cut(tail, "/")
		if cut := strings.IndexAny(path, "?#"); cut >= 0 {
			path = path[:cut]
		}
	} else {
		_, path, _ = strings.Cut(raw, ":")
	}
	path = strings.Trim(path, "/")
	if strings.HasSuffix(strings.ToLower(path), ".git") {
		path = path[:len(path)-4]
	}
	if !strings.Contains(path, "/") {
		return ""
	}
	return path
}

var prWorktreeBranch = regexp.MustCompile(`^t3code[/-]pr-[0-9]+[/-]`)

func forgeStatusUpstream(ctx context.Context, cwd, branch string) (string, string) {
	remote := gitRead(ctx, cwd, "config", "--get", "branch."+branch+".remote")
	ref := gitRead(ctx, cwd, "rev-parse", "--symbolic-full-name", "@{upstream}")
	return remote, ref
}

type statusTrackingRefs struct {
	local string
	refs  map[string]string
	any   bool
}

func readStatusTrackingRefs(ctx context.Context, cwd, branch string, names []string) statusTrackingRefs {
	r := statusTrackingRefs{refs: map[string]string{}}
	prefix := "refs/remotes/"
	suffix := "/" + branch
	args := []string{"for-each-ref", "--format=%(refname)%00%(objectname)", "refs/heads/" + branch}
	for _, name := range names {
		args = append(args, prefix+name+suffix)
	}
	for line := range strings.SplitSeq(gitRead(ctx, cwd, args...), "\n") {
		ref, oid, ok := strings.Cut(line, "\x00")
		if !ok {
			continue
		}
		if ref == "refs/heads/"+branch {
			r.local = oid
			continue
		}
		if !strings.HasPrefix(ref, prefix) {
			continue
		}
		remote, ok := strings.CutSuffix(strings.TrimPrefix(ref, prefix), suffix)
		if ok && slices.Contains(names, remote) {
			r.refs[remote] = oid
		}
	}
	r.any = len(r.refs) > 0 || gitRead(ctx, cwd, "for-each-ref", "--count=1", "--format=%(refname)", "refs/remotes") != ""
	return r
}
func (r statusTrackingRefs) publishedRemote(ctx context.Context, cwd string) string {
	if r.local == "" {
		return ""
	}
	exact := ""
	for name, oid := range r.refs {
		if oid == r.local {
			if exact != "" {
				return ""
			}
			exact = name
		}
	}
	if exact != "" {
		return exact
	}
	var found string
	for name, oid := range r.refs {
		switch gitRun(ctx, cwd, 5*time.Second, "merge-base", "--is-ancestor", oid, r.local).code {
		case 0:
			if found != "" {
				return ""
			}
			found = name
		case 1:
		default:
			return ""
		}
	}
	return found
}

func statusHeadContext(ctx context.Context, cwd, branch, remote string, target githubRepository) forgeStatusHead {
	h := forgeStatusHead{branch: branch, remote: remote}
	origin := gitRead(ctx, cwd, "config", "--get", "remote.origin.url")
	if remote == "" {
		if origin != "" {
			h.remoteKey = pullRemoteKey(origin)
		}
		return h
	}
	raw := gitRead(ctx, cwd, "config", "--get", "remote."+remote+".url")
	if raw == "" {
		return h
	}
	h.remoteKey = pullRemoteKey(raw)
	h.project = statusProjectName(raw)
	h.owner, _, _ = strings.Cut(h.project, "/")
	src, known := githubRemote(raw)
	originProject := statusProjectName(origin)
	differentOrigin := originProject != "" && !strings.EqualFold(h.project, originProject)
	differentTarget := target.host != "" && known && (!strings.EqualFold(src.host, target.host) || !strings.EqualFold(src.owner+"/"+src.name, target.owner+"/"+target.name))
	foreign := false
	if originProject == "" && remote != "origin" {
		remotes := strings.Split(gitRead(ctx, cwd, "remote"), "\n")
		foreign = origin != "" || len(remotes) != 1
	}
	h.cross = h.project != "" && (differentOrigin || differentTarget || foreign)
	return h
}

func resolveStatusHead(ctx context.Context, cwd, branch, def string, target githubRepository) (forgeStatusHead, bool) {
	remote, upstream := forgeStatusUpstream(ctx, cwd, branch)
	if remote == "." {
		remote = ""
	}
	head := strings.TrimPrefix(upstream, "refs/remotes/"+remote+"/")
	if head == "" || head == upstream {
		head = branch
	}
	h := statusHeadContext(ctx, cwd, head, remote, target)
	var refs statusTrackingRefs
	var names []string
	readRefs := func() {
		if refs.refs != nil {
			return
		}
		names = strings.Fields(gitRead(ctx, cwd, "remote"))
		refs = readStatusTrackingRefs(ctx, cwd, branch, names)
	}
	if upstream == "" {
		readRefs()
		if inferred := refs.publishedRemote(ctx, cwd); inferred != "" && inferred != remote {
			inferredHead := statusHeadContext(ctx, cwd, branch, inferred, target)
			if inferredHead.remoteKey != "" {
				h = inferredHead
			}
		}
	}
	if upstream == "" || h.remote == "" {
		readRefs()
		configured := remote != "" && gitRead(ctx, cwd, "config", "--get", "branch."+branch+".merge") != ""
		if !configured && refs.local != "" && refs.any && len(refs.refs) == 0 {
			return h, false
		}
	}
	if h.branch == branch || h.cross && (h.remote != "origin" || prWorktreeBranch.MatchString(branch)) {
		return h, true
	}
	base := gitRead(ctx, cwd, "config", "--get", "branch."+branch+".t3-merge-base")
	if base == "" {
		base = gitRead(ctx, cwd, "config", "--get", "branch."+branch+".gh-merge-base")
	}
	if h.branch != base && h.branch != def && !(def == "" && (h.branch == "main" || h.branch == "master")) {
		return h, true
	}
	readRefs()
	for _, name := range append([]string{remote, "origin"}, names...) {
		if _, ok := refs.refs[name]; ok {
			return statusHeadContext(ctx, cwd, branch, name, target), true
		}
	}
	return h, false
}

func (s *Server) latestBranchPR(ctx context.Context, cwd, kind string, r githubRepository, h forgeStatusHead, def string) (*forgePull, bool) {
	var token string
	if kind == "github" {
		var err *githubFailure
		token, err = s.githubToken(ctx, r.host)
		if err != nil {
			return nil, false
		}
	}
	listPulls := func(state string) ([]*forgePull, bool) {
		if kind == "gitlab" {
			return gitLabBranchPulls(ctx, cwd, h.branch, state, h.cross && h.owner != "")
		}
		selector := h.branch
		if h.owner != "" && (h.branch == def || state == "open") {
			selector = h.owner + ":" + h.branch
		}
		list, err := s.githubListPRs(ctx, r, token, selector, state, 100, true)
		return list, err == nil
	}
	list, ok := listPulls("all")
	if !ok {
		return nil, false
	}
	var latest, open *forgePull
	byNumber := map[float64]*forgePull{}
	var numbers []float64
	for _, pr := range list {
		if h.matches(pr) {
			n := pr.summary["number"].(float64)
			if byNumber[n] == nil {
				numbers = append(numbers, n)
			}
			byNumber[n] = pr
		}
	}
	for _, n := range numbers {
		pr := byNumber[n]
		if latest == nil || pr.updated > latest.updated {
			latest = pr
		}
		if pr.summary["state"] == "open" && (open == nil || pr.updated > open.updated) {
			open = pr
		}
	}
	if open != nil {
		return open, true
	}
	if len(list) >= 100 {
		more, ok := listPulls("open")
		if !ok {
			return nil, false
		}
		for _, pr := range more {
			if h.matches(pr) {
				v := *pr
				v.summary = maps.Clone(pr.summary)
				v.summary["state"] = "open"
				v.updated = ""
				return &v, true
			}
		}
	}
	return latest, true
}

type statusPRKey struct{ cwd, branch, kind string }
type statusPRCache struct {
	key            statusPRKey
	head, lastHead forgeStatusHead
	target         githubRepository
	defaultBranch  string
	pr, lastPR     *forgePull
	until          time.Time
	failures       int
}

func (g *statusRegistry) cachedStatusPR(key statusPRKey) statusPRCache {
	g.mu.Lock()
	defer g.mu.Unlock()
	if el := g.statusPR[key]; el != nil {
		g.prOrder.MoveToBack(el)
		return el.Value.(statusPRCache)
	}
	return statusPRCache{key: key}
}
func (g *statusRegistry) storeStatusPR(entry statusPRCache) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if el := g.statusPR[entry.key]; el != nil {
		el.Value = entry
		g.prOrder.MoveToBack(el)
		return
	}
	if g.statusPR == nil {
		g.statusPR = make(map[statusPRKey]*list.Element)
	}
	if g.prOrder.Len() >= 2048 {
		old := g.prOrder.Front()
		delete(g.statusPR, old.Value.(statusPRCache).key)
		g.prOrder.Remove(old)
	}
	g.statusPR[entry.key] = g.prOrder.PushBack(entry)
}

func (h forgeStatusHead) samePublishedBranch(prev forgeStatusHead) bool {
	if h.branch != prev.branch {
		return false
	}
	if h.remoteKey != "" && prev.remoteKey != "" {
		return h.remoteKey == prev.remoteKey
	}
	return h.remote == "" || prev.remote == "" || h.remote == prev.remote
}

func (e *statusEntry) applyForgeStatus(ctx context.Context, s *Server, local, result object, force bool) {
	branch := rawString(local, "refName")
	if result == nil || branch == "" || local["hasPrimaryRemote"] != true {
		return
	}
	forge, err := s.supportedPullForge(ctx, e.cwd, "")
	if err != nil {
		return
	}
	var target githubRepository
	if forge.kind == "github" {
		var failure *githubFailure
		target, failure = githubRepoForCheckout(ctx, e.cwd, forge.remote)
		if failure != nil {
			return
		}
	}
	primary := primaryWorktreeRemote(ctx, e.cwd)
	def := statusDefaultBranch(ctx, e.cwd, primary)
	h, lookup := resolveStatusHead(ctx, e.cwd, branch, def, target)
	key := statusPRKey{e.cwd, branch, forge.kind}
	if !lookup {
		s.statuses.storeStatusPR(statusPRCache{key: key})
		return
	}
	entry := s.statuses.cachedStatusPR(key)
	identical := entry.head == h && entry.target == target && entry.defaultBranch == def
	if force || !identical || time.Now().After(entry.until) {
		pr, ok := s.latestBranchPR(ctx, e.cwd, forge.kind, target, h, def)
		if ctx.Err() != nil {
			return
		}
		ttl := 5 * time.Minute
		if !ok {
			if h.samePublishedBranch(entry.lastHead) {
				pr = entry.lastPR
			}
			entry.failures++
			ttl = min(15*time.Minute, 20*time.Second<<min(6, entry.failures-1))
		} else {
			entry.failures = 0
			entry.lastHead, entry.lastPR = h, pr
			if pr != nil && pr.summary["state"] == "open" {
				ttl = time.Minute
			}
		}
		entry.head, entry.target, entry.defaultBranch, entry.pr, entry.until = h, target, def, pr, time.Now().Add(ttl)
		s.statuses.storeStatusPR(entry)
	}
	pr := entry.pr
	if pr == nil || local["isDefaultRef"] == true && pr.summary["state"] != "open" {
		return
	}
	v := object{"number": pr.summary["number"], "url": pr.summary["url"], "title": pr.summary["title"], "state": pr.summary["state"], "baseRef": pr.summary["baseBranch"], "headRef": pr.summary["headBranch"], "updatedAt": reviewNull(pr.updated)}
	if pr.draft {
		v["isDraft"] = true
	}
	result["pr"] = v
	mergedToDefault := v["baseRef"] == def || def == "" && (v["baseRef"] == "main" || v["baseRef"] == "master")
	if v["state"] == "merged" && mergedToDefault && pr.sha != "" && gitRead(ctx, e.cwd, "rev-parse", "--verify", "HEAD^{commit}") == pr.sha {
		result["aheadOfDefaultCount"] = 0
		if result["hasUpstream"] != true {
			result["aheadCount"] = 0
		}
	}
}
