package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

type githubIdentity struct {
	accountID, viewer string
}

type githubIdentityKey struct {
	host   string
	digest [sha256.Size]byte
}

type cachedGithubIdentity struct {
	githubIdentity
	until time.Time
}

type githubIdentityCache struct {
	mu      sync.Mutex
	values  map[githubIdentityKey]cachedGithubIdentity
	order   []githubIdentityKey
	loading map[githubIdentityKey]chan struct{}
}

func githubRouteError(operation string, f *githubFailure) error {
	return githubPROperationError(operation, operation, f)
}

func githubPROperationError(operation, providerOp string, f *githubFailure) error {
	message := str(f.cause, "message")
	cause := namedCause("PullRequestProviderError", "github failed in "+providerOp+": "+message, f.cause)
	var reason, requirement string
	switch str(f.cause, "name") {
	case "GitHubCliMissingError":
		reason, requirement = "cli-missing", "No GitHub credential on the server. Set GH_TOKEN, or install the GitHub CLI (https://cli.github.com/) and run `gh auth login`."
	case "GitHubNotSignedInError", "GitHubHostDisabledError", "SettingsSecretUnresolvedError", "GitHubApiAuthenticationError":
		reason, requirement = "cli-unauthenticated", "GitHub has no working credential for this host. Run `gh auth login`, or check the account and hosts in Settings → Source control & issues."
	}
	if reason != "" {
		return &rpcFailure{object{"_tag": "PullRequestUnavailableError", "reason": reason, "provider": "github", "requirement": requirement, "cause": cause}}
	}
	fields := object{"_tag": "PullRequestOperationError", "operation": operation, "detail": message, "cause": cause}
	if f.cause["name"] == "GitHubApiNotFoundError" {
		fields["reason"] = "not-found"
	}
	return &rpcFailure{fields}
}

func (s *Server) readGithubIdentity(ctx context.Context, host, token string) (githubIdentity, *githubFailure) {
	var status int
	opts := githubHTTPOptions{quota: githubQuotaReserve, status: &status}
	raw, f := s.githubSend(ctx, host, token, "/user", nil, opts)
	idField := "id"
	if f != nil && status == 403 && f.cause["name"] == "GitHubApiResponseError" {
		body := object{"operationName": "RoutingIdentityViewer", "query": "query RoutingIdentityViewer{viewer{databaseId login}}", "variables": object{}}
		raw, f = s.githubSend(ctx, host, token, "", body, opts)
		if f == nil {
			result := asObject(raw)
			f = githubGraphErrors(arrayField(result, "errors"))
			raw = asObject(asObject(result["data"])["viewer"])
			idField = "databaseId"
		}
	}
	if f != nil && f.cause["_id"] != "Cause" {
		return githubIdentity{}, f
	}
	view := asObject(raw)
	id, _ := view[idField].(float64)
	login := str(view, "login")
	if id < 1 || id != math.Trunc(id) || id > 9007199254740991 || login == "" {
		return githubIdentity{}, githubError("GitHubViewerLoginUnavailableError", "GitHub returned no login for the authenticated account.")
	}
	return githubIdentity{strconv.FormatInt(int64(id), 10), login}, nil
}

func (s *Server) routingIdentity(ctx context.Context, host string) (githubIdentity, error) {
	token, f := s.githubToken(ctx, host)
	if f != nil {
		return githubIdentity{}, githubRouteError("routeIdentity", f)
	}
	return s.routingIdentityWithToken(ctx, host, token)
}

func (s *Server) routingIdentityWithToken(ctx context.Context, host, token string) (githubIdentity, error) {
	key := githubIdentityKey{host, sha256.Sum256([]byte(token))}
	cache := &s.github.identities
	for {
		cache.mu.Lock()
		if entry, ok := cache.values[key]; ok && time.Now().Before(entry.until) {
			cache.mu.Unlock()
			return entry.githubIdentity, nil
		}
		if wait := cache.loading[key]; wait != nil {
			cache.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return githubIdentity{}, ctx.Err()
			}
		}
		if cache.loading == nil {
			cache.loading = make(map[githubIdentityKey]chan struct{})
		}
		cache.loading[key] = make(chan struct{})
		cache.mu.Unlock()
		break
	}
	until := time.Now().Add(10 * time.Minute)
	value, f := s.readGithubIdentity(ctx, host, token)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	close(cache.loading[key])
	delete(cache.loading, key)
	if f != nil {
		return githubIdentity{}, githubRouteError("routeIdentity", f)
	}
	if cache.values == nil {
		cache.values = make(map[githubIdentityKey]cachedGithubIdentity)
	}
	if len(cache.values) >= 128 {
		delete(cache.values, cache.order[0])
		cache.order = cache.order[1:]
	}
	if _, ok := cache.values[key]; !ok {
		cache.order = append(cache.order, key)
	}
	cache.values[key] = cachedGithubIdentity{value, until}
	return value, nil
}

type githubProjectRoute struct {
	project                  object
	host, repository, remote string
	refinedHost              bool
}

func (s *Server) githubProjectRoute(ctx context.Context, project object) githubProjectRoute {
	route := githubProjectRoute{project: project}
	if project == nil {
		return route
	}
	identity := s.resolveIdentity(ctx, rawString(project, "workspaceRoot"), false)
	if str(identity, "provider") != "github" {
		return route
	}
	remote := str(asObject(identity["locator"]), "remoteUrl")
	route.remote = remote
	route.repository = str(identity, "displayName")
	if route.repository == "" {
		return route
	}
	route.host, _, _ = strings.Cut(str(identity, "canonicalKey"), "/")
	canonicalHost := route.host
	host, scheme := gitRemoteHost(remote)
	ssh := scheme == "ssh" || !strings.Contains(remote, "://")
	if ssh && ((!strings.Contains(host, ".") && strings.Contains(host, "github")) || githubSSHOrg.MatchString(host)) {
		route.host = "github.com"
	} else if str(recognizeGitRemote(remote), "kind") == "github" {
		route.host = host
	}
	route.refinedHost = route.host != canonicalHost
	return route
}

func (s *Server) resolvePullRoute(ctx context.Context, input object, hostOnly bool) (githubProjectRoute, error) {
	host := strings.ToLower(str(input, "host"))
	repository := str(input, "repository")
	var selected object
	var err error
	if !hostOnly {
		selected, err = projectFrom(s.exportReaders, str(input, "projectId"))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return githubProjectRoute{}, pullProjectsError(err, str(input, "projectId"))
		}
		if selected["deletedAt"] != nil {
			selected = nil
		}
		own := s.githubProjectRoute(ctx, selected)
		if own.host != "" && (host == "" || host == own.host) {
			if strings.EqualFold(own.repository, repository) {
				return own, nil
			}
			if host == "" {
				return githubProjectRoute{}, &rpcFailure{object{"_tag": "PullRequestOperationError", "operation": "resolveRepository", "detail": "The change request does not belong to the selected project."}}
			}
		}
	}
	if host != "" {
		rows, err := projectRows(s.exportReaders, true)
		if err != nil {
			return githubProjectRoute{}, pullProjectsError(err, "")
		}
		var first githubProjectRoute
		for _, p := range rows {
			route := s.githubProjectRoute(ctx, p)
			if route.host != host {
				continue
			}
			if hostOnly || strings.EqualFold(route.repository, repository) {
				return route, nil
			}
			if first.project == nil {
				first = route
			}
		}
		if first.project != nil {
			first.repository = repository
			return first, nil
		}
		if host == "github.com" && selected != nil {
			return githubProjectRoute{project: selected, host: host, repository: repository}, nil
		}
	}
	return githubProjectRoute{}, &rpcFailure{object{"_tag": "PullRequestUnavailableError", "reason": "provider-unsupported"}}
}

func pullProjectsError(err error, projectID string) error {
	storeOp, detail := "list", "Project operation 'list-projects' failed."
	if projectID != "" {
		storeOp, detail = "get", "Project operation 'read-project' failed for "+projectID+"."
	}
	dbCause := sqliteFailure(err)
	// The upstream read-only client reports execution even for a missing table.
	if dbCause["message"] == "Failed to prepare statement" {
		dbCause["message"] = "Failed to execute statement"
		asObject(dbCause["cause"])["message"] = dbCause["message"]
	}
	storeCause := namedCause("ProjectStoreV2Error", "Project store operation '"+storeOp+"' failed.", dbCause)
	cause := namedCause("ProjectOperationError", detail, storeCause)
	return &rpcFailure{object{"_tag": "PullRequestOperationError", "operation": "listProjects", "detail": "The project list could not be read.", "cause": cause}}
}

func (s *Server) pullRouting(ctx context.Context, input object, hostOnly bool) (object, error) {
	route, err := s.resolvePullRoute(ctx, input, hostOnly)
	if err != nil {
		return nil, err
	}
	id, err := s.routingIdentity(ctx, route.host)
	if err != nil {
		return nil, err
	}
	result := object{"host": route.host, "provider": "github", "viewer": id.viewer, "accountId": id.accountID}
	if !hostOnly {
		result["projectTitle"] = str(route.project, "title")
		result["workspaceRoot"] = str(route.project, "workspaceRoot")
	}
	return result, nil
}
