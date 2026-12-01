package server

import (
	"context"
	"iter"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

const activityProvider = "getChangeRequestActivity"
const activityPageLimit = 10

func githubNodes(parent object, field string) iter.Seq[object] {
	return func(yield func(object) bool) {
		for _, raw := range arrayField(asObject(parent[field]), "nodes") {
			if node := asObject(raw); node != nil && !yield(node) {
				return
			}
		}
	}
}

type pullConversation struct {
	author           any
	commits, remarks []any
	truncated        bool
}

func activityRemarks(pr object) []any {
	out := []any{}
	for _, field := range []string{"comments", "reviews"} {
		for node := range githubNodes(pr, field) {
			if node["isMinimized"] == true {
				continue
			}
			c := object{"id": node["id"], "kind": "issue-comment", "author": githubActor(asObject(node["author"])), "body": node["body"], "createdAt": node["createdAt"], "editedAt": node["lastEditedAt"], "url": githubText(node, "url"), "path": nil, "reviewState": nil}
			if field == "reviews" {
				state := githubText(node, "state")
				at := githubText(node, "submittedAt")
				verdict := slices.Contains([]string{"APPROVED", "DISMISSED", "CHANGES_REQUESTED"}, strings.ToUpper(str(node, "state")))
				if at == nil || githubText(node, "body") == nil && !verdict {
					continue
				}
				c["kind"], c["createdAt"], c["reviewState"] = "review", at, state
			}
			out = append(out, c)
		}
	}
	return out
}

func activityCommits(pr object, reviews bool) (commits, ids []any) {
	commits = []any{}
	for node := range githubNodes(pr, "commits") {
		c := asObject(node["commit"])
		oid, at := c["oid"], c["committedDate"]
		if reviews {
			oid, at = githubText(c, "oid"), githubText(c, "committedDate")
			if oid == nil || at == nil {
				continue
			}
		} else if n, _ := asObject(c["parents"])["totalCount"].(float64); n <= 1 {
			ids = append(ids, c["id"])
		}
		authors := []any{}
		for a := range githubNodes(c, "authors") {
			name := githubText(a, "name")
			login := githubText(asObject(a["user"]), "login")
			if login == nil {
				login = name
			}
			var avatar any
			if reviews {
				avatar = githubText(a, "avatarUrl")
			} else if login == nil {
				login = githubText(a, "email")
			}
			if login != nil {
				authors = append(authors, object{"login": login, "name": name, "avatarUrl": avatar})
			}
		}
		commits = append(commits, object{"oid": oid, "messageHeadline": c["messageHeadline"], "committedDate": at, "authors": authors})
	}
	return commits, ids
}

func (r githubDiscussionRequest) activityPage(ctx context.Context, vars object, query string) (object, error) {
	data, err := r.graph(ctx, query, vars)
	if err != nil {
		return nil, err
	}
	if asObject(asObject(data["repository"])["pullRequest"]) == nil {
		return nil, githubPROperationError(r.operation, activityProvider, commentNotFound())
	}
	return data, nil
}

func (r githubDiscussionRequest) conversation(ctx context.Context, number any) (pullConversation, error) {
	var result pullConversation
	vars := r.variables(number)
	vars["head"], vars["withComments"], vars["withReviews"] = true, true, true
	vars["commentsAfter"], vars["reviewsAfter"] = nil, nil
	read := func(ctx context.Context) (object, error) {
		data, err := r.activityPage(ctx, vars, "PullRequestActivity")
		pr := asObject(asObject(data["repository"])["pullRequest"])
		if err != nil {
			return nil, err
		}
		result.remarks = append(result.remarks, activityRemarks(pr)...)
		result.truncated = false
		for _, c := range []struct{ field, flag, after string }{{"comments", "withComments", "commentsAfter"}, {"reviews", "withReviews", "reviewsAfter"}} {
			cursor := pageCursor(asObject(pr[c.field]))
			vars[c.after] = nil
			if cursor != "" {
				vars[c.after] = cursor
				result.truncated = true
			}
			vars[c.flag] = vars[c.flag] == true && cursor != ""
		}
		return pr, nil
	}
	first, err := read(ctx)
	if err != nil {
		return result, err
	}
	result.author = githubActor(asObject(first["author"]))
	commits, ids := activityCommits(first, false)
	result.commits = commits
	vars["head"] = false
	err = reviewParallel(ctx, func(ctx context.Context) error {
		for page := 1; page < activityPageLimit && (vars["withComments"] == true || vars["withReviews"] == true); page++ {
			if _, err := read(ctx); err != nil {
				return err
			}
		}
		return nil
	}, func(ctx context.Context) error {
		if len(ids) == 0 {
			return nil
		}
		data, err := r.graph(ctx, "PullRequestCommitStats", object{"ids": ids})
		if err != nil {
			return ctx.Err()
		}
		stats := map[string]object{}
		for _, v := range arrayField(data, "nodes") {
			n := asObject(v)
			if n["__typename"] == "Commit" {
				stats[rawString(n, "oid")] = n
			}
		}
		for _, raw := range commits {
			c := asObject(raw)
			if stat := stats[rawString(c, "oid")]; stat != nil {
				for _, k := range []string{"additions", "deletions"} {
					c[k] = max(float64(0), stat[k].(float64))
				}
			}
		}
		return nil
	})
	return result, err
}

var githubHTMLComment = regexp.MustCompile(`(?s)<!--.*?-->`)

func (t reviewActivity) activityResult(base pullConversation, host string) object {
	commits := base.commits
	if len(t.commits) > 0 {
		stats := map[string]object{}
		for _, raw := range commits {
			c := asObject(raw)
			stats[rawString(c, "oid")] = c
		}
		commits = t.commits
		for _, raw := range commits {
			c := asObject(raw)
			if old := stats[rawString(c, "oid")]; old["additions"] != nil {
				c["additions"], c["deletions"] = old["additions"], old["deletions"]
			}
		}
	}
	for _, raw := range commits {
		for _, author := range arrayField(asObject(raw), "authors") {
			t.avatar(asObject(author), host)
		}
	}
	total := len(base.remarks)
	comments := append([]any{}, base.remarks...)
	for _, v := range t.threads {
		thread := asObject(v)
		total += int(thread["commentCount"].(float64))
		for _, v := range arrayField(thread, "comments") {
			n := asObject(v)
			c := maps.Clone(n)
			delete(c, "reviewUrl")
			c["kind"], c["path"], c["reviewState"] = "review-comment", thread["path"], nil
			comments = append(comments, c)
		}
	}
	for _, v := range comments {
		c := asObject(v)
		t.avatar(asObject(c["author"]), host)
		id := rawString(c, "id")
		if edited := t.edited[id]; edited != "" {
			c["editedAt"] = edited
		}
		if c["reactions"] == nil {
			reactions := t.reactionsByID[id]
			if reactions == nil {
				reactions = []any{}
			}
			c["reactions"] = reactions
		}
		if c["kind"] == "review" && strings.EqualFold(str(c, "reviewState"), "DISMISSED") && t.dismissals[id] != "" && strings.Trim(githubHTMLComment.ReplaceAllString(rawString(c, "body"), ""), jsWhitespace) == "" {
			c["body"] = t.dismissals[id]
		}
	}
	order := collate.New(language.AmericanEnglish)
	slices.SortStableFunc(comments, func(a, b any) int {
		return order.CompareString(rawString(asObject(a), "createdAt"), rawString(asObject(b), "createdAt"))
	})
	t.avatar(asObject(base.author), host)
	return object{"author": base.author, "reviewers": t.reviewers, "comments": comments, "commentCount": float64(total), "commentsTruncated": base.truncated || t.truncated, "reviewThreadsTruncated": t.threadsTruncated, "reviewThreads": t.threads, "commits": commits, "reactions": t.reactions}
}

func (s *Server) pullActivity(ctx context.Context, input object) (object, error) {
	r, err := s.cachedPullReader(ctx, "activity", input)
	if err != nil {
		return nil, err
	}
	r.opened = true
	return r.cachedActivity(ctx, input)
}

func (r githubDiscussionRequest) cachedActivity(ctx context.Context, input object) (object, error) {
	s := r.server
	key, _ := r.memoryCacheKey(input)
	v, err := s.pullRevisions.activities.get(ctx, key, 128, func() (object, time.Duration, error) {
		if _, ok := s.github.quota.providerLease(r.providerKey(), r.opened); !ok {
			return nil, 0, githubPROperationError(r.operation, activityProvider, pausedGitHub(r.route.host))
		}
		var base pullConversation
		var threads reviewActivity
		err := reviewParallel(ctx, func(ctx context.Context) error {
			var e error
			base, e = r.conversation(ctx, input["number"])
			return e
		}, func(ctx context.Context) error {
			var e error
			threads, e = r.reviewActivity(ctx, input["number"])
			if f, ok := e.(*rpcFailure); ok && !isActionReadLimited(f) {
				threads = newReviewActivity()
				threads.truncated, threads.threadsTruncated = true, true
				return nil
			}
			return e
		})
		if err != nil {
			return nil, 0, err
		}
		cache := &s.pullRevisions.summaries
		cache.mu.Lock()
		ttl := pullDetailTTL(cache.held.values[key])
		cache.mu.Unlock()
		return threads.activityResult(base, r.route.host), ttl, nil
	})
	if err != nil {
		return nil, err
	}
	return checkedPullResponse("activity", "PullRequestActivity", v)
}
