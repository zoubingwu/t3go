package server

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var githubProfileLogin = regexp.MustCompile(`(?i)^[a-z0-9][a-z0-9-]{0,38}$`)

func githubSummaryReading(pr object, host string) object {
	v := githubSummaryFields(pr)

	for _, k := range []string{"closedAt", "mergedAt"} {
		if t := str(v, k); t != "" {
			v[k] = t
		} else {
			v[k] = nil
		}
	}
	for _, k := range []string{"additions", "deletions", "changedFiles"} {
		v[k] = pr[k]
	}
	if actor := asObject(v["author"]); actor != nil && actor["avatarUrl"] == nil && githubProfileLogin.MatchString(str(actor, "login")) {
		actor["avatarUrl"] = "https://" + host + "/" + str(actor, "login") + ".png?size=80"
	}
	switch m := strings.ToLower(str(pr, "mergeable")); m {
	case "mergeable", "conflicting":
		v["mergeability"] = m
	default:
		v["mergeability"] = "unknown"
	}
	if _, ok := pr["stack"]; ok {
		v["stack"] = pullStackMembership(pr)
	}
	v["reviewDecision"] = githubSummaryReview(pr)
	v["checksState"] = githubSummaryChecks(pr)
	return v
}

func pullStackMembership(pr object) any {
	stack, entry := asObject(pr["stack"]), asObject(pr["stackEntry"])
	if stack == nil || entry == nil {
		return nil
	}
	return object{"number": stack["number"], "size": stack["size"], "base": stack["baseRefName"], "position": entry["position"]}
}

func githubSummaryReview(pr object) any {
	decision := strings.ToUpper(str(pr, "reviewDecision"))
	switch decision {
	case "APPROVED":
		return "approved"
	case "CHANGES_REQUESTED":
		return "changes-requested"
	}
	var approved bool
	for _, v := range arrayField(asObject(pr["latestReviews"]), "nodes") {
		review := asObject(v)
		if review["isMinimized"] == true {
			continue
		}
		switch strings.ToUpper(str(review, "state")) {
		case "CHANGES_REQUESTED":
			return "changes-requested"
		case "APPROVED":
			approved = true
		}
	}
	if decision == "REVIEW_REQUIRED" {
		return "review-required"
	}
	if approved {
		return "approved"
	}
	return nil
}

func githubSummaryChecks(pr object) any {
	var passed, pending bool
	for _, v := range arrayField(asObject(pr["commits"]), "nodes") {
		rollup := asObject(asObject(asObject(v)["commit"])["statusCheckRollup"])
		switch strings.ToUpper(str(rollup, "state")) {
		case "FAILURE", "ERROR", "CANCELLED", "STARTUP_FAILURE", "TIMED_OUT":
			return "failing"
		case "ACTION_REQUIRED", "PENDING", "EXPECTED":
			pending = true
		case "SUCCESS":
			passed = true
		}
	}
	if pending {
		return "pending"
	}
	if passed {
		return "passing"
	}
	return nil
}

func samePullSnapshot(a, b object) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	for _, k := range []string{"state", "title", "headBranch", "baseBranch", "isDraft", "updatedAt", "closedAt", "mergedAt", "additions", "deletions", "changedFiles", "reviewDecision", "checksState", "mergeability", "rebaseRequired"} {
		if a[k] != b[k] {
			return false
		}
	}
	first, second := asObject(a["author"]), asObject(b["author"])
	return first["login"] == second["login"] && pullAvatarIdentity(str(first, "avatarUrl")) == pullAvatarIdentity(str(second, "avatarUrl"))
}

func pullAvatarIdentity(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	host := strings.ToLower(u.Hostname())
	if host == "ghe.com" || strings.HasSuffix(host, ".ghe.com") {
		q := u.Query()
		q.Del("token")
		u.RawQuery = q.Encode()
		return u.String()
	}
	return raw
}

func (r githubDiscussionRequest) cachedSummary(ctx context.Context, ref object) (object, error) {
	return r.cachedPullObject(ctx, "summary", "PullRequestSummary", ref, func() (string, error) {
		observed := time.Now().UnixMilli()
		pr, err := r.readActionSummary(ctx, ref["number"])
		if err != nil {
			return "", err
		}
		v := githubSummaryReading(pr, r.route.host)
		v["provider"], v["projectId"], v["repository"], v["observedAt"] = "github", r.route.project["id"], r.route.repository, float64(observed)
		shape := storageContracts.Roots["PullRequestSummary"]
		value, ok := decodeStoredShape(shape, v, "")
		if !ok {
			cause := namedCause("SchemaError", settingShapeError(shape, v, "").Error(), nil)
			return "", &rpcFailure{object{"_tag": "PullRequestOperationError", "operation": "cache", "detail": "Could not encode PR cache data.", "cause": cause}}
		}
		normalized := asObject(value)
		if actor := asObject(normalized["author"]); actor != nil {
			normalized["author"] = json.RawMessage(orderedIdentityJSON(actor, "isBot", "login", "name", "avatarUrl"))
		}
		if stack := asObject(normalized["stack"]); stack != nil {
			normalized["stack"] = json.RawMessage(orderedIdentityJSON(stack, "number", "position", "size", "base"))
		}
		return orderedIdentityJSON(normalized, storageContracts.Nodes[shape].Order...), nil
	})
}
