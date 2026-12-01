package server

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"
)

func aliasedGraphRequest(name string, inputs []object, rootFields ...string) object {
	doc := storageContracts.GraphDocuments[name]
	arguments, selection, _ := strings.Cut(doc, "){")
	header, arguments, _ := strings.Cut(arguments, "(")
	selection = strings.TrimSuffix(selection, "}")
	var params, fields strings.Builder
	vars := object{}
	for i, input := range inputs {
		prefix := "_" + strconv.Itoa(i) + "_"
		params.WriteString(strings.ReplaceAll(arguments, "$", "$"+prefix))
		replacements := []string{"$", "$" + prefix}
		for _, field := range rootFields {
			replacements = append(replacements, field+"(", prefix+field+":"+field+"(")
		}
		fields.WriteString(strings.NewReplacer(replacements...).Replace(selection))
		for k, v := range input {
			vars[prefix+k] = v
		}
	}
	return object{"operationName": name, "query": header + "(" + params.String() + "){" + fields.String() + "}", "variables": vars}
}

func graphAliasErrors(result object, count int, rootFields ...string) [][]any {
	groups := make([][]any, count)
	for _, v := range arrayField(result, "errors") {
		e := asObject(v)
		path := arrayField(e, "path")
		if len(path) == 0 {
			return nil
		}
		field, _ := path[0].(string)
		index, rest, _ := strings.Cut(strings.TrimPrefix(field, "_"), "_")
		n, err := strconv.Atoi(index)
		if err != nil || n < 0 || n >= count || (len(rootFields) != 0 && !slices.Contains(rootFields, rest)) || field != "_"+strconv.Itoa(n)+"_"+rest {
			return nil
		}
		groups[n] = append(groups[n], object{"message": e["message"], "type": e["type"], "path": append([]any{rest}, path[1:]...)})
	}
	return groups
}

type githubSummaryKey struct {
	owner, name string
	number      float64
}

type githubSummaryCall struct {
	input   object
	done    chan struct{}
	row     object
	failure *githubFailure
}

type githubSummaryBatch struct {
	ctx     context.Context
	cancel  context.CancelFunc
	lookups map[githubSummaryKey]*githubSummaryCall
	order   []*githubSummaryCall
	waiters int
}

func (r githubDiscussionRequest) batchedSummary(ctx context.Context, number float64) (object, *githubFailure) {
	g := &r.server.github
	scope := r.providerKey()
	input := r.variables(number)
	input["stacks"] = r.route.host == "github.com"
	key := githubSummaryKey{str(input, "owner"), str(input, "name"), number}
	g.mu.Lock()
	b := g.summaryBatches[scope]
	if b == nil {
		if g.summaryBatches == nil {
			g.summaryBatches = make(map[string]*githubSummaryBatch)
		}
		b = &githubSummaryBatch{lookups: make(map[githubSummaryKey]*githubSummaryCall)}
		b.ctx, b.cancel = context.WithCancel(r.server.ctx)
		g.summaryBatches[scope] = b
		time.AfterFunc(10*time.Millisecond, func() { r.flushSummaries(scope, b) })
	}
	call := b.lookups[key]
	if call == nil {
		call = &githubSummaryCall{input: input, done: make(chan struct{})}
		b.lookups[key] = call
		b.order = append(b.order, call)
	}
	b.waiters++
	if len(b.order) == 25 {
		delete(g.summaryBatches, scope)
	}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		b.waiters--
		if b.waiters == 0 {
			if g.summaryBatches[scope] == b {
				delete(g.summaryBatches, scope)
			}
			b.cancel()
		}
	}()
	select {
	case <-call.done:
		return call.row, call.failure
	case <-ctx.Done():
		return nil, githubError("GitHubApiRequestError", "Could not reach GitHub at "+r.route.host+".")
	}
}

func (r githubDiscussionRequest) flushSummaries(scope string, b *githubSummaryBatch) {
	g := &r.server.github
	g.mu.Lock()
	if g.summaryBatches[scope] == b {
		delete(g.summaryBatches, scope)
	}
	g.mu.Unlock()
	defer b.cancel()
	if b.ctx.Err() != nil {
		for _, call := range b.order {
			call.failure = githubError("GitHubApiRequestError", "Could not reach GitHub at "+r.route.host+".")
			close(call.done)
		}
		return
	}
	const name = "PullRequestSummary"
	inputs := make([]object, len(b.order))
	for i, call := range b.order {
		inputs[i] = call.input
	}
	result, failure := r.apiRequest(b.ctx, "", aliasedGraphRequest(name, inputs, "repository"), githubHTTPOptions{typedGraphQL: true, quota: githubQuotaOrdinary})
	data := asObject(result["data"])
	errs := arrayField(result, "errors")
	var groups [][]any
	if data != nil && len(errs) > 0 {
		groups = graphAliasErrors(result, len(inputs), "repository")
	}
	for i, call := range b.order {
		f, issues := failure, errs
		if groups != nil {
			issues = groups[i]
			f = githubGraphErrors(issues)
		}
		if len(issues) > 0 && f != nil && f.cause["name"] == "GitHubApiResponseError" {
			messages := make([]string, 0, len(issues))
			for _, v := range issues {
				messages = append(messages, rawString(asObject(v), "message"))
			}
			f = githubGraphFailure(name, "ResponseError", strings.Join(messages, "; "))
		}
		row := object{}
		if repo, ok := data["_"+strconv.Itoa(i)+"_repository"]; ok {
			row["repository"] = repo
		}
		call.row, call.failure = object{"data": row}, f
		close(call.done)
	}
}
