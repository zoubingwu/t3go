package server

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"time"
)

//go:embed mcp_thread_search_tool.json
var mcpThreadSearchSchema []byte

func (s *Server) mcpThreadSearch(ctx context.Context, caller mcpCaller, args object) object {
	parent, refusal := s.mcpActiveCaller(ctx, caller, false)
	if refusal != nil {
		return mcpQueueError(refusal)
	}
	project := rawString(args, "projectId")
	if project == "" {
		project = rawString(parent, "projectId")
	}
	limit := mcpInt(args, "limit", 50, 50)
	query := rawString(args, "query")
	subjects, titles, err := s.mcpSearchSubjects(ctx, project)
	if err != nil {
		return mcpQueueError(err)
	}
	ids, err := rankPaletteTitles(ctx, query, subjects, limit)
	if err != nil {
		return mcpQueueError(err)
	}
	hits, err := s.paletteMessages(ctx, query, 50, messageSearchOptions{project: project, excluded: ids, ignorePicks: true})
	if err != nil {
		return mcpToolFailure("orchestration_error", "The operation could not be completed.")
	}
	messages := make([]any, 0, len(hits))
	for _, hit := range hits {
		base := titles[rawString(hit, "threadId")]
		if base == nil {
			continue
		}
		hit["title"] = base["title"]
		hit["link"] = s.mcpThreadLink(caller, rawString(hit, "threadId"), rawString(base, "title"))
		messages = append(messages, hit)
	}
	matches := make([]any, 0, limit)
	messageSlots := min(len(messages), limit/5)
	titleCount := min(len(ids), limit-messageSlots)
	for _, id := range ids[:titleCount] {
		row := titles[id]
		row["link"] = s.mcpThreadLink(caller, id, rawString(row, "title"))
		matches = append(matches, row)
	}
	matches = append(matches, messages[:min(len(messages), limit-len(matches))]...)
	result := object{"matches": matches, "currentThreadId": nil}
	if caller.thread != "" {
		result["currentThreadId"] = caller.thread
	}
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:t3_thread_search"], result))
}

func (s *Server) mcpSearchSubjects(ctx context.Context, project string) ([]paletteSubject, map[string]object, error) {
	rows, err := s.exportReaders.QueryContext(ctx, `SELECT t.payload_json,p.title,`+paletteLatestUser+`
FROM orchestration_v2_projection_threads t JOIN projection_projects p ON p.project_id=t.project_id
WHERE p.deleted_at IS NULL AND `+paletteVisibleThread+` AND (?='' OR t.project_id=?)`, project, project)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var subjects []paletteSubject
	titles := map[string]object{}
	now := float64(time.Now().UnixMilli())
	for rows.Next() {
		var raw []byte
		var name string
		var activity sql.NullString
		if err := rows.Scan(&raw, &name, &activity); err != nil {
			return nil, nil, err
		}
		t := asObject(decodeStoredJSON("OrchestrationV2AppThreadJson", raw))
		if t == nil {
			return nil, nil, errors.New("invalid thread search projection")
		}
		at := rawString(t, "createdAt")
		if activity.Valid {
			at = legacyDate(activity.String, "")
			if at == "" {
				return nil, nil, errors.New("invalid search activity timestamp")
			}
		}
		use := paletteUsage(at, asObject(t["opens"]), "", now)
		subjects = append(subjects, paletteSubjectFor(t, name, "", paletteUse{boost: use.boost}))
		id := rawString(t, "id")
		titles[id] = object{"threadId": id, "projectId": t["projectId"], "title": t["title"], "source": "title"}
	}
	return subjects, titles, rows.Err()
}
