package server

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type githubHeadKey struct {
	host, token string
	background  bool
}
type githubHeadInput struct {
	owner, name, branch, state string
	limit                      int
}
type githubHeadCall struct {
	input githubHeadInput
	done  chan struct{}
	prs   []*forgePull
	err   *githubFailure
}
type githubHeadBatch struct {
	calls   map[githubHeadInput]*githubHeadCall
	order   []*githubHeadCall
	waiters int
	ctx     context.Context
	cancel  context.CancelFunc
}

func (s *Server) githubHeadList(ctx context.Context, r githubRepository, token, branch, state string, limit int, background bool) ([]*forgePull, *githubFailure) {
	g := &s.github
	key := githubHeadKey{r.host, token, background}
	input := githubHeadInput{r.owner, r.name, branch, state, limit}
	g.mu.Lock()
	b := g.batches[key]
	if b == nil {
		b = &githubHeadBatch{calls: map[githubHeadInput]*githubHeadCall{}}
		b.ctx, b.cancel = context.WithCancel(s.ctx)
		if g.batches == nil {
			g.batches = map[githubHeadKey]*githubHeadBatch{}
		}
		g.batches[key] = b
		delay := 50 * time.Millisecond
		if background {
			delay = 500 * time.Millisecond
		}
		time.AfterFunc(delay, func() { s.flushGithubHeads(key, b) })
	}
	call := b.calls[input]
	if call == nil {
		call = &githubHeadCall{input: input, done: make(chan struct{})}
		b.calls[input] = call
		b.order = append(b.order, call)
	}
	b.waiters++
	batchLimit := 50
	if background {
		batchLimit = 25
	}
	if len(b.order) >= batchLimit {
		delete(g.batches, key)
	}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		b.waiters--
		if b.waiters == 0 {
			if g.batches[key] == b {
				delete(g.batches, key)
			}
			b.cancel()
		}
	}()
	select {
	case <-call.done:
		return call.prs, call.err
	case <-ctx.Done():
		return nil, githubError("GitHubApiRequestError", "Could not reach GitHub at "+r.host+".")
	}
}

func githubHeadQuery(calls []*githubHeadCall) object {
	var fields, parameters strings.Builder
	vars := object{}
	for i, c := range calls {
		p := fmt.Sprintf("_%d_", i)
		for _, field := range []string{"owner:String!", "name:String!", "head:String!", "states:[PullRequestState!]", "first:Int!"} {
			parameters.WriteString("$" + p + field)
		}
		fields.WriteString(p + "repository:repository(owner:$" + p + "owner name:$" + p + "name){pullRequests(headRefName:$" + p + "head states:$" + p + "states first:$" + p + "first orderBy:{field:CREATED_AT direction:DESC}){nodes{...PullRequestNode}}}")
		states := []string{"OPEN"}
		if c.input.state == "all" {
			states = append(states, "CLOSED", "MERGED")
		}
		vars[p+"owner"], vars[p+"name"], vars[p+"head"], vars[p+"states"], vars[p+"first"] = c.input.owner, c.input.name, c.input.branch, states, c.input.limit
	}
	return object{"operationName": "PullRequestsByHead", "query": "query PullRequestsByHead(" + parameters.String() + "){" + fields.String() + "}" + githubPRFragment, "variables": vars}
}
func (s *Server) flushGithubHeads(key githubHeadKey, b *githubHeadBatch) {
	g := &s.github
	g.mu.Lock()
	if g.batches[key] == b {
		delete(g.batches, key)
	}
	g.mu.Unlock()
	defer b.cancel()
	var result any
	var failure *githubFailure
	if b.ctx.Err() == nil {
		result, failure = s.githubRequest(b.ctx, key.host, key.token, "", githubHeadQuery(b.order))
	}
	resp := asObject(result)
	data := asObject(resp["data"])
	for i, c := range b.order {
		alias := fmt.Sprintf("_%d_repository", i)
		c.err = failure
		if c.err == nil {
			var errs []any
			for _, item := range arrayField(resp, "errors") {
				e := asObject(item)
				path := arrayField(e, "path")
				if len(path) == 0 {
					errs = append(errs, e)
				} else if path[0] == alias {
					p := append([]any{"repository"}, path[1:]...)
					errs = append(errs, object{"message": e["message"], "type": e["type"], "path": p})
				}
			}
			c.err = githubGraphErrors(errs)
		}
		if c.err == nil {
			c.prs, c.err = githubHeadResult(data, alias)
		}
		close(c.done)
	}
}
func githubHeadResult(data object, alias string) ([]*forgePull, *githubFailure) {
	v, ok := data[alias]
	if !ok {
		return nil, githubBadGraph("PullRequestsByHead", "Missing key\n  at [\"repository\"]")
	}
	if v == nil {
		return nil, githubNotFound("The repository could not be read.")
	}
	pr, ok := asObject(v)["pullRequests"]
	if !ok {
		return nil, githubBadGraph("PullRequestsByHead", "Missing key\n  at [\"repository\"][\"pullRequests\"]")
	}
	nodes, ok := asObject(pr)["nodes"]
	if !ok {
		return nil, githubBadGraph("PullRequestsByHead", "Missing key\n  at [\"repository\"][\"pullRequests\"][\"nodes\"]")
	}
	if nodes != nil {
		rows, ok := nodes.([]any)
		if !ok {
			return nil, githubBadGraph("PullRequestsByHead", "Expected array | null\n  at [\"repository\"][\"pullRequests\"][\"nodes\"]")
		}
		var results []*forgePull
		for _, row := range rows {
			if pr := githubValidatedPR(row); pr != nil {
				results = append(results, pr)
			}
		}
		return results, nil
	}
	return nil, nil
}
