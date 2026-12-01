package server

import (
	"context"
	"strings"
)

type reviewActivity struct {
	threads, reviewers, reactions, commits []any
	truncated, threadsTruncated            bool
	avatars, edited, dismissals            map[string]string
	bots                                   map[string]bool
	reactionsByID                          map[string][]any
}

func newReviewActivity() reviewActivity {
	return reviewActivity{
		threads: []any{}, reviewers: []any{}, reactions: []any{},
		avatars: map[string]string{}, bots: map[string]bool{}, edited: map[string]string{}, dismissals: map[string]string{}, reactionsByID: map[string][]any{},
	}
}

func (t *reviewActivity) noteActor(raw object) {
	login := str(raw, "login")
	if login == "" {
		return
	}
	if url := str(raw, "avatarUrl"); url != "" {
		t.avatars[login] = url
	}
	if raw["__typename"] == "Bot" {
		t.bots[login] = true
	}
}

func (t reviewActivity) avatar(actor object, host string) {
	if actor == nil {
		return
	}
	login := rawString(actor, "login")
	if t.bots[login] {
		actor["isBot"] = true
	}
	if actor["avatarUrl"] != nil {
		return
	}
	if url := t.avatars[login]; url != "" {
		actor["avatarUrl"] = url
	} else if githubProfileLogin.MatchString(login) {
		actor["avatarUrl"] = "https://" + host + "/" + login + ".png?size=80"
	}
}

func (t *reviewActivity) recordDismissals(pr object, field string) string {
	for node := range githubNodes(pr, field) {
		id := str(asObject(node["review"]), "id")
		if msg := str(node, "dismissalMessage"); id != "" && msg != "" {
			t.dismissals[id] = msg
		}
	}
	return pageCursor(asObject(pr[field]))
}

func (t *reviewActivity) recordOverview(pr object, viewer string) {
	t.noteActor(asObject(pr["author"]))
	t.reactions = githubReactions(pr, viewer)
	for _, field := range []string{"comments", "reviews"} {
		for n := range githubNodes(pr, field) {
			t.noteActor(asObject(n["author"]))
			id := str(n, "id")
			if id == "" {
				continue
			}
			if at := str(n, "lastEditedAt"); at != "" {
				t.edited[id] = at
			}
			if v := githubReactions(n, viewer); len(v) > 0 {
				t.reactionsByID[id] = v
			}
		}
	}
	seen := map[string]bool{}
	for _, field := range []string{"reviewRequests", "latestReviews"} {
		for n := range githubNodes(pr, field) {
			raw := asObject(n["requestedReviewer"])
			if field == "latestReviews" {
				if n["isMinimized"] == true {
					continue
				}
				raw = asObject(n["author"])
			}
			t.noteActor(raw)
			actor := asObject(githubActor(raw))
			if actor == nil {
				if login := githubText(raw, "combinedSlug"); login != nil {
					actor = object{"login": login, "name": githubText(raw, "teamName"), "avatarUrl": githubText(raw, "teamAvatarUrl")}
				}
			}
			login := str(actor, "login")
			if login != "" && !seen[login] {
				seen[login] = true
				t.reviewers = append(t.reviewers, actor)
			}
		}
	}
	t.commits, _ = activityCommits(pr, true)
}

func (t *reviewActivity) recordThreads(pr object, viewer string) string {
	for n := range githubNodes(pr, "reviewThreads") {
		conn := asObject(n["comments"])
		comments := []any{}
		hidden := 0
		for raw := range githubNodes(n, "comments") {
			t.noteActor(asObject(raw["author"]))
			if raw["isMinimized"] == true {
				hidden++
				continue
			}
			comments = append(comments, githubThreadComment(raw, viewer))
		}
		path, id := str(n, "path"), str(n, "id")
		if path == "" || id == "" || len(comments) == 0 {
			continue
		}
		thread := object{"id": id, "path": path, "line": nil, "side": "right", "comments": comments, "commentCount": conn["totalCount"].(float64) - float64(hidden), "isResolved": n["isResolved"], "isOutdated": n["isOutdated"]}
		if line, ok := n["line"].(float64); ok && line > 0 {
			thread["line"] = line
		}
		if strings.EqualFold(str(n, "diffSide"), "LEFT") {
			thread["side"] = "left"
		}
		if after := pageCursor(conn); after != "" {
			t.truncated = true
			thread["nextCommentsCursor"] = after
		}
		t.threads = append(t.threads, thread)
	}
	return pageCursor(asObject(pr["reviewThreads"]))
}

func (r githubDiscussionRequest) reviewActivity(ctx context.Context, number any) (reviewActivity, error) {
	t := newReviewActivity()
	vars := r.variables(number)
	vars["requestedReviewers"] = 50
	first, err := r.readRequestedReviewers(ctx, vars, "ReviewThreads", "listReviewThreadComments", activityProvider)
	if err != nil {
		return t, err
	}
	pr := asObject(asObject(first["repository"])["pullRequest"])
	if pr == nil {
		return t, githubPROperationError(r.operation, activityProvider, commentNotFound())
	}
	viewer := strings.ToLower(str(asObject(first["viewer"]), "login"))
	t.recordOverview(pr, viewer)
	dismissal := t.recordDismissals(pr, "reviewDismissals")
	next := t.recordThreads(pr, viewer)
	vars = r.variables(number)
	for page := 1; next != "" && page < activityPageLimit; page++ {
		vars["after"] = next
		data, err := r.activityPage(ctx, vars, "ReviewThreadPages")
		if err != nil {
			return t, err
		}
		next = t.recordThreads(asObject(asObject(data["repository"])["pullRequest"]), strings.ToLower(str(asObject(data["viewer"]), "login")))
	}
	t.threadsTruncated = next != ""
	t.truncated = t.truncated || t.threadsTruncated
	seen := map[string]bool{}
	for dismissal != "" && !seen[dismissal] && len(seen) < activityPageLimit {
		seen[dismissal] = true
		vars["after"] = dismissal
		data, err := r.activityPage(ctx, vars, "ReviewDismissals")
		if err != nil {
			return t, err
		}
		dismissal = t.recordDismissals(asObject(asObject(data["repository"])["pullRequest"]), "timelineItems")
	}
	return t, nil
}
