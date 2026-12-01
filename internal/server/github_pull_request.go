package server

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

const githubPRFragment = "fragment PullRequestNode on PullRequest{number title url baseRefName headRefName headRefOid state isDraft mergedAt closedAt updatedAt isCrossRepository headRepository{name nameWithOwner}headRepositoryOwner{__typename login}}"
const githubPRByNumber = "query PullRequestByNumber($owner:String!$name:String!$number:Int!){repository(owner:$owner name:$name){pullRequest(number:$number){...PullRequestNode}}}" + githubPRFragment

var githubPRNumber = regexp.MustCompile(`^[1-9][0-9]*$`)
var githubOwnerBranch = regexp.MustCompile(`^([^:/\s]+):(.+)$`)

func githubGraphErrors(errs []any) *githubFailure {
	if len(errs) == 0 {
		return nil
	}
	var messages []string
	missing := true
	for _, item := range errs {
		e := asObject(item)
		msg := rawString(e, "message")
		path := arrayField(e, "path")
		valid := true
		var parts []string
		for i, v := range path {
			parts = append(parts, fmt.Sprint(v))
			if i > 0 {
				if _, n := v.(float64); !n {
					valid = false
				}
			}
		}
		if len(parts) == 2 && parts[0] == "repository" && (parts[1] == "pullRequest" || parts[1] == "issueOrPullRequest") {
			valid = true
		}
		missing = missing && valid && e["type"] == "NOT_FOUND"
		if len(parts) > 0 {
			msg += " (at " + strings.Join(parts, ".") + ")"
		}
		messages = append(messages, msg)
	}
	detail := strings.Join(messages, "; ")
	if missing {
		return &githubFailure{githubNoPR, namedCause("GitHubApiNotFoundError", "GitHub could not find the requested resource, or the credential cannot see it. GitHub said: "+detail, nil)}
	}
	return githubError("GitHubApiResponseError", "GitHub returned an error: "+detail)
}
func githubBadGraph(name, reason string) *githubFailure {
	return githubGraphFailure(name, "DecodeError", reason)
}

func githubGraphFailure(name, phase, reason string) *githubFailure {
	detail := "GitHub returned an invalid pull request."
	if name == "PullRequestsByHead" {
		detail = "GitHub returned an invalid change request list."
	}
	cause := namedCause("effect/graphql/GraphQLClientError/"+phase, reason, nil)
	return &githubFailure{detail, namedCause("~effect/graphql/GraphQLClientError", name+": "+phase+": "+reason, cause)}
}
func githubPRRecord(n object) *forgePull {
	title, link, base, head := str(n, "title"), str(n, "url"), str(n, "baseRefName"), str(n, "headRefName")
	number, _ := n["number"].(float64)
	updated := legacyDate(n["updatedAt"], "")
	if number < 1 || title == "" || link == "" || base == "" || head == "" || updated == "" {
		return nil
	}
	state := strings.ToLower(str(n, "state"))
	if str(n, "mergedAt") != "" || state == "merged" {
		state = "merged"
	} else if state != "closed" {
		state = "open"
	}
	repo := asObject(n["headRepository"])
	project, owner := str(repo, "nameWithOwner"), str(asObject(n["headRepositoryOwner"]), "login")
	if owner == "" && strings.Contains(project, "/") {
		owner, _, _ = strings.Cut(project, "/")
	}
	if project == "" && owner != "" && str(repo, "name") != "" {
		project = owner + "/" + str(repo, "name")
	}
	cross, specified := n["isCrossRepository"].(bool)
	return &forgePull{updated: updated, draft: n["isDraft"] == true, summary: object{"number": number, "title": title, "url": link, "baseBranch": base, "headBranch": head, "state": state}, sha: str(n, "headRefOid"), sourceProject: project, owner: owner, cross: cross, crossSpecified: specified}
}
func githubValidatedPR(v any) *forgePull {
	n, ok := decodeStoredShape(storageContracts.Roots["GitHubPullRequestNode"], v, "")
	if !ok {
		return nil
	}
	return githubPRRecord(asObject(n))
}

func (s *Server) githubPullRequest(ctx context.Context, cwd, ref, remote string) (*forgePull, *githubFailure) {
	r, number, resolveErr := githubPullLocator(ctx, cwd, ref, remote)
	if resolveErr != nil {
		return nil, resolveErr
	}
	var num int64
	if githubPRNumber.MatchString(number) {
		value, _ := strconv.ParseFloat(number, 64)
		var reason string
		switch {
		case !safeInteger(value):
			reason = "Expected an integer"
		case value > 2147483647:
			reason = "Expected a value between -2147483648 and 2147483647"
		}
		if reason != "" {
			return nil, githubGraphFailure("PullRequestByNumber", "EncodeError", reason+"\n  at [\"number\"]")
		}
		num = int64(value)
	}
	token, err := s.githubToken(ctx, r.host)
	if err != nil {
		return nil, err
	}
	if num != 0 {
		return s.githubNumber(ctx, r, token, num)
	}
	for _, state := range []string{"open", "all"} {
		prs, err := s.githubListPRs(ctx, r, token, ref, state, 1, false)
		if err != nil {
			return nil, err
		}
		if len(prs) > 0 {
			return prs[0], nil
		}
	}
	return nil, githubNotFound("No pull request has this head branch.")
}

func (s *Server) githubNumber(ctx context.Context, r githubRepository, token string, num int64) (*forgePull, *githubFailure) {
	body := object{"query": githubPRByNumber, "operationName": "PullRequestByNumber", "variables": object{"owner": r.owner, "name": r.name, "number": num}}
	v, err := s.githubRequest(ctx, r.host, token, "", body)
	if err != nil {
		return nil, err
	}
	response := asObject(v)
	if err := githubGraphErrors(arrayField(response, "errors")); err != nil {
		return nil, err
	}
	shape := storageContracts.Roots["GitHubPullRequestByNumber"]
	decoded, ok := decodeStoredShape(shape, response["data"], "")
	if !ok {
		return nil, githubBadGraph("PullRequestByNumber", strings.TrimSuffix(settingShapeError(shape, response["data"], "").Error(), "\n  at "))
	}
	pr := asObject(asObject(asObject(decoded)["repository"])["pullRequest"])
	if pr == nil {
		return nil, githubNotFound("The pull request does not exist.")
	}
	if result := githubPRRecord(pr); result != nil {
		return result, nil
	}
	return nil, &githubFailure{"GitHub returned an invalid pull request.", namedCause("Error", "Malformed pull request.", nil)}
}

func (s *Server) githubListPRs(ctx context.Context, r githubRepository, token, ref, state string, limit int, background bool) ([]*forgePull, *githubFailure) {
	if !githubOwnerBranch.MatchString(ref) {
		return s.githubHeadList(ctx, r, token, ref, state, limit, background)
	}
	path := "/repos/" + githubURIComponent(r.owner) + "/" + githubURIComponent(r.name) + "/pulls?head=" + strings.NewReplacer("~", "%7E", "%2A", "*").Replace(url.QueryEscape(ref)) + "&state=" + state + "&sort=created&direction=desc&per_page=100"
	v, err := s.githubRequest(ctx, r.host, token, path, nil)
	if err != nil {
		return nil, err
	}
	rows, ok := v.([]any)
	if !ok {
		return nil, githubRestDecode("Expected array")
	}
	var results []*forgePull
	for _, item := range rows {
		if result := githubRestPR(asObject(item)); result != nil && (state == "all" || result.summary["state"] == state) {
			results = append(results, result)
			if len(results) == limit {
				break
			}
		}
	}
	return results, nil
}

func githubRestPR(p object) *forgePull {
	base, head := asObject(p["base"]), asObject(p["head"])
	repo := asObject(head["repo"])
	n := object{
		"number": p["number"], "title": p["title"], "url": p["html_url"],
		"state": strings.ToUpper(rawString(p, "state")), "updatedAt": p["updated_at"],
		"mergedAt": p["merged_at"], "closedAt": p["closed_at"],
		"headRefOid": head["sha"], "headRefName": head["ref"], "baseRefName": base["ref"],
		"isDraft": false, "isCrossRepository": rawString(repo, "full_name") != rawString(asObject(base["repo"]), "full_name"),
		"headRepository": nil, "headRepositoryOwner": nil,
	}
	if _, ok := asObject(base["repo"])["full_name"].(string); !ok {
		return nil
	}
	if _, ok := p["state"].(string); !ok {
		return nil
	}
	if _, ok := head["repo"]; !ok {
		return nil
	}
	if _, ok := p["merged_at"]; !ok {
		return nil
	}
	if _, ok := p["closed_at"]; !ok {
		return nil
	}
	if draft, ok := p["draft"]; ok {
		n["isDraft"] = draft
	}
	if head["repo"] != nil && repo == nil {
		return nil
	}
	if repo != nil {
		owner := asObject(repo["owner"])
		n["headRepository"] = object{"name": repo["name"], "nameWithOwner": repo["full_name"]}
		n["headRepositoryOwner"] = object{"__typename": owner["type"], "login": owner["login"]}
	}
	return githubValidatedPR(n)
}

func githubRestDecode(message string) *githubFailure {
	return &githubFailure{"GitHub returned an invalid change request list.", object{"_id": "Cause", "reasons": []object{{"_tag": "Fail", "error": object{"_tag": "SchemaError", "message": message}}}}}
}

func githubRestErrors(info object) []string {
	var messages []string
	if msg, ok := info["message"]; ok {
		v, ok := msg.(string)
		if !ok {
			return nil
		}
		messages = append(messages, v)
	}
	raw, exists := info["errors"]
	if !exists {
		return messages
	}
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	for _, item := range items {
		if s, ok := item.(string); ok {
			messages = append(messages, s)
			continue
		}
		m := asObject(item)
		if m == nil {
			return nil
		}
		for _, k := range []string{"message", "field", "code"} {
			if v, found := m[k]; found {
				if _, ok := v.(string); !ok {
					return nil
				}
			}
		}
		if msg, ok := m["message"].(string); ok {
			messages = append(messages, msg)
		} else if field, ok := m["field"].(string); ok {
			if code, ok := m["code"].(string); ok {
				messages = append(messages, field+" "+code)
			}
		}
	}
	return messages
}

func githubPullLocator(ctx context.Context, cwd, ref, remote string) (githubRepository, string, *githubFailure) {
	r := githubRepository{}
	number := ref
	if u, err := weburl.Parse(ref); err == nil && (u.Protocol() == "https:" || u.Protocol() == "http:") {
		if m := githubPullPath.FindStringSubmatch(u.Pathname()); m != nil {
			r = githubRepository{strings.ToLower(u.Host()), m[1], m[2]}
			number = m[3]
		}
	}
	if r.host == "" {
		var err *githubFailure
		r, err = githubRepoForCheckout(ctx, cwd, remote)
		if err != nil {
			return r, "", err
		}
	}
	return r, number, nil
}
