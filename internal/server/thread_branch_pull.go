package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"

	"github.com/google/uuid"
)

func syncThreadBranchPull(tx *sql.Tx, thread, input object, ts string) (string, object, string, error) {
	expected := asObject(input["expected"])
	var workspace string
	err := tx.QueryRow("SELECT workspace_root FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", input["projectId"]).Scan(&workspace)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", nil, "", err
	}
	stale := "Thread " + rawString(thread, "id") + " changed before pull request discovery."
	if err != nil || workspace != expected["workspaceRoot"] || thread["projectId"] != input["projectId"] ||
		thread["branch"] != expected["branch"] || thread["worktreePath"] != expected["worktreePath"] ||
		!reflect.DeepEqual(thread["linkedPullRequest"], expected["linkedPullRequest"]) ||
		!reflect.DeepEqual(thread["branchPullRequest"], expected["branchPullRequest"]) {
		return "", nil, stale, nil
	}
	if replacement := asObject(input["linkedPullRequest"]); replacement != nil {
		seq, err := threadSequence(tx, rawString(thread, "id"))
		if err != nil {
			return "", nil, "", err
		}
		if seq > int64(findInteger(input, "snapshotSequence")) {
			return "", nil, stale, nil
		}
		replaceLegacyPullLink(thread, replacement, ts)
	}
	thread["branchPullRequest"] = input["branchPullRequest"]
	return "thread.pull-request-synced", thread, "", nil
}

func replaceLegacyPullLink(thread, replacement object, ts string) {
	links := storedPullLinks(thread)
	prev := asObject(thread["linkedPullRequest"])
	oldKey := singlePullKey(prev).normalized()
	removePrevious := func(v any) bool { return prev != nil && storedPullKey(asObject(v)) == oldKey }
	if replacement == nil {
		thread["pullRequests"] = slices.DeleteFunc(links, removePrevious)
		thread["linkedPullRequest"] = nil
		return
	}
	key := singlePullKey(replacement)
	normalized := key.normalized()
	link := key.link(rawString(replacement, "url"), "manual", ts)
	if i := pullLinkIndex(links, normalized); i >= 0 {
		old := asObject(links[i])
		if u, ok := old["repositoryWebUrl"]; ok {
			link["repositoryWebUrl"] = u
		}
		if w, ok := old["watch"]; ok {
			link["watch"] = w
		} else if w, ok := old["endedWatch"]; ok {
			link["endedWatch"] = w
		}
	}
	links = slices.DeleteFunc(links, func(v any) bool {
		return removePrevious(v) || storedPullKey(asObject(v)) == normalized
	})
	thread["pullRequests"], thread["linkedPullRequest"] = append(links, link), replacement
}

func (s *Server) detachedBranchCommands() ([]object, error) {
	rows, err := s.exportReaders.QueryContext(s.ctx, `SELECT t.thread_id,t.project_id,p.workspace_root,
	(SELECT coalesce(max(sequence),0) FROM orchestration_events WHERE aggregate_kind='thread' AND application_event_version=2),
	json_object('branch',null,'worktreePath',json_extract(t.payload_json,'$.worktreePath'),
	'linkedPullRequest',json_extract(t.payload_json,'$.linkedPullRequest'),
	'branchPullRequest',json_extract(t.payload_json,'$.branchPullRequest'))
	FROM orchestration_v2_projection_threads t JOIN projection_projects p ON p.project_id=t.project_id
	WHERE p.deleted_at IS NULL AND t.deleted_at IS NULL AND t.archived_at IS NULL
	AND json_extract(t.payload_json,'$.settledAt') IS NULL AND json_extract(t.payload_json,'$.settledOverride') IS NOT 'settled'
	AND json_extract(t.payload_json,'$.branch') IS NULL AND json_type(t.payload_json,'$.branchPullRequest')='object'
	ORDER BY t.updated_at,t.thread_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var commands []object
	for rows.Next() {
		var id, project, root string
		var sequence int64
		var raw []byte
		if err := rows.Scan(&id, &project, &root, &sequence, &raw); err != nil {
			return nil, err
		}
		var expected object
		if err := json.Unmarshal(raw, &expected); err != nil {
			return nil, err
		}
		expected["workspaceRoot"] = root
		commands = append(commands, object{"type": "thread.pull-request.sync", "commandId": "server:thread-pull-request:" + id + ":" + uuid.NewString(), "threadId": id, "projectId": project, "expected": expected, "snapshotSequence": float64(sequence), "branchPullRequest": nil})
	}
	return commands, rows.Err()
}

// A thread without a branch no longer has a branch PR. Recheck the observed
// state inside the command transaction so a concurrent checkout wins the race.
func (s *Server) clearDetachedBranchPulls() {
	commands, err := s.detachedBranchCommands()
	if err != nil {
		if s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "read branch pull requests:", err)
		}
		return
	}
	for _, command := range commands {
		if s.ctx.Err() != nil {
			return
		}
		if _, err := s.changeThreadSidebar(command); err != nil && s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "refresh branch pull request:", err)
		}
	}
}
