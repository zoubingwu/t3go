package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"
)

const cliImportPrefix = "agent-session-import:v2:"

func cliImportProjectError(tag, id string) error {
	return &rpcFailure{object{"_tag": "AgentSessionImportProject" + tag + "Error", "projectId": id}}
}
func (f cliTranscript) identity() object {
	var inode any
	if n, ok := fileInode(f.path, f.info); ok {
		inode = strconv.FormatUint(n, 10)
	}
	dev, birth := cliFileTimes(f.path, f.info)
	return object{"provider": f.driver, "providerInstanceId": f.instance, "providerSessionId": f.id, "filePath": f.path, "mtimeMs": f.info.ModTime().UnixMilli(), "size": f.info.Size(), "device": dev, "inode": inode, "birthtimeMs": birth}
}

func (s *Server) importAgentSessions(ctx context.Context, input object) (object, error) {
	project := str(input, "projectId")
	var root string
	err := s.exportReaders.QueryRowContext(ctx, `SELECT workspace_root FROM projection_projects WHERE project_id=? AND deleted_at IS NULL`, project).Scan(&root)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, cliImportProjectError("NotFound", project)
	}
	if err != nil {
		return nil, err
	}
	if expected := str(input, "expectedWorkspaceRoot"); expected != "" && filepath.Clean(expected) != filepath.Clean(root) {
		return nil, cliImportProjectError("Changed", project)
	}
	d, err := s.discoverSessions(ctx)
	if err != nil {
		return nil, err
	}
	mode := "full-access"
	if ceiling := s.policy.modeCeiling(); ceiling != "" {
		settings, err := s.runtimeSettings()
		if err != nil {
			return nil, err
		}
		mode = cmp.Or(rawString(asObject(asObject(settings[projectOverrides])[project]), "defaultRuntimeMode"), rawString(settings, "defaultRuntimeMode"), ceiling)
		if modeAbove(mode, ceiling) {
			mode = ceiling
		}
	}
	completed, err := s.completedCLISources(ctx, project)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(d.files, func(a, b cliTranscript) int { return b.info.ModTime().Compare(a.info.ModTime()) })
	added, skipped, attempted := 0, 0, 0
	var remainingBytes int64 = 4 << 30
	cutoff := time.Now().Add(-30 * 24 * time.Hour)
	key := realCLIPath(root)
	for _, f := range d.files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if realCLIPath(f.project) != key || f.info.ModTime().Before(cutoff) {
			continue
		}
		if completed[jsonValue(f.identity())] {
			continue
		}
		if attempted >= 100 || f.info.Size() > remainingBytes {
			skipped++
			continue
		}
		remainingBytes -= f.info.Size()
		attempted++
		h, err := f.history(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			skipped++
			continue
		}
		result, err := s.commitCLIHistory(ctx, project, root, mode, f, h)
		if err != nil {
			return nil, err
		}
		switch result {
		case "added":
			added++
		case "skipped":
			skipped++
		}
	}
	return object{"importedCount": added, "skippedCount": skipped}, nil
}

func (s *Server) completedCLISources(ctx context.Context, project string) (map[string]bool, error) {
	rows, err := s.exportReaders.QueryContext(ctx, `SELECT j.value FROM orchestration_v2_projection_threads t
 JOIN provider_session_runtime r ON r.thread_id=t.thread_id
 JOIN json_each(r.runtime_payload_json,'$.importedTranscripts') j WHERE t.project_id=? AND j.type='object'`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	completed := make(map[string]bool)
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var source object
		if err := json.Unmarshal(data, &source); err != nil {
			return nil, err
		}
		completed[jsonValue(source)] = true
	}
	return completed, rows.Err()
}

func (s *Server) commitCLIHistory(ctx context.Context, project, root, mode string, f cliTranscript, h cliHistory) (string, error) {
	id := "import:" + f.instance + ":" + f.id
	ptID := "provider-thread:provider:" + launchIDPart(f.driver) + ":provider-instance:" + launchIDPart(f.instance) + ":native-thread:" + launchIDPart(f.id)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var actual string
	err = tx.QueryRow("SELECT workspace_root FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", project).Scan(&actual)
	if errors.Is(err, sql.ErrNoRows) {
		return "", cliImportProjectError("NotFound", project)
	}
	if err != nil {
		return "", err
	}
	if root != actual {
		return "", cliImportProjectError("Changed", project)
	}
	st, err := os.Lstat(f.path)
	if err != nil || !os.SameFile(st, f.info) || st.Size() != f.info.Size() || !st.ModTime().Equal(f.info.ModTime()) {
		return "skipped", nil
	}
	source := f.identity()
	t, err := threadRow(tx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	newThread := t == nil
	if !newThread && (t["projectId"] != project || t["historyOrigin"] != "v1_import") {
		return "skipped", nil
	}
	updated := iso(f.info.ModTime())
	cwd := root
	if realCLIPath(f.cwd) != realCLIPath(root) {
		cwd = f.cwd
	}
	rt := object{"cwd": cwd}
	var rtRaw sql.NullString
	err = tx.QueryRow("SELECT runtime_payload_json FROM provider_session_runtime WHERE thread_id=?", id).Scan(&rtRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if rtRaw.Valid {
		if err = json.Unmarshal([]byte(rtRaw.String), &rt); err != nil {
			return "", err
		}
		if rt == nil {
			rt = object{"cwd": cwd}
		}
	}
	sources := arrayField(rt, "importedTranscripts")
	if !newThread {
		for _, x := range sources {
			if jsonValue(asObject(x)) == jsonValue(source) {
				return "", nil
			}
		}
		match, err := cliMessagesMatch(tx, id, h.messages)
		if err != nil {
			return "", err
		}
		if !match {
			return "skipped", nil
		}
	} else {
		var owned bool
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=? OR (provider_instance_id=? AND json_extract(payload_json,'$.nativeThreadRef.nativeId')=?))`, ptID, f.instance, f.id).Scan(&owned)
		if err != nil {
			return "", err
		}
		if owned {
			return "", nil
		}
		if err = writeCLIHistory(tx, project, id, ptID, mode, updated, f, h); err != nil {
			return "", err
		}
	}
	sources = slices.DeleteFunc(sources, func(x any) bool { return asObject(x)["filePath"] == f.path })
	rt["importedTranscripts"] = append(sources, source)
	cursor := object{"threadId": f.id}
	if f.driver == "claudeAgent" {
		cursor = object{"threadId": id, "resume": f.id}
	}
	_, err = tx.Exec(`INSERT INTO provider_session_runtime(thread_id,provider_name,provider_instance_id,adapter_key,runtime_mode,status,last_seen_at,resume_cursor_json,runtime_payload_json) VALUES(?,?,?,?,?,'stopped',?,?,?) ON CONFLICT(thread_id) DO UPDATE SET runtime_payload_json=excluded.runtime_payload_json`, id, f.driver, f.instance, f.driver, mode, updated, jsonValue(cursor), jsonValue(rt))
	if err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	if newThread {
		s.signalStream("thread/"+id, false)
		s.signalStream("shell", false)
		return "added", nil
	}
	return "", nil
}

func cliMessagesMatch(tx *sql.Tx, id string, messages []cliMessage) (bool, error) {
	rows, err := tx.Query("SELECT role,json_extract(payload_json,'$.text') FROM orchestration_v2_projection_messages WHERE thread_id=? ORDER BY message_id", id)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		var role, text string
		if err := rows.Scan(&role, &text); err != nil {
			return false, err
		}
		if i >= len(messages) || role != messages[i].role || text != messages[i].text {
			return false, nil
		}
		i++
	}
	return i == len(messages), rows.Err()
}

func writeCLIHistory(tx *sql.Tx, project, id, ptID, mode, updated string, f cliTranscript, h cliHistory) error {
	created := h.messages[0].at
	t := object{"createdBy": "system", "creationSource": "server", "id": id, "projectId": project, "title": h.title, "providerInstanceId": f.instance, "modelSelection": object{"instanceId": f.instance, "model": h.model}, "runtimeMode": mode, "interactionMode": "default", "branch": nil, "worktreePath": nil, "linkedPullRequest": nil, "branchPullRequest": nil, "activeProviderThreadId": ptID, "historyOrigin": "v1_import", "lineage": object{"rootThreadId": id, "parentThreadId": nil, "relationshipToParent": nil}, "forkedFrom": nil, "createdAt": created, "updatedAt": updated, "archivedAt": nil, "settledOverride": "settled", "settledAt": updated, "unsettledAt": nil, "snoozedUntil": nil, "snoozedAt": nil, "pinnedAt": nil, "pinOrderKey": nil, "activeOrderKey": nil, "lastVisitedAt": nil, "deletedAt": nil}
	if realCLIPath(f.project) != realCLIPath(f.cwd) && f.branch != "" {
		t["branch"], t["worktreePath"] = f.branch, f.cwd
	}
	item, write, storeItem, err := startImportedHistory(tx, id, cliImportPrefix, t)
	if err != nil {
		return err
	}
	if h.omitted > 0 {
		key := "history-truncated:" + id
		p := item(key, created, 0)
		p["type"] = "system_notice"
		noun := "messages were"
		if h.omitted == 1 {
			noun = "message was"
		}
		p["message"] = fmt.Sprintf("%d earlier %s not imported. This thread keeps the first user message and the most recent history. The original session transcript is unchanged.", h.omitted, noun)
		if err := storeItem(key, created, p); err != nil {
			return err
		}
	}
	if err := writeImportedMessages(tx, id, h.messages, item, write, storeItem); err != nil {
		return err
	}
	pt := object{"id": ptID, "driver": f.driver, "providerInstanceId": f.instance, "providerSessionId": nil, "appThreadId": id, "ownerNodeId": nil, "nativeThreadRef": object{"driver": f.driver, "nativeId": f.id, "strength": "strong"}, "nativeConversationHeadRef": nil, "status": "idle", "firstRunOrdinal": nil, "lastRunOrdinal": nil, "handoffIds": []any{}, "forkedFrom": nil, "pendingBackgroundTasks": []any{}, "createdAt": created, "updatedAt": updated}
	if err := storeProviderThread(tx, pt); err != nil {
		return err
	}
	return write("provider-thread:"+ptID, "provider-thread.updated", updated, pt, object{"driver": f.driver, "providerInstanceId": f.instance})
}

func writeImportedMessages(tx *sql.Tx, id string, messages []cliMessage, item func(string, string, int) object, write func(string, string, string, object, object) error, storeItem func(string, string, object) error) error {
	for i, m := range messages {
		msgID := fmt.Sprintf("%s:%06d", id, i)
		key := "turn-item:" + msgID
		by := "agent"
		p := item(key, m.at, i+1)
		if m.role == "user" {
			by = "user"
			p["createdBy"], p["creationSource"], p["type"], p["inputIntent"], p["attachments"] = "user", "server", "user_message", "turn_start", []any{}
		} else {
			p["type"], p["streaming"] = "assistant_message", false
		}
		p["messageId"], p["text"] = msgID, m.text
		msg := object{"createdBy": by, "creationSource": "server", "id": msgID, "threadId": id, "runId": nil, "nodeId": nil, "role": m.role, "text": m.text, "attachments": []any{}, "streaming": false, "createdAt": m.at, "updatedAt": m.at}
		if err := storeMessage(tx, msg); err != nil {
			return err
		}
		if err := write("message:"+msgID, "message.updated", m.at, msg, object{}); err != nil {
			return err
		}
		if err := storeItem(key, m.at, p); err != nil {
			return err
		}
	}
	return nil
}

func startImportedHistory(tx *sql.Tx, id, prefix string, t object) (func(string, string, int) object, func(string, string, string, object, object) error, func(string, string, object) error, error) {
	write := func(key, kind, at string, p, metadata object) error {
		_, err := appendThreadEvent(tx, prefix+key, id, "", kind, at, p, metadata)
		return err
	}
	if err := saveThreadProjection(tx, t); err != nil {
		return nil, nil, nil, err
	}
	if err := write("thread:"+id+":created", "thread.created", rawString(t, "createdAt"), t, object{"providerInstanceId": t["providerInstanceId"]}); err != nil {
		return nil, nil, nil, err
	}
	storeItem := func(key, at string, p object) error {
		if _, err := tx.Exec("INSERT INTO orchestration_v2_turn_item_positions(thread_id,turn_item_id,ordinal) VALUES(?,?,?)", id, p["id"], p["ordinal"]); err != nil {
			return err
		}
		if err := storeTurnItem(tx, p); err != nil {
			return err
		}
		return write(key, "turn-item.updated", at, p, object{})
	}
	item := func(key, at string, index int) object {
		return object{"id": prefix + key, "threadId": id, "runId": nil, "nodeId": nil, "providerThreadId": nil, "providerTurnId": nil, "parentItemId": nil, "nativeItemRef": nil, "ordinal": index, "status": "completed", "title": nil, "startedAt": at, "completedAt": at, "updatedAt": at}
	}
	return item, write, storeItem, nil
}
