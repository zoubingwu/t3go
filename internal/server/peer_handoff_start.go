package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

const handoffBackground = "This thread still has background agents working. Let them finish, or stop them."

func (s *Server) handoffConversation(ctx context.Context, id string) ([]object, error) {
	rows, err := s.exportReaders.QueryContext(ctx, `SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND role IN ('user','assistant') ORDER BY created_at DESC,rowid DESC LIMIT 2000`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []object{}
	size := 0
	for rows.Next() {
		var raw []byte
		var m object
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		body := rawString(m, "text")
		if m["streaming"] == true || m["notification"] != nil || m["delegatedCompletion"] != nil || strings.TrimSpace(body) == "" {
			continue
		}
		v := object{"role": m["role"], "text": utf16Prefix(body, 200000), "createdAt": m["createdAt"]}
		size += len(jsJSON(v)) + 1
		if size > 4<<20 {
			break
		}
		messages = append(messages, v)
	}
	slices.Reverse(messages)
	return messages, rows.Err()
}
func (s *Server) handoffTransition(ctx context.Context, id, expected string, move object, cardID string, initial bool) (object, error) {
	lock := s.lockQueue(id)
	defer lock.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t, err := threadRow(tx, id)
	if err != nil {
		return nil, handoffError("not_found", "The thread was not found.")
	}
	current := asObject(t["handoff"])
	if initial {
		if reason := handoffRefusal(t); reason != "" {
			return nil, handoffError("refused", reason)
		}
	} else if rawString(current, "state") != expected || current["handoffId"] != move["handoffId"] {
		return current, nil
	}
	ts := now()
	var changes []threadChange
	state := rawString(move, "state")
	if initial || expected == "pending" {
		var live, queued, background bool
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND status IN ('running','preparing','waiting','starting')),EXISTS(SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id=?1 AND status='queued'),EXISTS(SELECT 1 FROM orchestration_v2_projection_provider_threads p,json_each(p.payload_json,'$.pendingBackgroundTasks') b WHERE p.thread_id=?1 AND json_extract(b.value,'$.kind')='subagent')`, id).Scan(&live, &queued, &background)
		if err != nil {
			return nil, err
		}
		if initial && (live || queued) {
			if cardID == "" {
				return nil, handoffError("refused", "The thread is running a turn. Stop it, then move it.")
			}
			state = "pending"
			move["state"], move["acceptedAt"] = state, ts
		} else if !initial {
			if live {
				return current, nil
			}
			var written bool
			if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_messages WHERE thread_id=? AND role='user' AND created_at>?)", id, current["acceptedAt"]).Scan(&written); err != nil {
				return nil, err
			}
			if written || queued {
				state = "cancel-by-user"
			}
		}
		if background && state == "departing" {
			if initial {
				return nil, handoffError("refused", handoffBackground)
			}
			state = "failed"
			move = object{"state": state, "handoffId": move["handoffId"], "environmentId": move["environmentId"], "label": move["label"], "lastError": handoffBackground}
		}
	}
	if initial {
		cards, e := storedObjects(tx, "OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='handoff_request' AND json_extract(payload_json,'$.handoffStatus')='pending'`, id)
		if e != nil {
			return nil, e
		}
		matched := false
		for _, card := range cards {
			if cardID != "" && card["id"] != cardID {
				continue
			}
			card["status"], card["handoffStatus"] = "cancelled", "declined"
			if cardID != "" {
				matched = true
				card["status"], card["handoffStatus"] = "completed", "accepted"
				card["acceptedEnvironmentId"], card["acceptedLabel"] = move["environmentId"], move["label"]
				if card["continuationPrompt"] != nil {
					move["continuationPrompt"] = card["continuationPrompt"]
				}
			}
			card["updatedAt"], card["completedAt"] = ts, ts
			changes = append(changes, threadChange{"turn-item.updated", ts, card, changeMeta(card["runId"], card["nodeId"], t["providerInstanceId"], nil), nil})
		}
		if cardID != "" && !matched {
			return nil, handoffError("refused", "This request to move the thread was already answered.")
		}
	}
	step := state
	if move["confirmingImport"] == true {
		step = "confirming-import"
	}
	cmd := sidebarCommand{id: "command:handoff:" + id + ":" + rawString(move, "handoffId") + ":" + step, thread: id, op: "thread.handoff.update"}
	if state == "cancel-by-user" {
		delete(t, "handoff")
		move = nil
	} else {
		t["handoff"] = move
	}
	t["updatedAt"] = ts
	changes = append(changes, threadChange{"thread.metadata-updated", ts, t, changeMeta(nil, nil, t["providerInstanceId"], nil), t})
	seq, err := threadSequence(tx, id)
	if err == nil {
		_, err = cmd.commitChanges(tx, changes, ts, seq)
	}
	if err != nil {
		return nil, err
	}
	s.notify("thread/" + id)
	s.notify("shell")
	return move, nil
}
func (s *Server) startPeerHandoff(ctx context.Context, args object) (object, error) {
	id, env, cardID := rawString(args, "threadId"), rawString(args, "environmentId"), rawString(args, "turnItemId")
	t, err := threadRow(s.exportReaders, id)
	if err != nil {
		return nil, handoffError("not_found", "The thread was not found.")
	}
	if msg := handoffRefusal(t); msg != "" {
		return nil, handoffError("refused", msg)
	}
	project := rawString(args, "projectId")
	if cardID != "" {
		cards, e := storedObjects(s.exportReaders, "OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND turn_item_id=? AND type='handoff_request'`, id, cardID)
		if e != nil {
			return nil, e
		}
		if len(cards) == 0 || cards[0]["handoffStatus"] != "pending" {
			return nil, handoffError("refused", "This request to move the thread was already answered.")
		}
		if project == "" && cards[0]["environmentId"] == env {
			project = rawString(cards[0], "projectId")
		}
	}
	links, err := s.readPeerLinks(ctx, env)
	if err != nil {
		return nil, err
	}
	if len(links) == 0 {
		return nil, handoffError("refused", "That environment is not linked.")
	}
	if !s.linksEnabled() {
		return nil, handoffError("refused", peerLabsDisabled)
	}
	if project == "" {
		match := s.handoffProjectMatch(ctx, t, env)
		project = rawString(match, "projectId")
		if project == "" {
			return nil, handoffError("project_required", rawString(match, "reason"))
		}
	}
	move := object{"state": "departing", "handoffId": strings.ReplaceAll(uuid.NewString(), "-", ""), "environmentId": env, "label": links[0].Label, "projectId": project}
	move, err = s.handoffTransition(s.ctx, id, "", move, cardID, true)
	if err != nil {
		return nil, err
	}
	return s.settlePeerHandoff(s.ctx, id)
}
func (s *Server) settlePeerHandoff(ctx context.Context, id string) (object, error) {
	release, err := s.lockLinkCard(ctx, "handoff:"+id)
	if err != nil {
		return nil, err
	}
	defer release()
	t, err := threadRow(s.exportReaders, id)
	if err != nil {
		return nil, err
	}
	move := asObject(t["handoff"])
	if move["state"] == "pending" {
		next := object{"state": "departing", "handoffId": move["handoffId"], "environmentId": move["environmentId"], "label": move["label"], "projectId": move["projectId"]}
		if v := move["continuationPrompt"]; v != nil {
			next["continuationPrompt"] = v
		}
		move, err = s.handoffTransition(ctx, id, "pending", next, "", false)
		if err != nil {
			return nil, err
		}
	}
	if move["state"] != "departing" {
		s.recoveringMoves.Delete(id)
		return move, nil
	}
	if !s.linksEnabled() {
		return nil, handoffError("refused", peerLabsDisabled)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	dest, uncertain, err := s.sendHandoff(ctx, t, move)
	final := object{"handoffId": move["handoffId"], "environmentId": move["environmentId"], "label": move["label"]}
	if err != nil {
		if uncertain {
			s.recoveringMoves.Store(id, true)
		} else {
			s.recoveringMoves.Delete(id)
			final["state"], final["lastError"] = "failed", err.Error()
			if _, e := s.handoffTransition(s.ctx, id, "departing", final, "", false); e != nil {
				return nil, e
			}
		}
		return nil, handoffError("refused", err.Error())
	}
	s.recoveringMoves.Delete(id)
	final["state"], final["threadId"] = "departed", dest
	return s.handoffTransition(s.ctx, id, "departing", final, "", false)
}
func (s *Server) sendHandoff(ctx context.Context, t, move object) (string, bool, error) {
	uncertain := move["confirmingImport"] == true
	id := rawString(t, "id")
	env := rawString(move, "environmentId")
	key := rawString(move, "handoffId")
	links, err := s.readPeerLinks(ctx, env)
	if err != nil {
		return "", uncertain, err
	}
	if len(links) == 0 {
		return "", uncertain, errors.New("That environment is not linked.")
	}
	link := links[0]
	if link.Access == "read-only" {
		return "", uncertain, errors.New("This link is read-only, so nothing can be moved over it.")
	}
	peer, err := s.resolvePeer(ctx, link)
	if err != nil {
		return "", uncertain, err
	}
	mode := rawString(t, "runtimeMode")
	if slices.Index(mcpRuntimeModes, mode) > slices.Index(mcpRuntimeModes, link.Access) {
		mode = link.Access
	}
	call := peerMcpCall{peer: peer, id: env, mode: mode + "/" + rawString(t, "interactionMode"), sender: launchIDPart(s.id) + "/" + launchIDPart(id) + "/" + launchIDPart(queueText(rawString(t, "title"), 200))}
	p, err := projectFrom(s.exportReaders, rawString(t, "projectId"))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", uncertain, err
	}
	root := rawString(t, "worktreePath")
	if root == "" {
		root = rawString(p, "workspaceRoot")
	}
	messages, err := s.handoffConversation(ctx, id)
	if err != nil {
		return "", uncertain, err
	}
	prompt := "This thread was moved here with its conversation. Continue where it left off."
	args := object{"source": object{"environmentId": s.id, "threadId": id, "handoffId": key}, "projectId": move["projectId"], "title": t["title"], "modelSelection": t["modelSelection"], "runtimeMode": mode, "interactionMode": t["interactionMode"], "messages": messages}
	if root != "" {
		if !uncertain {
			if e := s.checkHandoffFolders(ctx, t, root); e != nil {
				return "", uncertain, e
			}
		}
		dir, e := os.MkdirTemp("", "t3-handoff-")
		if e != nil {
			return "", uncertain, e
		}
		defer os.RemoveAll(dir)
		pack, e := packHandoff(ctx, root, key, dir)
		if e != nil {
			return "", uncertain, e
		}
		call.tool = "t3_attachment_prepare_upload"
		call.args = object{"upload": object{"type": "file", "name": pack.snapshot[:12] + ".bundle", "mimeType": "application/x-git-bundle", "sizeBytes": pack.size}}
		reply := s.callPeerMcp(ctx, call)
		if reply.failure != nil {
			return "", uncertain, errors.New(reply.failure.message)
		}
		var upload object
		if json.Unmarshal([]byte(reply.value), &upload) != nil {
			return "", uncertain, errors.New("Invalid upload response.")
		}
		rel, e := url.Parse(rawString(upload, "relativeUrl"))
		if e != nil || rel.Host != "" || rel.Scheme != "" || !strings.HasPrefix(rel.Path, "/") || strings.HasPrefix(rel.Path, "//") {
			return "", uncertain, errors.New("Invalid upload URL.")
		}
		f, e := os.Open(pack.file)
		if e != nil {
			return "", uncertain, e
		}
		defer f.Close()
		req, e := http.NewRequestWithContext(ctx, http.MethodPost, peer.origin+rel.RequestURI(), f)
		if e != nil {
			return "", uncertain, e
		}
		req.ContentLength = pack.size
		req.Header.Set("Content-Type", "application/x-git-bundle")
		resp, e := peerHTTP.Do(req)
		if e != nil {
			return "", uncertain, e
		}
		defer resp.Body.Close()
		if resp.StatusCode != 204 {
			detail, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			return "", uncertain, fmt.Errorf("The bundle upload failed (HTTP %d): %s", resp.StatusCode, detail)
		}
		args["bundle"] = object{"attachmentId": upload["attachmentId"], "branch": pack.branch, "tip": pack.tip, "snapshot": pack.snapshot}
		prompt = "This thread was just moved here from another machine, with its conversation and its uncommitted work. Continue where it left off."
	}
	if custom, ok := move["continuationPrompt"].(string); ok {
		prompt = custom
	}
	args["continuationPrompt"] = prompt
	if !uncertain {
		move["confirmingImport"] = true
		confirmed, e := s.handoffTransition(ctx, id, "departing", move, "", false)
		if e != nil {
			return "", false, e
		}
		if confirmed["confirmingImport"] != true {
			return "", false, errors.New("The move was cancelled.")
		}
	}
	call.tool, call.args = "t3_thread_import", args
	reply := s.callPeerMcp(ctx, call)
	if reply.failure != nil && reply.failure.code == "orchestration_error" {
		reply = s.callPeerMcp(ctx, call)
	}
	if reply.failure != nil {
		return "", reply.failure.code == "orchestration_error", errors.New(reply.failure.message)
	}
	var result object
	if json.Unmarshal([]byte(reply.value), &result) != nil || rawString(result, "threadId") == "" {
		return "", true, errors.New("The linked environment returned no thread ID.")
	}
	return rawString(result, "threadId"), false, nil
}
func (s *Server) checkHandoffFolders(ctx context.Context, t object, root string) error {
	var folders []any
	key := "path"
	if rawString(t, "worktreePath") == "" {
		v, err := s.listFolders(rawString(t, "projectId"))
		if err != nil {
			return err
		}
		folders = arrayField(v, "folders")
	} else {
		v, err := s.taskFolder(root)
		if err != nil {
			return err
		}
		folders = arrayField(asObject(v["taskFolder"]), "repositories")
		key = "worktreePath"
	}
	for _, f := range folders {
		folder := asObject(f)
		path := rawString(folder, key)
		if path == "" || workspaceRoot(path) == workspaceRoot(root) {
			continue
		}
		g, err := newHandoffGit(ctx, path)
		if err != nil {
			return err
		}
		status, err := g.run(ctx, "status", "--porcelain", "--untracked-files=normal")
		if err != nil {
			return err
		}
		if status != "" {
			return fmt.Errorf("Tracked repository %s has uncommitted changes that a move would leave behind. Commit and push them there, then move again.", rawString(folder, "name"))
		}
	}
	return nil
}
func (s *Server) recoverPeerHandoffs() {
	rows, err := s.exportReaders.QueryContext(s.ctx, "SELECT thread_id FROM orchestration_v2_projection_threads WHERE deleted_at IS NULL AND json_extract(payload_json,'$.handoff.state') IN ('departing','pending')")
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if _, err := s.settlePeerHandoff(s.ctx, id); err != nil && s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "recover thread handoff:", err)
		}
	}
	timer := time.NewTicker(30 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-timer.C:
			s.recoveringMoves.Range(func(id, _ any) bool { _, _ = s.settlePeerHandoff(s.ctx, id.(string)); return s.ctx.Err() == nil })
		}
	}

}
