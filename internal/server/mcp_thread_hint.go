package server

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

const hostedThreadPrefix = "https://app.t3.codes/threads/"

var hostedThreadPath = regexp.MustCompile(`^([a-zA-Z0-9_%-]+)/([a-zA-Z0-9_%-]+)$`)

func threadHrefIDs(href, environment string) []string {
	var id string
	switch {
	case strings.HasPrefix(href, "t3-thread://v1/"):
		id = strings.TrimPrefix(href, "t3-thread://v1/")
	case strings.HasPrefix(href, "t3-thread://v2/"):
		env, thread, ok := strings.Cut(strings.TrimPrefix(href, "t3-thread://v2/"), "/")
		if !ok || env != environment {
			return nil
		}
		id = thread
	case strings.HasPrefix(href, hostedThreadPrefix):
		m := hostedThreadPath.FindStringSubmatch(strings.TrimPrefix(href, hostedThreadPrefix))
		if m == nil {
			return nil
		}
		env, err := url.PathUnescape(m[1])
		if err != nil || env != environment {
			return nil
		}
		id, err = url.PathUnescape(m[2])
		if err != nil || !utf8.ValidString(id) {
			return nil
		}
	default:
		return nil
	}
	if id == "" {
		return nil
	}
	if decoded, err := url.PathUnescape(id); err == nil && decoded != id && utf8.ValidString(decoded) {
		return []string{id, decoded}
	}
	return []string{id}
}

func threadHintIDs(input, env string) (ids []string, link bool) {
	if !strings.Contains(input, "t3-thread://v") && !strings.Contains(input, hostedThreadPrefix) {
		const prefix = "thread:delegated-task:"
		if part, ok := strings.CutPrefix(input, prefix); ok {
			if encoded := starSegment(part); encoded != part {
				return []string{prefix + encoded}, false
			}
			return nil, false
		}
		return []string{"mcp:" + input}, false
	}
	if candidates := threadHrefIDs(input, env); len(candidates) > 0 {
		return candidates, true
	}
	source := []byte(input)
	doc := findMarkdown.Parser().Parse(text.NewReader(source))
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		var href string
		switch node := n.(type) {
		case *ast.Link:
			href = string(node.Destination)
		case *ast.AutoLink:
			href = string(node.URL(source))
		default:
			return ast.WalkContinue, nil
		}
		for _, id := range threadHrefIDs(href, env) {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		return ast.WalkSkipChildren, nil
	})
	return ids, true
}

func (s *Server) mcpMissingThread(q queryer, id, message string, showLinks bool) object {
	return mcpToolFailure("thread_not_found", s.missingThreadMessage(q, id, message, showLinks))
}

func (s *Server) missingThreadMessage(q queryer, id, message string, showLinks bool) string {
	ids, isLink := threadHintIDs(id, s.id)
	for _, candidate := range ids {
		var found bool
		err := q.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_threads WHERE thread_id=? AND deleted_at IS NULL)", candidate).Scan(&found)
		if err != nil || !found {
			continue
		}
		if isLink {
			return "`" + id + "` is a thread link, not a thread id. Pass `" + candidate + "` instead."
		}
		message += " Did you mean `" + candidate + "`?"
		break
	}
	if showLinks {
		message += " Thread ids belong to one environment: for a thread on a linked one, find it with `t3_environment_links` and pass its `environmentId` to a tool that takes one."
	}
	return message
}
