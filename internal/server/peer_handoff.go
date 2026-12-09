package server

import (
	"context"
	"encoding/json"
	"strings"
)

func handoffError(reason, message string) error {
	return &rpcFailure{object{"_tag": "ThreadHandoffError", "reason": reason, "message": message}}
}

func (s *Server) handoffOptions(ctx context.Context, id string) (object, error) {
	t, err := threadRow(s.exportReaders, id)
	if err != nil {
		return nil, handoffError("not_found", "The thread was not found.")
	}
	links, err := s.readPeerLinks(ctx)
	if err != nil {
		return nil, handoffError("failed", err.Error())
	}
	s.checkPeerStatuses(ctx, links)
	options := make([]object, 0, len(links))
	for _, link := range links {
		o := object{"environmentId": link.EnvironmentID, "label": link.Label, "projectId": nil}
		switch {
		case link.Status == "expired":
			o["reason"] = "The link expired."
		case link.Status != "reachable":
			o["reason"] = "Not answering right now."
		case link.Access == "read-only":
			o["reason"] = "This link is read-only, so nothing can be moved over it."
		default:
			match := s.handoffProjectMatch(ctx, t, link.EnvironmentID)
			for k, v := range match {
				o[k] = v
			}
		}
		options = append(options, o)
	}
	return object{"options": options}, ctx.Err()
}

func (s *Server) handoffProjectMatch(ctx context.Context, t object, environment string) object {
	p, _ := projectFrom(s.exportReaders, rawString(t, "projectId"))
	key := ""
	if root := rawString(p, "workspaceRoot"); root != "" {
		key = rawString(s.resolveIdentity(ctx, root, false), "canonicalKey")
	}
	choice := object{"projectId": nil, "projectSelectionRequired": true}
	if key == "" {
		choice["reason"] = "Choose the destination project for this thread."
		return choice
	}
	id := rawString(t, "id")
	caller := mcpCaller{thread: id, provider: rawString(t, "providerInstanceId"), namespace: "handoff:" + id}
	matches := []object{}
	var titles []string
	cursor := 0
	seen := map[string]bool{}
	for {
		reply := s.forwardMcpTool(ctx, caller, "t3_project_list", environment, object{"limit": 100, "cursor": cursor})
		if reply["isError"] == true {
			msg := "The destination projects could not be read."
			rows := providerRows(reply["content"])
			if len(rows) > 0 {
				var fail object
				if json.Unmarshal([]byte(rawString(rows[0], "text")), &fail) == nil && rawString(fail, "message") != "" {
					msg = rawString(fail, "message")
				}
			}
			return object{"projectId": nil, "reason": msg}
		}
		var page struct {
			Projects   []object
			NextCursor *int
		}
		if raw, ok := reply["structuredContent"].(json.RawMessage); !ok || json.Unmarshal(raw, &page) != nil {
			return object{"projectId": nil, "reason": "The destination projects could not be read."}
		}
		for _, p := range page.Projects {
			id := rawString(p, "id")
			if asObject(p["repositoryIdentity"])["canonicalKey"] == key && !seen[id] {
				seen[id] = true
				matches = append(matches, object{"id": id, "title": p["title"], "workspaceRoot": p["workspaceRoot"]})
				titles = append(titles, rawString(p, "title"))
			}
		}
		if page.NextCursor == nil {
			break
		}
		if *page.NextCursor <= cursor {
			return object{"projectId": nil, "reason": "The destination projects could not be read."}
		}
		cursor = *page.NextCursor
	}
	switch len(matches) {
	case 0:
		choice["reason"] = "No project there has this repository (" + key + "). Add it there first."
	case 1:
		return object{"projectId": matches[0]["id"], "reason": nil}
	default:
		choice["projectChoices"] = matches
		choice["reason"] = "Several projects there have this repository; pick one: " + strings.Join(titles, ", ") + "."
	}
	return choice
}

func (s *Server) changeHandoff(id string, input object, adopt bool) (object, error) {
	lock := s.lockQueue(id)
	defer lock.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t, err := threadRow(tx, id)
	if err != nil {
		return nil, handoffError("not_found", "The thread was not found.")
	}
	cmd := sidebarCommand{thread: id, op: "thread.handoff.update"}
	ts := now()
	var changes []threadChange
	if adopt {
		origin := asObject(t["linkOrigin"])
		if !strings.HasPrefix(id, "thread:import:") || origin == nil {
			return nil, handoffError("refused", "This thread was not moved here from a linked environment.")
		}
		if t["deletedAt"] != nil {
			return nil, handoffError("refused", "Thread "+id+" is deleted.")
		}
		if origin["adopted"] == true {
			return object{}, nil
		}
		origin["adopted"] = true
		cmd.op = "thread.link-origin.adopt"
		cmd.id = "command:handoff:" + id + ":adopt"
	} else if item := rawString(input, "turnItemId"); item != "" {
		rows, err := storedObjects(tx, "OrchestrationV2TurnItemJson", "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND turn_item_id=? AND type='handoff_request'", id, item)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 || rows[0]["handoffStatus"] != "pending" {
			return nil, handoffError("refused", "This request to move the thread was already answered.")
		}
		card := rows[0]
		card["handoffStatus"] = "declined"
		card["status"] = "cancelled"
		card["updatedAt"], card["completedAt"] = ts, ts
		cmd.id = "handoff-request:" + item + ":declined"
		cmd.op = "handoff_request.record"
		changes = []threadChange{{"turn-item.updated", ts, card, changeMeta(card["runId"], card["nodeId"], t["providerInstanceId"], nil), nil}}
	} else {
		move := asObject(t["handoff"])
		if move["state"] != "pending" {
			return nil, handoffError("refused", "This thread has no move to cancel.")
		}
		cmd.id = "command:handoff:" + id + ":" + rawString(move, "handoffId") + ":cancel"
		delete(t, "handoff")
	}
	if len(changes) == 0 {
		t["updatedAt"] = ts
		changes = []threadChange{{"thread.metadata-updated", ts, t, changeMeta(nil, nil, t["providerInstanceId"], nil), t}}
	}
	seq, err := threadSequence(tx, id)
	if err != nil {
		return nil, err
	}
	if _, err = cmd.recordChanges(tx, changes, ts, seq); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	s.notify("thread/" + id)
	s.notify("shell")
	return object{}, nil
}

func effectiveLinkOrigin(thread object) object {
	link := asObject(thread["linkOrigin"])
	if link["adopted"] == true {
		return nil
	}
	return link
}

func handoffWriteRefusal(move object) string {
	label := rawString(move, "label")
	switch move["state"] {
	case "departed":
		return "This thread moved to " + label + ". Continue it there."
	case "departing":
		return "This thread is moving to " + label + "."
	}
	return ""
}
