package server

import (
	"context"
	"slices"
	"strings"
)

// GitHub can repeat a node across the repository and the pull request. The
// client keeps the first position while showing the last value for each key.
type pullCandidateList struct {
	rows  []object
	index map[string]int
}

func (l *pullCandidateList) put(key string, row object) {
	if i, ok := l.index[key]; ok {
		l.rows[i] = row
		return
	}
	if l.index == nil {
		l.index = make(map[string]int)
	}
	l.index[key] = len(l.rows)
	l.rows = append(l.rows, row)
}

func candidateField(row object, key string) any {
	if text := strings.Trim(rawString(row, key), jsWhitespace); text != "" {
		return text
	}
	return nil
}

func labelCandidates(repo object) object {
	pr := asObject(repo["pullRequest"])
	var applied, available pullCandidateList
	for _, n := range arrayField(asObject(pr["labels"]), "nodes") {
		if name, ok := candidateField(asObject(n), "name").(string); ok {
			applied.put(name, object{"name": name, "color": nil, "description": nil, "isApplied": true})
		}
	}
	labels := asObject(repo["labels"])
	for _, n := range arrayField(labels, "nodes") {
		node := asObject(n)
		if name, ok := candidateField(node, "name").(string); ok {
			_, active := applied.index[name]
			available.put(name, object{"name": name, "color": candidateField(node, "color"), "description": candidateField(node, "description"), "isApplied": active})
		}
	}
	rows := make([]object, 0, len(applied.rows)+len(available.rows))
	for _, row := range applied.rows {
		if _, found := available.index[rawString(row, "name")]; !found {
			rows = append(rows, row)
		}
	}
	return object{"candidates": append(rows, available.rows...), "truncated": asObject(labels["pageInfo"])["hasNextPage"] == true}
}

func reviewerCandidates(repo object, filtered bool) object {
	pr := asObject(repo["pullRequest"])
	author := candidateField(asObject(pr["author"]), "login")
	list := pullCandidateList{rows: []object{}}
	for _, n := range arrayField(asObject(pr["reviewRequests"]), "nodes") {
		raw := asObject(asObject(n)["requestedReviewer"])
		id, kind := candidateField(raw, "login"), "user"
		login, name, avatar := id, candidateField(raw, "name"), candidateField(raw, "avatarUrl")
		if slug := candidateField(raw, "slug"); slug != nil {
			id, kind = slug, "team"
			login = candidateField(raw, "combinedSlug")
			if login == nil {
				login = slug
			}
			name, avatar = candidateField(raw, "teamName"), candidateField(raw, "teamAvatarUrl")
		}
		if key, ok := id.(string); ok {
			list.put(kind+" "+key, object{"kind": kind, "id": id, "login": login, "name": name, "avatarUrl": avatar, "isRequested": true})
		}
	}
	users := asObject(repo["assignableUsers"])
	matches := make(map[string]bool)
	for _, n := range arrayField(users, "nodes") {
		row := asObject(n)
		login, ok := candidateField(row, "login").(string)
		if !ok {
			continue
		}
		matches[login] = true
		if _, requested := list.index["user "+login]; !requested && login != author {
			list.put("user "+login, object{"kind": "user", "id": login, "login": login, "name": candidateField(row, "name"), "avatarUrl": candidateField(row, "avatarUrl"), "isRequested": false})
		}
	}
	if filtered {
		list.rows = slices.DeleteFunc(list.rows, func(row object) bool { return row["kind"] != "user" || !matches[rawString(row, "id")] })
	}
	return object{"candidates": list.rows, "truncated": asObject(users["pageInfo"])["hasNextPage"] == true}
}

func (r githubDiscussionRequest) checkCandidatePermission(ctx context.Context, ref object) error {
	repo, err := r.viewerRepository(ctx, ref)
	if err != nil || githubWritePermission(repo["viewerPermission"]) {
		return err
	}
	if r.operation == "setLabels" || r.operation == "labelCandidates" {
		if strings.EqualFold(str(repo, "viewerPermission"), "TRIAGE") {
			return nil
		}
		return r.refused("You need triage access on this repository to change its labels.")
	}
	return r.refused("You need write access on this repository to ask for a review.")
}

func (s *Server) pullCandidates(ctx context.Context, operation string, p object) (object, error) {
	r, err := s.pullRequestReader(ctx, operation, p)
	if err != nil {
		return nil, err
	}
	ref := r.variables(p["number"])
	if err := r.checkCandidatePermission(ctx, ref); err != nil {
		return nil, err
	}
	name := "LabelCandidates"
	if operation == "reviewerCandidates" {
		name = "ReviewerCandidates"
		ref["query"] = p["query"]
	}
	data, err := r.graph(ctx, name, ref)
	if err != nil {
		return nil, err
	}
	repo := asObject(data["repository"])
	if repo == nil {
		return nil, githubPROperationError(operation, "list"+name, commentNotFound())
	}
	if name == "ReviewerCandidates" {
		return reviewerCandidates(repo, str(p, "query") != ""), nil
	}
	return labelCandidates(repo), nil
}

func (r githubDiscussionRequest) changeCandidates(ctx context.Context, ref, p object) error {
	if err := r.checkCandidatePermission(ctx, ref); err != nil {
		return err
	}
	providerOp := r.operation
	write := func(method, path string, body object) error {
		_, f := r.apiRequest(ctx, path, body, githubHTTPOptions{method: method, quota: githubQuotaReserve, statusOnly: true})
		if f != nil {
			return githubPROperationError(r.operation, providerOp, f)
		}
		return nil
	}
	number := jsJSON(ref["number"])
	if r.operation == "requestReviewers" {
		providerOp = "setReviewerRequest"
		users, teams := []string{}, []string{}
		for _, entry := range arrayField(p, "reviewers") {
			reviewer := asObject(entry)
			if reviewer["kind"] == "team" {
				teams = append(teams, rawString(reviewer, "id"))
			} else {
				users = append(users, rawString(reviewer, "id"))
			}
		}
		method := "POST"
		if p["requested"] != true {
			method = "DELETE"
		}
		return write(method, githubRepoPath(ref)+"/pulls/"+number+"/requested_reviewers", object{"reviewers": users, "team_reviewers": teams})
	}
	base := githubRepoPath(ref) + "/issues/" + number + "/labels"
	if p["applied"] == true {
		return write("POST", base, object{"labels": p["labels"]})
	}
	for _, label := range arrayField(p, "labels") {
		if err := write("DELETE", base+"/"+githubURIComponent(label.(string)), nil); err != nil {
			return err
		}
	}
	return nil
}
