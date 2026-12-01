package server

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Nested optional MCP parameters accept null and disappear from forwarded calls.
func mcpReviewCommentArgs(v any) ([]any, []string) {
	rows, ok := v.([]any)
	if !ok {
		return nil, []string{"Expected array | null\n  at [\"comments\"]"}
	}
	shape := storageContracts.Nodes[storageContracts.Roots["McpReviewLineComment"]]
	var issues []string
	result := make([]any, 0, len(rows))
	for i, raw := range rows {
		at := fmt.Sprintf("[\"comments\"][%d]", i)
		row := asObject(raw)
		if row == nil {
			issues = append(issues, "Expected object\n  at "+at)
			continue
		}
		normalized := object{}
		for _, key := range shape.Order {
			v, present := row[key]
			field := settingPath(at, key)
			required := slices.Contains(shape.Required, key)
			if !present {
				if required {
					issues = append(issues, "Missing key\n  at "+field)
				}
				continue
			}
			if !required && v == nil {
				continue
			}
			id := shape.Fields[key]
			value, valid := decodeStoredShape(id, v, key)
			if valid {
				normalized[key] = value
				continue
			}
			msg := settingShapeError(id, v, field).Error()
			if !required {
				_, numeric := v.(float64)
				_, text := v.(string)
				if (key == "startLine" && !numeric) || (key == "side" && !text) {
					msg = strings.Replace(msg, "\n", " | null\n", 1)
				}
			}
			issues = append(issues, msg)
		}
		result = append(result, normalized)
	}
	if len(issues) == 0 && len(rows) > 50 {
		issues = append(issues, "Expected a value with a length of at most 50\n  at [\"comments\"]")
	}
	return result, issues
}

var reviewHunkHeader = regexp.MustCompile(`^@@ -([0-9]+)(?:,[0-9]+)? \+([0-9]+)(?:,[0-9]+)? @@`)

type reviewPatchLine struct {
	path string
	line float64
	old  bool
}

func reviewHeaderPath(header, prefix string) (string, bool) {
	path, _, _ := strings.Cut(header[4:], "\t")
	if strings.HasPrefix(path, "\"") {
		path = unquotePatchPath(path)
	}
	return strings.CutPrefix(path, prefix)
}

// Scan each diff page once, retaining only the line positions the review asks for.
func findReviewPositions(patch string, positions map[reviewPatchLine]object) {
	var oldPath, path string
	var base, head float64
	inHunk := false
	record := func(n float64, old bool, kind string) {
		key := reviewPatchLine{path, n, old}
		if filled, wanted := positions[key]; !wanted || filled != nil {
			return
		}
		pos := object{"kind": kind}
		if kind != "added" {
			pos["oldLine"] = base
		}
		if kind != "deleted" {
			pos["newLine"] = head
		}
		if kind == "context" {
			pos["side"] = "right"
			if old {
				pos["side"] = "left"
			}
		}
		positions[key] = pos
	}
	for line := range strings.SplitSeq(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			oldPath, path, inHunk = "", "", false
		case !inHunk && strings.HasPrefix(line, "--- "):
			oldPath, _ = reviewHeaderPath(line, "a/")
		case !inHunk && strings.HasPrefix(line, "+++ "):
			var hasHead bool
			path, hasHead = reviewHeaderPath(line, "b/")
			if !hasHead {
				path = oldPath
			}
		case strings.HasPrefix(line, "@@"):
			if match := reviewHunkHeader.FindStringSubmatch(line); match != nil {
				base, _ = strconv.ParseFloat(match[1], 64)
				head, _ = strconv.ParseFloat(match[2], 64)
				inHunk = true
			}
		case path != "" && inHunk && len(line) > 0:
			switch line[0] {
			case '+':
				record(head, false, "added")
				head++
			case '-':
				record(base, true, "deleted")
				base++
			case ' ':
				record(head, false, "context")
				record(base, true, "context")
				base++
				head++
			}
		}
	}
}

type reviewAnchor struct {
	end, start reviewPatchLine
	sawEnd     bool
}

func (s *Server) mcpReviewDrafts(ctx context.Context, ref object, comments []any) ([]any, object) {
	anchors := make([]reviewAnchor, len(comments))
	drafts := make([]any, len(comments))
	for i, v := range comments {
		row := asObject(v)
		end := reviewPatchLine{rawString(row, "path"), row["line"].(float64), row["side"] == "old"}
		anchors[i].end = end
		if start, ok := row["startLine"].(float64); ok {
			anchors[i].start = reviewPatchLine{end.path, start, end.old}
		}
	}
	query := maps.Clone(ref)
	for page := 0; page < 10; page++ {
		wanted := make(map[reviewPatchLine]object)
		for i, a := range anchors {
			if drafts[i] != nil {
				continue
			}
			wanted[a.end] = nil
			if a.start.line != 0 {
				wanted[a.start] = nil
			}
		}
		if len(wanted) == 0 {
			break
		}
		diff, err := s.pullDiff(ctx, query)
		if err != nil {
			return nil, mcpPullFailure(err)
		}
		findReviewPositions(rawString(diff, "patch"), wanted)
		for i, a := range anchors {
			pos := wanted[a.end]
			if drafts[i] != nil || pos == nil {
				continue
			}
			anchors[i].sawEnd = true
			draft := object{"path": a.end.path, "position": pos, "body": asObject(comments[i])["body"]}
			if a.start.line != 0 {
				if wanted[a.start] == nil {
					continue
				}
				draft["startPosition"] = wanted[a.start]
			}
			drafts[i] = draft
		}
		if diff["nextCursor"] == nil {
			break
		}
		query["cursor"] = diff["nextCursor"]
	}
	for i, a := range anchors {
		if drafts[i] == nil {
			line := a.end
			if a.sawEnd && a.start.line != 0 {
				line = a.start
			}
			side := "new"
			if line.old {
				side = "old"
			}
			return nil, mcpTextError(fmt.Sprintf("%s line %.0f (%s side) is not in this PR's diff. Comment on a changed line or one shown around it.", line.path, line.line, side))
		}
	}
	return drafts, nil
}

func (s *Server) mcpReviewPull(ctx context.Context, target mcpPullTarget, args object) object {
	drafts, failure := s.mcpReviewDrafts(ctx, target.ref, arrayField(args, "comments"))
	if failure != nil {
		return failure
	}
	p := maps.Clone(target.ref)
	p["verdict"], p["body"], p["comments"] = args["verdict"], rawString(args, "body"), drafts
	p["expectedHeadSha"] = strings.Trim(rawString(args, "expectedHeadSha"), jsWhitespace)
	if _, err := s.mutatePullDiscussion(ctx, "submitReview", p); err != nil {
		return mcpPullFailure(err)
	}
	return mcpToolResult(orderedIdentityJSON(target.identity(), "host", "repository", "number", "url"))
}
