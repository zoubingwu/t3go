package server

import (
	"context"
	"strconv"
	"time"
)

const viewedBatchSize = 100

// Each caller receives the errors for its own fields, even when its mutation
// shares an HTTP request with changes to another pull request.
type viewedBatchPart struct {
	ctx     context.Context
	toggles []viewedToggle
	result  chan<- error
}

type viewedBatch struct {
	ctx            context.Context
	cancel         context.CancelFunc
	parts          []viewedBatchPart
	count, waiters int
}

func (r githubDiscussionRequest) queueViewed(ctx context.Context, toggles []viewedToggle) error {
	g := &r.server.github
	key := r.providerKey()
	results := make(chan error, 1+(len(toggles)+viewedBatchSize-1)/viewedBatchSize)
	var batches []*viewedBatch
	ctx, stop := context.WithCancel(ctx)
	g.mu.Lock()
	for len(toggles) > 0 {
		b := g.viewedBatches[key]
		if b == nil {
			b = &viewedBatch{}
			b.ctx, b.cancel = context.WithCancel(r.server.ctx)
			if g.viewedBatches == nil {
				g.viewedBatches = make(map[string]*viewedBatch)
			}
			g.viewedBatches[key] = b
			time.AfterFunc(5*time.Millisecond, func() { r.flushViewed(key, b) })
		}
		n := min(len(toggles), viewedBatchSize-b.count)
		b.parts = append(b.parts, viewedBatchPart{ctx, toggles[:n], results})
		b.count += n
		b.waiters++
		batches = append(batches, b)
		if b.count == viewedBatchSize {
			delete(g.viewedBatches, key)
		}
		toggles = toggles[n:]
	}
	g.mu.Unlock()
	defer func() {
		stop()
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, b := range batches {
			b.waiters--
			if b.waiters == 0 {
				if g.viewedBatches[key] == b {
					delete(g.viewedBatches, key)
				}
				b.cancel()
			}
		}
	}()
	for range batches {
		select {
		case err := <-results:
			if err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (r githubDiscussionRequest) flushViewed(key string, b *viewedBatch) {
	g := &r.server.github
	g.mu.Lock()
	if g.viewedBatches[key] == b {
		delete(g.viewedBatches, key)
	}
	g.mu.Unlock()
	defer b.cancel()
	indices := map[viewedToggle]int{}
	var inputs []object
	for _, part := range b.parts {
		if part.ctx.Err() != nil {
			continue
		}
		for _, t := range part.toggles {
			if _, ok := indices[t]; !ok {
				indices[t] = len(inputs)
				inputs = append(inputs, object{"pullRequestId": t.nodeID, "path": t.path, "viewed": t.viewed})
			}
		}
	}
	if len(inputs) == 0 {
		return
	}
	failures := r.writeViewedBatch(b.ctx, inputs)
	for _, part := range b.parts {
		if part.ctx.Err() != nil {
			continue
		}
		var err error
		for _, t := range part.toggles {
			if err = failures[indices[t]]; err != nil {
				break
			}
		}
		part.result <- err
	}
}

func (r githubDiscussionRequest) writeViewedBatch(ctx context.Context, inputs []object) []error {
	const name = "SetFileViewed"
	body := aliasedGraphRequest(name, inputs, "markFileAsViewed", "unmarkFileAsViewed")
	result, f := r.apiRequest(ctx, "", body, githubHTTPOptions{quota: githubQuotaReserve, typedGraphQL: true})
	data := asObject(result["data"])
	if f == nil && result["data"] == nil {
		f = githubBadGraph(name, "data is null or missing without errors")
	}
	var groups [][]any
	if data != nil && len(arrayField(result, "errors")) > 0 {
		groups = graphAliasErrors(result, len(inputs))
	}
	failures := make([]error, len(inputs))
	for i := range inputs {
		prefix := "_" + strconv.Itoa(i) + "_"
		row := object{}
		for _, key := range []string{"markFileAsViewed", "unmarkFileAsViewed"} {
			if v, ok := data[prefix+key]; ok {
				row[key] = v
			}
		}
		failure := f
		if groups != nil {
			failure = githubGraphErrors(groups[i])
		}
		_, failures[i] = r.decodeGraph(name, "setPullRequestFilesViewed", "setFilesViewed", object{"data": row}, failure)
	}
	return failures
}
