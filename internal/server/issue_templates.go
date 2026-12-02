package server

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

func (s *Server) issueTemplates(ctx context.Context, in object) (object, error) {
	const method, op = "templates", "listTemplates"
	r, _, err := s.issueRoute(ctx, in)
	if err != nil {
		return nil, err
	}
	if !validIssueRepository(r.route.repository) {
		return nil, issueTrackerError(method, op, "failed", "A repository was named that GitHub cannot address.", nil, 0)
	}
	var retry float64
	result, f := r.issueGraphRead(ctx, "IssueTemplates", r.repositoryVariables(), githubHTTPOptions{quota: githubQuotaOrdinary, retryAt: &retry})
	if f != nil {
		return nil, issueGitHubError(method, op, f, retry)
	}
	repo := asObject(result["repository"])
	if repo == nil {
		return nil, missingGitHubIssue(method, op)
	}
	out, err := githubIssueTemplates(repo)
	if err != nil {
		return nil, err
	}
	shape := storageContracts.Roots["IssueTemplateList"]
	if v, ok := decodeStoredShape(shape, out, ""); ok {
		return asObject(v), nil
	}
	return nil, fmt.Errorf("Failed to encode response for RPC %q: %w", "issues.templates", settingShapeError(shape, out, "[\"value\"]"))
}

func githubIssueTemplates(repo object) (object, error) {
	templates := []any{}
	order := map[string]int{}
	put := func(key string, t object) {
		if i, ok := order[key]; ok {
			templates[i] = t
			return
		}
		order[key] = len(templates)
		templates = append(templates, t)
	}
	for _, raw := range arrayField(repo, "issueTemplates") {
		t := asObject(raw)
		if str(t, "filename") == "" {
			continue
		}
		labels, users := []any{}, []any{}
		for _, v := range arrayField(asObject(t["labels"]), "nodes") {
			if n := asObject(v)["name"]; n != nil {
				labels = append(labels, n)
			}
		}
		for _, v := range arrayField(asObject(t["assignees"]), "nodes") {
			if n := asObject(v)["login"]; n != nil {
				users = append(users, n)
			}
		}
		name := rawString(t, "filename")
		put(name[strings.LastIndex(name, "/")+1:], object{"key": name, "name": t["name"], "about": rawString(t, "about"), "title": rawString(t, "title"), "body": rawString(t, "body"), "labels": labels, "assignees": users})
	}
	blank := true
	dir := asObject(repo["templateDirectory"])
	if dir["__typename"] == "Tree" {
		for _, v := range arrayField(dir, "entries") {
			entry := asObject(v)
			name := rawString(entry, "name")
			ext := strings.ToLower(path.Ext(name))
			if ext != ".yaml" && ext != ".yml" {
				continue
			}
			blob := asObject(entry["object"])
			text, ok := blob["text"].(string)
			if !ok || blob["__typename"] != "Blob" || blob["isTruncated"] == true {
				return nil, issueTrackerError("templates", "listTemplates", "failed", "GitHub returned incomplete issue template contents.", nil, 0)
			}
			config := strings.EqualFold(name, "config"+ext)
			form, cause := decodeIssueTemplate(text, config)
			if cause != nil {
				if config {
					return nil, issueTrackerError("templates", "listTemplates", "failed", "The repository has an unreadable issue template or configuration.", cause, 0)
				}
				continue
			}
			if config {
				blank = form["blank_issues_enabled"] != false
				continue
			}
			fields := []string{}
			for _, node := range arrayField(form, "body") {
				if field := issueFieldMarkdown(asObject(node)); field != "" {
					fields = append(fields, field)
				}
			}
			put(name, object{"key": name, "name": form["name"], "about": form["description"], "title": rawString(form, "title"), "labels": issueFormNames(form["labels"]), "assignees": issueFormNames(form["assignees"]), "body": strings.Join(fields, "\n\n")})
		}
	}
	return object{"blankIssuesEnabled": blank, "templates": templates}, nil
}

func decodeIssueTemplate(text string, config bool) (object, object) {
	var v any
	if err := yaml.Unmarshal([]byte(text), &v); err != nil {
		return nil, namedCause("YAMLParseError", err.Error(), nil)
	}
	// The contract decoder consumes JSON values, including numeric dropdown indices.
	b, err := json.Marshal(v)
	if err == nil {
		err = json.Unmarshal(b, &v)
	}
	if err != nil {
		return nil, namedCause("YAMLParseError", err.Error(), nil)
	}
	schema := "GitHubIssueForm"
	if config {
		schema = "GitHubIssueTemplateConfig"
		if v == nil {
			v = object{}
		}
	}
	shape := storageContracts.Roots[schema]
	if decoded, ok := decodeStoredShape(shape, v, ""); ok {
		return asObject(decoded), nil
	}
	return nil, namedCause("SchemaError", strings.TrimSuffix((shapeErrorFormat{undefinedLabel: "undefined"}).failure(shape, v, "").Error(), "\n  at "), nil)
}

func issueFormNames(v any) []any {
	out := []any{}
	if text, ok := v.(string); ok {
		for n := range strings.SplitSeq(text, ",") {
			if s := strings.Trim(n, jsWhitespace); s != "" {
				out = append(out, s)
			}
		}
	} else if a, ok := v.([]any); ok {
		for _, n := range a {
			if s := strings.Trim(n.(string), jsWhitespace); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}
func issueFieldMarkdown(f object) string {
	a, val := asObject(f["attributes"]), asObject(f["validations"])
	if f["type"] == "markdown" {
		return rawString(a, "value")
	}
	label, ok := a["label"].(string)
	if !ok {
		if label, ok = f["id"].(string); !ok {
			label = rawString(f, "type")
		}
	}
	sections := []string{"### " + label, rawString(a, "description")}
	if val["required"] == true {
		sections = append(sections, "Required.")
	}
	if example := rawString(a, "placeholder"); example != "" {
		sections = append(sections, "Example:\n> "+strings.ReplaceAll(strings.Trim(example, jsWhitespace), "\n", "\n> "))
	}
	if format := rawString(a, "render"); format != "" {
		sections = append(sections, "Format: "+format)
	}
	if accept := rawString(val, "accept"); accept != "" {
		sections = append(sections, "Accepted files: "+accept)
	}
	if f["type"] == "checkboxes" || f["type"] == "dropdown" {
		defaults := arrayField(a, "default")
		if n, ok := a["default"].(float64); ok {
			defaults = []any{n}
		}
		if f["type"] == "dropdown" {
			choose := "Choose one:"
			if a["multiple"] == true {
				choose = "Choose one or more:"
			}
			sections = append(sections, choose)
		}
		options := []string{}
		for i, o := range arrayField(a, "options") {
			label, ok := o.(string)
			if !ok {
				label = rawString(asObject(o), "label")
			}
			if f["type"] == "checkboxes" {
				if asObject(o)["required"] == true {
					label += " (required)"
				}
				label = "[ ] " + label
			} else if slices.Contains(defaults, any(float64(i))) {
				label += " (default)"
			}
			options = append(options, "- "+label)
		}
		sections = append(sections, strings.Join(options, "\n"))
	}
	sections = append(sections, rawString(a, "value"))
	return strings.Join(slices.DeleteFunc(sections, func(s string) bool { return s == "" }), "\n\n")
}
