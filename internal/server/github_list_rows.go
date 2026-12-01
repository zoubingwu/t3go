package server

import (
	"slices"
	"strconv"
	"strings"
)

type pullListQuery struct {
	state, involvement, viewer, text string
	filters                          object
	limit                            int
}

func (q pullListQuery) author() string {
	a := str(q.filters, "author")
	if strings.EqualFold(a, "me") || strings.EqualFold(a, "@me") {
		return q.viewer
	}
	return a
}

func (q pullListQuery) search(repos []string, before string) string {
	parts := []string{"is:pr"}
	switch q.state {
	case "open":
		parts = append(parts, "is:open")
	case "closed":
		parts = append(parts, "is:closed", "is:unmerged")
	case "merged":
		parts = append(parts, "is:merged")
	}
	switch q.involvement {
	case "authored":
		parts = append(parts, "author:"+q.viewer)
	case "reviewing":
		parts = append(parts, "review-requested:"+q.viewer)
	}
	if q.text != "" {
		parts = append(parts, `"`+strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(q.text)+`"`)
	}
	if before != "" {
		parts = append(parts, "updated:<="+before)
	}
	quote := func(v any) string {
		return `"` + strings.Trim(strings.ReplaceAll(v.(string), `"`, ""), jsWhitespace) + `"`
	}
	for _, group := range arrayField(q.filters, "labels") {
		var options []string
		for _, label := range group.([]any) {
			options = append(options, quote(label))
		}
		if len(options) > 0 {
			parts = append(parts, "label:"+strings.Join(options, ","))
		}
	}
	for _, label := range arrayField(q.filters, "excludedLabels") {
		parts = append(parts, "-label:"+quote(label))
	}
	if a := q.author(); a != "" {
		parts = append(parts, "author:"+quote(a))
	}
	if v := str(q.filters, "draft"); v != "" {
		parts = append(parts, "draft:"+strconv.FormatBool(v == "only"))
	}
	if v := str(q.filters, "review"); v != "" {
		qualifier := map[string]string{"approved": "approved", "changes-requested": "changes_requested", "review-required": "required", "none": "none"}
		parts = append(parts, "review:"+qualifier[v])
	}
	if v := str(q.filters, "checks"); v != "" {
		status := "failure"
		if v == "passing" {
			status = "success"
		}
		parts = append(parts, "status:"+status)
	}
	parts = append(parts, "sort:updated-desc")
	for _, repo := range repos {
		if !githubSummaryRepository.MatchString(repo) {
			return ""
		}
		parts = append(parts, "repo:"+repo)
	}
	return strings.Join(parts, " ")
}

type githubListRow struct {
	repository string
	entry      object
	reviewers  []string
	team       bool
}

func decodeGithubListRow(host string, raw any) (githubListRow, bool) {
	v, ok := decodeStoredShape(storageContracts.Roots["GitHubPullRequestRow"], raw, "")
	if !ok {
		return githubListRow{}, false
	}
	node := asObject(v)
	fields := githubSummaryReading(node, host)
	entry := object{"createdAt": node["createdAt"], "labels": []any{}}
	for _, key := range []string{"number", "title", "url", "headBranch", "baseBranch", "state", "author", "isDraft", "updatedAt", "mergeability", "stack", "reviewDecision", "checksState", "additions", "deletions"} {
		if val := fields[key]; val != nil {
			entry[key] = val
		}
	}
	for _, key := range []string{"additions", "deletions"} {
		if entry[key] == nil {
			entry[key] = float64(0)
		}
	}
	if entry["author"] == nil {
		entry["author"] = nil
	}
	for _, v := range arrayField(asObject(node["labels"]), "nodes") {
		l := asObject(v)
		if name := githubText(l, "name"); name != nil {
			entry["labels"] = append(entry["labels"].([]any), object{"name": name, "color": githubText(l, "color"), "description": githubText(l, "description")})
		}
	}
	row := githubListRow{repository: str(asObject(node["repository"]), "nameWithOwner"), entry: entry}
	for _, v := range arrayField(asObject(node["reviewRequests"]), "nodes") {
		reviewer := asObject(asObject(v)["requestedReviewer"])
		if login := str(reviewer, "login"); login != "" {
			row.reviewers = append(row.reviewers, login)
		} else if str(reviewer, "slug") != "" {
			row.team = true
		}
	}
	return row, true
}

func (row githubListRow) requested(viewer string) bool {
	return slices.ContainsFunc(row.reviewers, func(login string) bool { return strings.EqualFold(login, viewer) })
}

func (q pullListQuery) matches(row githubListRow, listing bool) bool {
	e, f := row.entry, q.filters
	login := str(asObject(e["author"]), "login")
	if listing {
		if q.state != "all" && q.state != e["state"] {
			return false
		}
		if q.involvement == "authored" && !strings.EqualFold(login, q.viewer) {
			return false
		}
		if q.involvement == "reviewing" && !row.team && !row.requested(q.viewer) {
			return false
		}
	}
	if f == nil {
		return true
	}
	if author := q.author(); author != "" && !strings.EqualFold(author, login) {
		return false
	}
	if draft := str(f, "draft"); draft != "" && (draft == "only") != (e["isDraft"] == true) {
		return false
	}
	if review := str(f, "review"); review != "" && !(review == "none" && e["reviewDecision"] == nil) && review != e["reviewDecision"] {
		return false
	}
	if checks := str(f, "checks"); checks != "" && checks != e["checksState"] {
		return false
	}
	holds := func(label any) bool {
		return slices.ContainsFunc(arrayField(e, "labels"), func(v any) bool { return strings.EqualFold(str(asObject(v), "name"), label.(string)) })
	}
	for _, group := range arrayField(f, "labels") {
		if !slices.ContainsFunc(group.([]any), holds) {
			return false
		}
	}
	return !slices.ContainsFunc(arrayField(f, "excludedLabels"), holds)
}
