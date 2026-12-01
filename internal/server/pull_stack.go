package server

import (
	"context"
	"encoding/json"
	"strings"
)

func stackView(raw object) object {
	if raw == nil {
		return nil
	}
	id := strings.Trim(rawString(raw, "node_id"), jsWhitespace)
	if id == "" {
		id = jsJSON(raw["number"])
	}
	if v := raw["id"]; v != nil {
		if text, ok := v.(string); ok {
			id = text
		} else {
			id = jsJSON(v)
		}
	}
	url := strings.Trim(rawString(raw, "html_url"), jsWhitespace)
	if url == "" {
		url = rawString(raw, "url")
	}
	base, ok := raw["base"].(string)
	if !ok {
		base = rawString(asObject(raw["base"]), "ref")
	}
	layers := []any{}
	for _, v := range arrayField(raw, "pull_requests") {
		row := asObject(v)
		head := asObject(row["head"])
		layer := object{"number": row["number"], "headBranch": head["ref"], "state": stackLayerState(row)}
		if title, ok := row["title"]; ok {
			layer["title"] = title
		}
		if draft, ok := row["draft"]; ok {
			layer["isDraft"] = draft
		}
		if sha, ok := head["sha"]; ok {
			layer["headSha"] = sha
		}
		layers = append(layers, layer)
	}
	return object{"id": id, "number": raw["number"], "url": url, "base": base, "layers": layers}
}

func (r githubDiscussionRequest) pullCacheKey(operation string, input object) string {
	project := str(r.route.project, "id")
	host := strings.ToLower(r.route.host)
	namespace := ""
	if r.pinned != "" {
		namespace = host + ":" + githubTokenScope(r.pinned)
	}
	parts := []string{operation, "github", host, strings.ToLower(r.route.repository), project, rawString(r.route.project, "workspaceRoot"), jsJSON(input["number"]), str(input, "expectedAccountId"), namespace}
	for i, v := range parts {
		parts[i] = starSegment(v)
	}
	return githubTokenScope(strings.Join(parts, ":"))
}

func (r githubDiscussionRequest) stackPayload(ctx context.Context, number any, details bool) (string, error) {
	shape := storageContracts.Roots["PullRequestStack"]

	raw, err := r.stackDetails(ctx, number, details)
	if err != nil {
		return "", err
	}
	if raw == nil {
		return "null", nil
	}
	stack := stackView(raw)
	value, ok := decodeStoredShape(shape, stack, "")
	if !ok {
		cause := namedCause("SchemaError", settingShapeError(shape, stack, "").Error(), nil)
		return "", &rpcFailure{object{"_tag": "PullRequestOperationError", "operation": "cache", "detail": "Could not encode PR cache data.", "cause": cause}}
	}

	normalized := asObject(value)
	layers := arrayField(normalized, "layers")
	order := storageContracts.Nodes[shape].Order
	item := storageContracts.Nodes[storageContracts.Nodes[shape].Fields["layers"]].Item
	for i, layer := range layers {
		layers[i] = json.RawMessage(orderedIdentityJSON(asObject(layer), storageContracts.Nodes[item].Order...))
	}
	return orderedIdentityJSON(normalized, order...), nil
}

func (s *Server) pullStack(ctx context.Context, input object) (any, error) {
	r, err := s.pullRequestReader(ctx, "stack", input)
	if err != nil {
		return nil, err
	}
	return r.cachedStack(ctx, input, true)
}

func (r githubDiscussionRequest) cachedStack(ctx context.Context, input object, details bool) (object, error) {
	operation := "stack:false"
	if details {
		operation = "stack:true"
	}
	return r.cachedPullObject(ctx, operation, "PullRequestStack", input, func() (string, error) { return r.stackPayload(ctx, input["number"], details) })
}

func (r githubDiscussionRequest) cachedPullObject(ctx context.Context, operation, schema string, input object, lookup func() (string, error)) (object, error) {
	project := str(r.route.project, "id")
	payload, err := r.server.cachedPullRead(ctx, r.pullCacheKey(operation, input), "project:"+project, pullRefScope(r.route, input["number"]), lookup)
	if err != nil {
		return nil, err
	}
	var v any
	if json.Unmarshal([]byte(payload), &v) == nil {
		if v == nil && schema == "PullRequestStack" {
			return nil, nil
		}
		if value, ok := decodeStoredShape(storageContracts.Roots[schema], v, ""); ok {
			return asObject(value), nil
		}
	}
	fresh, err := lookup()
	if err != nil {
		return nil, err
	}
	var out object
	err = json.Unmarshal([]byte(fresh), &out)
	return out, err
}
