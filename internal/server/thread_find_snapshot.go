package server

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
)

type findSnapshot struct {
	cwd, key, docKey string
	sequence         int64
	sources          []string
	rows, tools      []findRow
	previous         []findRendered
	embedded         map[any]bool
	result           object
}

type findExecutionError struct{ error }

func (e findExecutionError) Unwrap() error { return e.error }

func findStatementResult(used *atomic.Bool, err error) error {
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		used.Store(true)
		return err
	}
	if used.Load() {
		return findExecutionError{err}
	}
	return err
}
func (c *threadFindCache) revisionNumber(ctx context.Context, tx *sql.Tx, sources []string) (int64, error) {
	var n int64
	err := tx.QueryRowContext(ctx, `WITH RECURSIVE source_threads(id) AS (
	SELECT value FROM json_each(?) UNION SELECT json_extract(t.payload_json,'$.forkedFrom.threadId')
	FROM orchestration_v2_projection_threads t JOIN source_threads s ON t.thread_id=s.id
	WHERE json_extract(t.payload_json,'$.forkedFrom.type')='run')
	SELECT coalesce(max(sequence),0) FROM orchestration_events INDEXED BY idx_orch_events_stream_sequence
	WHERE application_event_version=2 AND aggregate_kind='thread' AND stream_id IN (SELECT id FROM source_threads)`, jsonValue(sources)).Scan(&n)
	return n, findStatementResult(&c.revisionRead, err)
}
func (c *threadFindCache) payloads(ctx context.Context, tx *sql.Tx, ids []historySource) ([]findRow, error) {
	out := make([]findRow, 0, len(ids))
	for batch := range slices.Chunk(ids, 128) {
		rows, err := tx.QueryContext(ctx, `SELECT coalesce(json_extract(i.payload_json,'$.messageId'),i.turn_item_id),
			json_extract(i.payload_json,'$.runId'),i.payload_json,json_extract(i.payload_json,'$.type'),coalesce(json_extract(i.payload_json,'$.text')='',0)
			FROM json_each(?) w JOIN orchestration_v2_projection_turn_items i
			ON i.thread_id=json_extract(w.value,'$.t') AND i.turn_item_id=json_extract(w.value,'$.i') ORDER BY w.key`, jsonValue(batch))
		if err != nil {
			return nil, findStatementResult(&c.payloadRead, err)
		}
		c.payloadRead.Store(true)
		start := len(out)
		for rows.Next() {
			var row findRow
			if err = rows.Scan(&row.entry, &row.run, &row.raw, &row.kind, &row.empty); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, row)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if len(out)-start != len(batch) {
			return nil, errors.New("missing Find payload")
		}
	}
	return out, nil
}

func (s *Server) findSnapshot(ctx context.Context, id string, p object) (snap findSnapshot, err error) {
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return snap, err
	}
	defer tx.Rollback()
	var cwd sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(t.payload_json,'$.worktreePath'),p.workspace_root)
	FROM orchestration_v2_projection_threads t JOIN projection_projects p ON p.project_id=t.project_id
	WHERE t.thread_id=? AND t.deleted_at IS NULL AND p.deleted_at IS NULL`, id).Scan(&cwd)
	if err = findStatementResult(&s.findCache.activeRead, err); err != nil {
		return snap, err
	}
	snap.cwd = cwd.String
	skills := p["skills"]
	if skills == nil {
		skills = []any{}
	}
	snap.docKey = jsonValue([]any{id, cwd.String, skills, p["theme"]})
	snap.key = jsonValue([]any{snap.docKey, p["query"]})
	scan, rendered := s.findCache.lookup(snap.key, snap.docKey)
	if scan != nil {
		n, err := s.findCache.revisionNumber(ctx, tx, scan.sources)
		if err != nil {
			return snap, err
		}
		if n == scan.sequence {
			snap.result = findSelection(scan.documents, p, n)
			return snap, tx.Commit()
		}
	}
	if rendered != nil {
		n, err := s.findCache.revisionNumber(ctx, tx, rendered.sources)
		if err != nil {
			return snap, err
		}
		if n == rendered.sequence {
			snap.sequence = n
			snap.sources = rendered.sources
			snap.previous = rendered.documents
			snap.rows = make([]findRow, len(snap.previous))
			for i, d := range snap.previous {
				snap.rows[i] = findRow{entry: d.entry, run: d.run}
			}
			return snap, tx.Commit()
		}
	}
	proj, err := readHistoryIndex(tx, id, map[string]bool{})
	if err = findStatementResult(&s.findCache.indexRead, err); err != nil {
		return snap, err
	}
	index := proj["visibleTurnItems"].([]object)
	snap.sources = []string{id}
	seen := map[string]bool{id: true}
	var candidates []historySource
	for _, row := range index {
		src := historySourceOf(row)
		if !seen[src.Thread] {
			snap.sources = append(snap.sources, src.Thread)
			seen[src.Thread] = true
		}
		switch asObject(row["item"])["type"] {
		case "user_message", "assistant_message", "proposed_plan", "user_input_request":
			candidates = append(candidates, src)
		}
	}
	snap.sequence, err = s.findCache.revisionNumber(ctx, tx, snap.sources)
	if err != nil {
		return snap, err
	}
	snap.rows, err = s.findCache.payloads(ctx, tx, candidates)
	if err != nil {
		return snap, err
	}
	emptyRuns := map[any]bool{}
	for _, r := range snap.rows {
		if r.kind == "assistant_message" && r.empty && r.run != nil {
			emptyRuns[r.run] = true
		}
	}
	if len(emptyRuns) > 0 {
		candidates = candidates[:0]
		for _, r := range index {
			item := asObject(r["item"])
			if item["type"] == "dynamic_tool" && emptyRuns[item["runId"]] {
				candidates = append(candidates, historySourceOf(r))
			}
		}
		snap.tools, err = s.findCache.payloads(ctx, tx, candidates)
		if err != nil {
			return snap, err
		}
	}
	return snap, tx.Commit()
}

var findHTMLTool = regexp.MustCompile(`^(?:(?i:mcp__(?:t3[-_]?code(?:[-_]direct)?)__|(?:mcp[-_]{1,2})?t3[-_ ]?code(?:[-_]direct)?(?:__|[-_.:/ ]| *· *)))?html_render$`)
var findMCPPart = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
var findMCPUnderscores = regexp.MustCompile(`_+`)

func isHTMLRenderTool(name string) bool {
	return name == "execute" || findHTMLTool.MatchString(name) || strings.HasPrefix(strings.ToLower(name), "t3-code-") && strings.HasSuffix(name, "_html_render")
}
func matchesPreviewRecordingTool(name string) bool {
	if !strings.HasSuffix(name, "preview_recording_stop") {
		return false
	}
	return isHTMLRenderTool(strings.TrimSuffix(name, "preview_recording_stop") + "html_render")
}
func findEmbeddedTool(item object) bool {
	out := compactToolOutput(item["output"])
	name := rawString(item, "toolName")
	return item["status"] == "completed" && out["isError"] != true && out["htmlRender"] != nil && isHTMLRenderTool(name) || matchesAppTool(name, asObject(out["t3McpApp"]))
}
func matchesAppTool(name string, app object) bool {
	if app == nil {
		return false
	}
	server, tool := rawString(app, "server"), rawString(app, "tool")
	part := findMCPPart.ReplaceAllString(server, "_")
	if strings.HasPrefix(server, "claude.ai ") {
		part = strings.Trim(findMCPUnderscores.ReplaceAllString(part, "_"), "_")
	}
	return name == server+"."+tool || name == "mcp__"+part+"__"+findMCPPart.ReplaceAllString(tool, "_")
}
func (s *findSnapshot) prepare() error {
	if s.previous != nil {
		return nil
	}
	folded := map[string]any{}
	for _, r := range s.rows {
		if r.kind == "user_input_request" {
			item, err := r.decode()
			if err != nil {
				return err
			}
			if answer := asObject(item["questionAnswer"]); answer != nil {
				folded["async-answer:"+rawString(answer, "requestId")] = r.run
			}
		}
	}
	s.rows = slices.DeleteFunc(s.rows, func(r findRow) bool {
		run, ok := folded[r.entry]
		return r.kind == "user_input_request" || r.kind == "user_message" && ok && run == r.run
	})
	s.embedded = map[any]bool{}
	for _, r := range s.tools {
		item, err := r.decode()
		if err != nil {
			return err
		}
		if findEmbeddedTool(item) {
			s.embedded[r.run] = true
		}
	}
	return nil
}
