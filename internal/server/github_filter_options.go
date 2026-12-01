package server

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type filterOptionPage struct {
	items     []object
	truncated bool
}

func (s *Server) pullFilterOptions(ctx context.Context, input object) (object, error) {
	routes, err := s.githubListingProjects(ctx, input)
	if err != nil {
		return nil, err
	}
	kind := str(input, "kind")
	pages := mapPullReads(ctx, routes, func(route githubProjectRoute) filterOptionPage {
		r := githubDiscussionRequest{server: s, operation: "filterOptions", route: route}
		return r.repositoryOptions(ctx, kind, input)
	})
	items, truncated := rankFilterOptions(kind, str(input, "query"), pages)
	result := object{"labels": []any{}, "authors": []any{}, "references": []any{}, "truncated": truncated}
	result[kind] = items
	shape := storageContracts.Roots["PullRequestFilterOptions"]
	if _, ok := decodeStoredShape(shape, result, ""); !ok {
		return nil, fmt.Errorf("Failed to encode response for RPC %q: %w", "pullRequests.filterOptions", settingShapeError(shape, result, "[\"value\"]"))
	}
	return result, ctx.Err()
}

func (r githubDiscussionRequest) repositoryOptions(ctx context.Context, kind string, input object) filterOptionPage {
	vars := r.repositoryVariables()
	if kind == "references" {
		return r.repositoryReferences(ctx, vars, str(input, "query"))
	}
	query, field := "RepositoryLabels", "labels"
	if kind == "authors" {
		query, field = "RepositoryAuthors", "mentionableUsers"
	}
	vars["query"] = input["query"]
	page, err := r.graph(ctx, query, vars)
	if err != nil {
		return filterOptionPage{}
	}
	connection := asObject(asObject(page["repository"])[field])
	out := filterOptionPage{truncated: asObject(connection["pageInfo"])["hasNextPage"] == true}
	for _, v := range arrayField(connection, "nodes") {
		node := asObject(v)
		if kind == "authors" {
			if author := githubActor(node); author != nil {
				out.items = append(out.items, asObject(author))
			}
		} else if name := githubText(node, "name"); name != nil {
			out.items = append(out.items, object{"name": name, "color": githubText(node, "color")})
		}
	}
	return out
}

func (r githubDiscussionRequest) repositoryReferences(ctx context.Context, vars object, query string) filterOptionPage {
	const name = "RepositoryReferences"
	digits := query != "" && strings.Trim(query, "0123456789") == ""
	number, _ := strconv.ParseFloat(query, 64)
	exact := digits && number > 0 && number <= 2147483647
	search := "repo:" + r.route.repository
	if query != "" && !digits {
		escaped := strings.NewReplacer("\\", "\\\\", "\"", "\\\"").Replace(query)
		search += " in:title \"" + escaped + "\""
	}
	vars["q"], vars["exact"], vars["number"] = search+" sort:updated-desc", exact, 0
	if exact {
		vars["number"] = number
	}
	body := object{"operationName": name, "query": storageContracts.GraphDocuments[name], "variables": vars}
	read := func() (object, *githubFailure) {
		return r.apiRequest(ctx, "", body, githubHTTPOptions{quota: githubQuotaReserve, typedGraphQL: true})
	}
	result, failure := read()
	if exact && failure != nil && failure.cause["name"] == "GitHubApiNotFoundError" && len(arrayField(result, "errors")) > 0 {
		vars["number"], vars["exact"] = 0, false
		result, failure = read()
	}
	page, err := r.decodeGraph(name, "searchRepositoryReferences", "searchRepositoryReferences", result, failure)
	if err != nil {
		return filterOptionPage{}
	}
	connection := asObject(page["search"])
	out := filterOptionPage{truncated: asObject(connection["pageInfo"])["hasNextPage"] == true}
	nodes := append([]any{asObject(page["repository"])["issueOrPullRequest"]}, arrayField(connection, "nodes")...)
	for _, v := range nodes {
		node := asObject(v)
		kind, state := "issue", "closed"
		switch node["__typename"] {
		case "Issue":
			if node["issueState"] == "OPEN" {
				state = "open"
			}
		case "PullRequest":
			kind = "change-request"
			switch node["pullRequestState"] {
			case "OPEN":
				state = "open"
			case "MERGED":
				state = "merged"
			}
		default:
			continue
		}
		out.items = append(out.items, object{"kind": kind, "state": state, "reference": "#" + jsJSON(node["number"]), "number": node["number"], "title": node["title"]})
	}
	return out
}

func rankFilterOptions(kind, query string, pages []filterOptionPage) ([]any, bool) {
	type match struct {
		item  object
		key   string
		score int
	}
	var matches []match
	var truncated bool
	seen := make(map[string]bool)
	lower := cases.Lower(language.Und)
	query = lower.String(query)
	for _, page := range pages {
		truncated = truncated || page.truncated
		for _, item := range page.items {
			key := str(item, "name")
			texts := []string{key}
			switch kind {
			case "authors":
				key = str(item, "login")
				texts = []string{key, rawString(item, "name")}
			case "references":
				key = str(item, "reference")
				texts = []string{jsJSON(item["number"]), rawString(item, "title")}
			}
			id := lower.String(key)
			if seen[id] {
				continue
			}
			seen[id] = true
			score := 3
			for _, text := range texts {
				text = lower.String(text)
				switch {
				case query == "" || text == query:
					score = 0
				case strings.HasPrefix(text, query):
					score = min(score, 1)
				case strings.Contains(text, query):
					score = min(score, 2)
				}
			}
			if score < 3 {
				matches = append(matches, match{item, key, score})
			}
		}
	}
	order := collate.New(language.AmericanEnglish, collate.IgnoreCase, collate.IgnoreDiacritics)
	slices.SortStableFunc(matches, func(a, b match) int {
		if diff := cmp.Compare(a.score, b.score); diff != 0 || kind == "references" {
			return diff
		}
		return order.CompareString(a.key, b.key)
	})
	out := make([]any, min(100, len(matches)))
	for i := range out {
		out[i] = matches[i].item
	}
	return out, truncated || len(matches) > 100
}
