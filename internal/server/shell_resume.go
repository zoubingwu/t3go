package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

const shellEventPredicate = "(aggregate_kind='project' OR (application_event_version=2 AND aggregate_kind='thread'))"

// A downgraded client can resume past newer event types without projecting them.
const shellThreadEventTypes = `(
'thread.created','thread.archived','thread.unarchived','thread.deleted',
'thread.settled','thread.unsettled','thread.snoozed','thread.unsnoozed',
'thread.pinned','thread.auto-settle-set','thread.unpinned','thread.pin-reordered',
'thread.active-reordered','thread.tags-updated','thread.visited','thread.marked-unread',
'thread.tool-overrides-updated','thread.metadata-updated','thread.pull-request-synced','thread.issue-synced','thread.runtime-mode-updated',
'thread.interaction-mode-updated','thread.model-selection-updated','thread.provider-switched','thread.guest-share-updated',
'thread.pull-request-link-updated','thread.visit-recorded','run.created','run.updated',
'run.background-work-cancelled','run.output-submitted','run-attempt.created','run-attempt.updated',
'node.updated','subagent.updated','provider-session.attached','provider-session.updated',
'provider-session.detached','provider-thread.updated','provider-turn.updated','runtime-request.updated',
'message.updated','turn-item.updated','plan.updated','checkpoint-scope.created',
'checkpoint.captured','checkpoint.rollback-requested','context-handoff.updated','context-transfer.created',
'context-transfer.updated')`

func canResumeShell(tx *sql.Tx, after, head int64) (bool, error) {
	if after == head {
		return true, nil
	}
	if after > head || head-after > 1000 {
		return false, nil
	}
	var pruned, bytes int64
	if err := tx.QueryRow("SELECT coalesce(max(last_sequence),0) FROM orchestration_v2_projection_metadata WHERE projection_name='event-log-pruned-through'").Scan(&pruned); err != nil || after < pruned {
		return false, err
	}
	err := tx.QueryRow("SELECT coalesce(sum(octet_length("+restoredEventPayload+")),0) FROM orchestration_events WHERE "+shellEventPredicate+" AND sequence>? AND sequence<=?", after, head).Scan(&bytes)
	return bytes <= 8<<20, err
}

func (s *Server) httpShellResumable(ctx context.Context, after int64) (bool, error) {
	tx, err := s.exportReaders.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var head int64
	if err = tx.QueryRow(shellSequenceSQL).Scan(&head); err != nil {
		return false, err
	}
	return canResumeShell(tx, after, head)
}

// Project and thread IDs occupy separate namespaces. The sidebar consumes the
// latest projected row for each aggregate touched since the client's cursor.
func (s *Server) replayShell(ctx context.Context, after int64, initial bool, known string) ([]object, int64, bool, error) {
	tx, err := s.exportReaders.BeginTx(ctx, nil)
	if err != nil {
		return nil, after, false, err
	}
	defer tx.Rollback()
	var head int64
	if err = tx.QueryRow(shellSequenceSQL).Scan(&head); err != nil {
		return nil, after, false, err
	}
	if ok, e := canResumeShell(tx, after, head); e != nil || !ok {
		return nil, after, false, e
	}
	var values []object
	if initial {
		projects, e := projectRows(tx, true)
		if e != nil {
			return nil, after, false, e
		}
		snap := object{"schemaVersion": 2, "snapshotSequence": head, "projects": projects}
		roots := s.enrichShellProjects(snap)
		if known != "" && known == projectIdentitiesDigest(projects) {
			missing := map[string]bool{}
			for _, p := range projects {
				if asObject(p["repositoryIdentity"]) == nil {
					missing[rawString(p, "workspaceRoot")] = true
				}
			}
			roots = slices.DeleteFunc(roots, func(r string) bool { return !missing[r] })
		}
		if len(roots) > 0 {
			values = append(values, identityFrame(snap, roots))
		}
	}
	if after != head {
		rows, e := tx.Query(`SELECT aggregate_kind,stream_id,max(sequence),event_type FROM orchestration_events e WHERE `+shellEventPredicate+`
			AND sequence>? AND sequence<=?
			AND ((aggregate_kind='project' AND event_type IN ('project.created','project.deleted','project.meta-updated'))
				OR (aggregate_kind='thread' AND event_type IN `+shellThreadEventTypes+`))
			AND NOT (aggregate_kind='thread' AND event_type IN ('node.updated','provider-turn.updated','turn-item.updated','message.updated')
				AND NOT (event_type='turn-item.updated' AND coalesce(json_extract(payload_json,'$.type'),'') IN ('secret_request','link_request','user_message'))
				AND EXISTS (SELECT 1 FROM orchestration_v2_projection_threads t WHERE t.thread_id=e.stream_id AND json_extract(t.payload_json,'$.lineage.relationshipToParent')='subagent'))
			GROUP BY aggregate_kind,stream_id ORDER BY max(sequence)`, after, head)
		if e != nil {
			return nil, after, false, e
		}
		type change struct {
			kind, id string
			seq      int64
			event    string
		}
		var changes []change
		for rows.Next() {
			var c change
			if e = rows.Scan(&c.kind, &c.id, &c.seq, &c.event); e != nil {
				break
			}
			changes = append(changes, c)
		}
		if e == nil {
			e = rows.Err()
		}
		rows.Close()
		if e != nil {
			return nil, after, false, e
		}
		for _, c := range changes {
			var frame object
			if c.kind == "project" {
				frame, e = s.projectShellChange(tx, c.id, c.event, c.seq)
			} else {
				frame, e = readShellChange(tx, c.id, c.seq)
			}
			if e != nil {
				return nil, after, false, e
			}
			values = append(values, frame)
		}
	}
	return values, head, true, tx.Commit()
}

func (s *Server) projectShellChange(tx *sql.Tx, id, event string, seq int64) (object, error) {
	removed := object{"kind": "project.removed", "projectId": id, "sequence": seq}
	if event == "project.deleted" {
		return removed, nil
	}
	var raw string
	err := tx.QueryRow("SELECT "+projectFields+" FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return removed, nil
	}
	if err != nil {
		return nil, err
	}
	var p object
	if err = json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, err
	}
	delete(p, "deletedAt")
	s.enrichProject(p)
	return object{"kind": "project.updated", "project": p, "sequence": seq}, nil
}
