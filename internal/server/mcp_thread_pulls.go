package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf16"
)

type linkedPull struct {
	key                   threadPullKey
	link, snapshot, stack object
	position              string
	sortKey               []uint16
}

type linkedPullLayer struct {
	pull  *linkedPull
	depth int
}

type linkedPullChain struct {
	kind   string
	layers []linkedPullLayer
}

func nativePullChain(members []*linkedPull) linkedPullChain {
	numbers := make(map[float64]bool, len(members))
	for _, p := range members {
		numbers[p.key.number] = true
	}
	var layers []any
	best := -1
	for _, p := range members {
		candidate := arrayField(p.stack, "layers")
		coverage := 0
		for _, v := range candidate {
			if n, ok := asObject(v)["number"].(float64); ok && numbers[n] {
				coverage++
			}
		}
		if coverage > best || coverage == best && len(candidate) > len(layers) {
			best, layers = coverage, candidate
		}
	}
	order := map[float64]int{}
	for i, v := range layers {
		n, _ := asObject(v)["number"].(float64)
		order[n] = i + 1
	}
	position := func(p *linkedPull) int {
		if i := order[p.key.number]; i != 0 {
			return i
		}
		return len(layers) + 1
	}
	slices.SortStableFunc(members, func(a, b *linkedPull) int { return position(a) - position(b) })
	chain := linkedPullChain{kind: "native"}
	for i, p := range members {
		chain.layers = append(chain.layers, linkedPullLayer{p, i})
	}
	return chain
}

type pullBranchIdentity struct{ host, repo, branch string }

func (p *linkedPull) branch(field string) pullBranchIdentity {
	return pullBranchIdentity{p.key.host, p.key.repository, rawString(p.snapshot, field)}
}

func linkedPullChains(pulls []*linkedPull) []linkedPullChain {
	var chains []linkedPullChain
	type nativeGroup struct{ host, repo, id string }
	native := map[nativeGroup][]*linkedPull{}
	var groups []nativeGroup
	placed := map[threadPullKey]bool{}
	for _, p := range pulls {
		if p.stack == nil {
			continue
		}
		group := nativeGroup{p.key.host, p.key.repository, rawString(p.stack, "id")}
		if native[group] == nil {
			groups = append(groups, group)
		}
		native[group] = append(native[group], p)
		placed[p.key] = true
	}
	for _, g := range groups {
		chains = append(chains, nativePullChain(native[g]))
	}

	heads := map[pullBranchIdentity]*linkedPull{}
	var remaining []*linkedPull
	for _, p := range pulls {
		if placed[p.key] {
			continue
		}
		remaining = append(remaining, p)
		if p.snapshot != nil {
			head := p.branch("headBranch")
			if _, exists := heads[head]; exists {
				heads[head] = nil
			} else {
				heads[head] = p
			}
		}
	}
	var roots []*linkedPull
	children := map[threadPullKey][]*linkedPull{}
	for _, p := range remaining {
		parent := heads[p.branch("baseBranch")]
		if p.snapshot == nil || parent == nil || parent == p {
			roots = append(roots, p)
		} else {
			children[parent.key] = append(children[parent.key], p)
		}
	}
	for _, root := range roots {
		chain := linkedPullChain{kind: "derived"}
		pending := []linkedPullLayer{{root, 0}}
		for len(pending) > 0 {
			last := len(pending) - 1
			layer := pending[last]
			pending = pending[:last]
			key := layer.pull.key
			if placed[key] {
				continue
			}
			placed[key] = true
			chain.layers = append(chain.layers, layer)
			for _, child := range slices.Backward(children[key]) {
				pending = append(pending, linkedPullLayer{child, layer.depth + 1})
			}
		}
		if len(chain.layers) > 0 {
			chains = append(chains, chain)
		}
	}
	// Cycles have no root. Their members stay independently visible.
	for _, p := range remaining {
		if !placed[p.key] {
			chains = append(chains, linkedPullChain{"derived", []linkedPullLayer{{p, 0}}})
		}
	}
	return chains
}

func (s *Server) mcpThreadPulls(ctx context.Context, caller mcpCaller, args object) object {
	id := str(args, "threadId")
	if id == "" {
		id = caller.thread
	}
	thread, failure := s.readMcpForgeTargetThread(ctx, caller, id, "Could not list the pull request.")
	if failure != nil {
		return failure
	}
	var visible, page []*linkedPull
	states := arrayField(args, "states")
	cursor := utf16.Encode([]rune(rawString(args, "cursor")))
	for _, v := range arrayField(thread, "pullRequests") {
		if !visiblePullLink(v) {
			continue
		}
		link := asObject(v)
		key := storedPullKey(link)
		position := fmt.Sprintf("%s %s %s %010.0f", rawString(link, "linkedAt"), rawString(link, "host"), rawString(link, "repository"), key.number)
		p := &linkedPull{key: key, link: link, snapshot: asObject(link["snapshot"]), stack: asObject(link["stack"]), position: position, sortKey: utf16.Encode([]rune(position))}
		visible = append(visible, p)
		state := rawString(p.snapshot, "state")
		if state == "" {
			state = "open"
		}
		if (args["states"] == nil || slices.Contains(states, any(state))) && slices.Compare(p.sortKey, cursor) > 0 {
			page = append(page, p)
		}
	}
	slices.SortStableFunc(page, func(a, b *linkedPull) int {
		return slices.Compare(a.sortKey, b.sortKey)
	})
	var next any
	if len(page) > 50 {
		page = page[:50]
		next = page[49].position
	}
	inPage := map[threadPullKey]bool{}
	for _, p := range page {
		inPage[p.key] = true
	}
	stacks := map[threadPullKey]json.RawMessage{}
	chains := []json.RawMessage{}
	for _, chain := range linkedPullChains(visible) {
		matched := false
		numbers := make([]float64, 0, len(chain.layers))
		for _, layer := range chain.layers {
			key := layer.pull.key
			numbers = append(numbers, key.number)
			if inPage[key] {
				matched = true
				if len(chain.layers) > 1 && stacks[key] == nil {
					v := object{"kind": chain.kind, "position": layer.depth + 1, "size": len(chain.layers)}
					stacks[key] = json.RawMessage(orderedIdentityJSON(v, "kind", "position", "size"))
				}
			}
		}
		if matched {
			chains = append(chains, json.RawMessage(orderedIdentityJSON(object{"kind": chain.kind, "numbers": numbers}, "kind", "numbers")))
		}
	}
	rows := make([]json.RawMessage, 0, len(page))
	for _, p := range page {
		row := object{"host": p.key.host, "repository": p.link["repository"], "number": p.key.number, "url": p.link["url"], "source": p.link["source"], "watching": p.link["watch"] != nil, "stack": stacks[p.key]}
		for _, k := range []string{"state", "title", "headBranch", "baseBranch", "isDraft"} {
			row[k] = p.snapshot[k]
		}
		rows = append(rows, json.RawMessage(orderedIdentityJSON(row, strings.Fields("host repository number url source watching state title headBranch baseBranch isDraft stack")...)))
	}
	return mcpToolResult(orderedIdentityJSON(object{"pullRequests": rows, "chains": chains, "nextCursor": next}, "pullRequests", "chains", "nextCursor"))
}
