package server

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

var actionsJobPath = regexp.MustCompile(`/runs/[0-9]+/jobs?/([0-9]+)(?:[/?#]|$)`)
var legacyJobURL = regexp.MustCompile(`^https://[^/]+/[^/]+/[^/]+/runs/([0-9]+)(?:[/?#]|$)`)

type ciCheck struct {
	name string
	url  any
	job  string
}

func (r githubDiscussionRequest) selectCIChecks(ctx context.Context, number any, named string) ([]ciCheck, error) {
	data, err := r.readChecks(ctx, number)
	if err != nil {
		return nil, err
	}
	var selected []ciCheck
	var names []string
	for _, entry := range arrayField(data, "checks") {
		c := asObject(entry)
		name := rawString(c, "name")
		names = append(names, name)
		if named != "" {
			if !strings.EqualFold(named, name) {
				continue
			}
		} else if c["status"] != "failure" && c["status"] != "cancelled" {
			continue
		}
		url := rawString(c, "url")
		job := actionsJobPath.FindStringSubmatch(url)
		if job == nil {
			job = legacyJobURL.FindStringSubmatch(url)
		}
		check := ciCheck{name: name, url: c["url"]}
		if job != nil {
			check.job = job[1]
		}
		selected = append(selected, check)
	}
	if named != "" && len(selected) == 0 {
		list := strings.Join(names, ", ")
		if list == "" {
			list = "none"
		}
		return nil, &rpcFailure{object{"_tag": "PullRequestOperationError", "operation": r.operation, "detail": "No check is named " + named + ". Checks: " + list + "."}}
	}
	return selected, nil
}

func ciFailure(r githubDiscussionRequest, f *githubFailure) (detail string, err error) {
	if f == nil {
		return "", nil
	}
	switch f.cause["name"] {
	case "GitHubApiNotFoundError", "GitHubApiResponseError":
		return rawString(f.cause, "message"), nil
	}
	return "", githubPROperationError(r.operation, r.detailProvider, f)
}

// Walk backward so a very long log never allocates a slice for every line.
func ciLogTail(text string, lines int) (string, bool) {
	text = strings.TrimSuffix(text, "\n")
	end, units, count := len(text), 0, 1
	for end > 0 {
		r, n := utf8.DecodeLastRuneInString(text[:end])
		if r == '\n' {
			if count >= lines {
				break
			}
			count++
		}
		units++
		if r > 0xffff {
			units++
		}
		if units > 32000 {
			break
		}
		end -= n
	}
	return text[end:], end > 0
}

func (r githubDiscussionRequest) checkLog(ctx context.Context, c ciCheck, lines int, skip bool) (object, error) {
	row := object{"name": c.name, "url": c.url, "log": nil, "truncated": false, "detail": nil}
	if skip {
		row["detail"] = "Not read, to keep the reply short. Ask for this check by name."
		return row, nil
	}
	if c.job == "" {
		row["detail"] = "This check is not a GitHub Actions job, so GitHub holds no log for it."
		return row, nil
	}
	repo := githubRepoPath(r.repositoryVariables())
	raw := githubRawRead{accept: "application/vnd.github+json", limit: 16 << 20}
	read, cancel := context.WithTimeout(ctx, 60*time.Second)
	value, f := r.apiValue(read, repo+"/actions/jobs/"+c.job+"/logs", nil, githubHTTPOptions{raw: &raw, quota: githubQuotaReserve})
	cancel()
	if f != nil {
		detail, err := ciFailure(r, f)
		if err != nil {
			return nil, err
		}
		row["detail"], err = r.missingLog(ctx, repo+"/check-runs/"+c.job, detail)
		return row, err
	}
	text, _ := value.(string)
	tail, truncated := ciLogTail(text, lines)
	row["log"], row["truncated"] = tail, truncated || raw.truncated
	if raw.truncated {
		row["detail"] = "The log is too large; this is from its start."
	}
	return row, nil
}

func (r githubDiscussionRequest) missingLog(ctx context.Context, path, fallback string) (string, error) {
	opts := githubHTTPOptions{quota: githubQuotaReserve}
	check, f := r.apiRequest(ctx, path, nil, opts)
	if f != nil {
		_, err := ciFailure(r, f)
		return fallback, err
	}
	annotations, f := r.apiValue(ctx, path+"/annotations?per_page=50", nil, opts)
	if f != nil {
		_, err := ciFailure(r, f)
		return fallback, err
	}
	items, ok := annotations.([]any)
	if !ok || check == nil {
		return fallback, nil
	}
	headline := "GitHub returned no log for this job"
	if conclusion := rawString(check, "conclusion"); conclusion != "" {
		headline += "; it concluded " + conclusion
	}
	out := []string{headline + "."}
	info := asObject(check["output"])
	for _, k := range []string{"title", "summary"} {
		if v := rawString(info, k); strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	}
	for _, item := range items {
		annotation := asObject(item)
		m, ok := annotation["message"].(string)
		if !ok {
			return fallback, nil
		}
		if level := rawString(annotation, "annotation_level"); level != "" {
			m = level + ": " + m
		}
		if strings.TrimSpace(m) != "" {
			out = append(out, m)
		}
	}
	return strings.Join(out, "\n"), nil
}

func (s *Server) mcpCheckLogs(ctx context.Context, caller mcpCaller, args object) object {
	thread, failure := s.mcpReadForgeThread(ctx, caller)
	if failure != nil {
		return failure
	}
	target, failure := s.mcpLocatedPull(ctx, thread, args)
	if failure != nil {
		return failure
	}
	r := githubDiscussionRequest{server: s, route: target.route, operation: "checkLogs", detailProvider: "getChangeRequestChecks"}
	name := strings.TrimSpace(rawString(args, "check"))
	selected, err := r.selectCIChecks(ctx, target.ref["number"], name)
	if err != nil {
		return mcpPullFailure(err)
	}
	lines := 200
	if n, ok := args["tailLines"].(float64); ok {
		lines = int(n)
	}
	logs := make([]any, 0, len(selected))
	r.detailProvider = "getCheckLogs"
	for i, c := range selected {
		entry, err := r.checkLog(ctx, c, lines, name == "" && i >= 5)
		if err != nil {
			return mcpPullFailure(err)
		}
		logs = append(logs, entry)
	}
	return ciResult("ci_logs", target, logs)
}

func ciResult(tool string, target mcpPullTarget, rows []any) object {
	result := target.identity()
	result["checks"] = rows
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:"+tool], result))
}

const notActionsJob = "This check is not a GitHub Actions job, so GitHub cannot re-run it."
const oneJobRerun = "GitHub re-runs one job of a run at a time. Re-run this one after the other finishes."

func (r githubDiscussionRequest) failedRunSelected(ctx context.Context, root string, ids []string) (bool, error) {
	value, f := r.apiRequest(ctx, root+"/jobs?filter=latest&per_page=100", nil, githubHTTPOptions{quota: githubQuotaReserve})
	if f != nil {
		_, err := ciFailure(r, f)
		return false, err
	}
	jobs := arrayField(value, "jobs")
	total, ok := value["total_count"].(float64)
	if !ok || total > float64(len(jobs)) {
		return false, nil
	}
	failed := map[string]bool{}
	for _, v := range jobs {
		job := asObject(v)
		if slices.Contains([]string{"failure", "cancelled", "timed_out", "startup_failure"}, rawString(job, "conclusion")) {
			failed[jsJSON(job["id"])] = true
		}
	}
	return len(failed) == len(ids) && !slices.ContainsFunc(ids, func(id string) bool { return !failed[id] }), nil
}

func (r githubDiscussionRequest) rerunJobs(ctx context.Context, selected []ciCheck) ([]any, error) {
	root := githubRepoPath(r.repositoryVariables()) + "/actions"
	groups := map[string][]string{}
	var order []string
	details := map[string]string{}
	for _, c := range selected {
		if c.job == "" {
			details[""] = notActionsJob
			continue
		}
		data, f := r.apiRequest(ctx, root+"/jobs/"+c.job, nil, githubHTTPOptions{quota: githubQuotaReserve})
		if f != nil {
			detail, err := ciFailure(r, f)
			if err != nil {
				return nil, err
			}
			details[c.job] = detail
			continue
		}
		run, ok := data["run_id"].(float64)
		if !ok {
			details[c.job] = notActionsJob
			continue
		}
		id := jsJSON(run)
		if _, ok := groups[id]; !ok {
			order = append(order, id)
		}
		groups[id] = append(groups[id], c.job)
	}
	for _, run := range order {
		ids := groups[run]
		runPath := root + "/runs/" + run
		all := false
		if len(ids) > 1 {
			var err error
			all, err = r.failedRunSelected(ctx, runPath, ids)
			if err != nil {
				return nil, err
			}
		}
		path := root + "/jobs/" + ids[0] + "/rerun"
		if all {
			path = runPath + "/rerun-failed-jobs"
		}
		_, f := r.apiRequest(ctx, path, nil, githubHTTPOptions{method: "POST", quota: githubQuotaReserve, statusOnly: true})
		detail, err := ciFailure(r, f)
		if err != nil {
			return nil, err
		}
		for i, id := range ids {
			details[id] = detail
			if !all && i > 0 {
				details[id] = oneJobRerun
			}
		}
	}
	out := make([]any, 0, len(selected))
	for _, c := range selected {
		v := object{"name": c.name, "rerun": true, "detail": nil}
		if detail := details[c.job]; detail != "" {
			v["detail"], v["rerun"] = detail, false
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) mcpRerunChecks(ctx context.Context, thread object, target mcpPullTarget, args object) object {
	r := githubDiscussionRequest{server: s, route: target.route, operation: "rerunChecks", detailProvider: "getChangeRequestChecks"}
	checks, err := r.selectCIChecks(ctx, target.ref["number"], strings.TrimSpace(rawString(args, "check")))
	if err != nil {
		return mcpPullFailure(err)
	}
	if len(checks) == 0 {
		return ciResult("ci_rerun", target, []any{})
	}
	r.detailProvider = "rerunChecks"
	rows, err := r.rerunJobs(ctx, checks)
	s.invalidatePullScope(pullRefScope(target.route, target.ref["number"]))
	s.afterPullMutation()
	if err != nil {
		return mcpPullFailure(err)
	}
	if slices.ContainsFunc(rows, func(v any) bool { return asObject(v)["rerun"] == true }) && hasChecksAnswer(thread) {
		_, err = s.changeThreadSidebar(object{"type": reopenWatchChecks, "commandId": fmt.Sprintf("mcp-ci-rerun-checks:%s:%s", thread["id"], uuid.NewString()), "threadId": thread["id"]})
		if err != nil {
			log.Printf("reopen pull request checks: %v", err)
		}
	}
	return ciResult("ci_rerun", target, rows)
}
