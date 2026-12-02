package server

import (
	"context"
	"database/sql"
	"maps"
	"strings"
)

// Hold a single card across its network request. Other cards can be answered concurrently.
func (s *Server) lockLinkCard(ctx context.Context, id string) (func(), error) {
	done := make(chan struct{})
	for {
		wait, busy := s.linkAnswers.LoadOrStore(id, done)
		if !busy {
			return func() { s.linkAnswers.Delete(id); close(done) }, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait.(chan struct{}):
		}
	}
}

func linkRequestError(reason string, cause error) error {
	value := object{"_tag": "PeerLinkRequestError", "reason": reason}
	if cause != nil {
		value["cause"] = namedCause("Error", cause.Error(), nil)
	}
	return &rpcFailure{value}
}

func (s *Server) answerLinkRequest(ctx context.Context, input object) error {
	thread, id := rawString(input, "threadId"), rawString(input, "turnItemId")
	release, err := s.lockLinkCard(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	card, err := readLinkCard(s.db, thread, id)
	if err != nil {
		return linkRequestError("load_failed", err)
	}
	if card == nil {
		var present bool
		if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_threads WHERE thread_id=?)", thread).Scan(&present); err != nil {
			return linkRequestError("load_failed", err)
		}
		if !present {
			missing := namedCause("ProjectionStoreThreadNotFoundError", "No orchestration projection exists for thread "+thread+".", nil)
			return &rpcFailure{object{"_tag": "PeerLinkRequestError", "reason": "load_failed", "cause": namedCause("OrchestratorProjectionError", "Failed to load orchestration projection for thread "+thread+".", missing)}}
		}
	}
	if card == nil || card["runId"] == nil || card["nodeId"] == nil {
		return linkRequestError("not_found", nil)
	}
	if card["linkStatus"] != "pending" {
		return linkRequestError("already_answered", nil)
	}
	outcome := s.linkAnswerOutcome(ctx, card, asObject(input["answer"]))
	if err := ctx.Err(); err != nil {
		return err
	}
	lock := s.lockQueue(thread)
	defer lock.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return linkRequestError("record_failed", err)
	}
	defer tx.Rollback()
	card, err = readLinkCard(tx, thread, id)
	if err == nil && card != nil {
		err = s.recordLinkOutcome(tx, card, outcome, false)
	}
	if err != nil {
		return linkRequestError("record_failed", err)
	}
	return nil
}

func (s *Server) linkAnswerOutcome(ctx context.Context, card, answer object) object {
	failed := func(msg string) object { return object{"linkStatus": "failed", "failure": msg} }
	if answer["type"] == "decline" {
		return object{"linkStatus": "declined"}
	}
	if answer["type"] == "use-existing" {
		linked, err := s.usablePeer(ctx, rawString(answer, "environmentId"))
		if err != nil {
			return failed(err.Error())
		}
		if linked == nil {
			return failed("That environment is no longer linked here, or its link expired. Link it again.")
		}
		return linkedCardOutcome(linked)
	}
	if card["url"] != nil && card["environmentId"] != nil && answer["environmentId"] != nil {
		return failed("This request is from before an update. Ask for the link again.")
	}
	urls := arrayField(answer, "urls")
	args := object{"url": urls[0], "alternateUrls": urls[1:], "access": answer["access"], "pairingCode": answer["pairingCode"], "expectedEnvironmentId": answer["environmentId"], "expectedLabel": answer["label"]}
	linked, err := s.linkPeer(ctx, args)
	if err != nil {
		return failed(err.Error())
	}
	return linkedCardOutcome(linked)
}

func asksForSameLink(older, current object) bool {
	if older["requestedAccess"] != current["requestedAccess"] {
		return false
	}
	if older["environmentId"] != nil {
		return older["environmentId"] == current["linkedEnvironmentId"]
	}
	if older["url"] != nil {
		return older["url"] == current["url"]
	}
	hint := strings.TrimSpace(rawString(older, "hint"))
	return hint != "" && strings.EqualFold(hint, strings.TrimSpace(rawString(current, "hint"))) && strings.EqualFold(hint, strings.TrimSpace(rawString(current, "linkedLabel")))
}

func (s *Server) recordLinkOutcome(tx *sql.Tx, card, outcome object, retry bool) error {
	thread := rawString(card, "threadId")
	shell, err := threadRow(tx, thread)
	if err != nil {
		return err
	}
	ts := now()
	status := rawString(outcome, "linkStatus")
	command := sidebarCommand{id: "link-request:" + rawString(card, "id") + ":" + status, op: "link_request.record", thread: thread}
	if retry {
		command.id += "-on-retry"
	}
	var instance string
	err = tx.QueryRow("SELECT provider_instance_id FROM orchestration_v2_projection_runs WHERE thread_id=? AND run_id=?", thread, card["runId"]).Scan(&instance)
	if err != nil {
		return err
	}
	update := threadChange{"turn-item.updated", ts, card, changeMeta(card["runId"], card["nodeId"], instance, nil), nil}
	if card["linkStatus"] != "pending" {
		// Stop can close the card while the peer is answering. Record the unchanged card without a second notification.
		_, err := command.commitChanges(tx, []threadChange{update}, ts, 0)
		if err == nil {
			s.signalStream("thread/"+thread, false)
			s.signalStream("shell", false)
		}
		return err
	}
	maps.Copy(card, outcome)
	card["status"] = map[string]string{"linked": "completed", "failed": "failed", "declined": "cancelled"}[status]
	card["completedAt"], card["updatedAt"] = ts, ts
	var changes []threadChange
	if status == "linked" && shell["snoozedUntil"] != nil {
		shell["snoozedUntil"], shell["snoozedAt"], shell["updatedAt"] = nil, nil, ts
		changes = append(changes, threadChange{"thread.unsnoozed", ts, shell, changeMeta(nil, nil, shell["providerInstanceId"], nil), shell})
	}
	changes = append(changes, update)
	if status == "linked" {
		older, err := storedObjects(tx, "OrchestrationV2TurnItemJson", `SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id=? AND type='link_request' AND status='waiting' AND ordinal<? ORDER BY ordinal,turn_item_id`, thread, card["ordinal"])
		if err != nil {
			return err
		}
		for _, item := range older {
			if _, busy := s.linkAnswers.Load(rawString(item, "id")); busy || !asksForSameLink(item, card) {
				continue
			}
			item["status"], item["linkStatus"], item["completedAt"], item["updatedAt"] = "cancelled", "cancelled", ts, ts
			changes = append(changes, threadChange{"turn-item.updated", ts, item, changeMeta(item["runId"], item["nodeId"], nil, nil), nil})
		}
	}
	seq, err := command.applyChangeBatch(tx, changes, ts, 0)
	if err != nil {
		return err
	}
	var start *turn
	var message string
	wake := !retry && shell["archivedAt"] == nil && shell["deletedAt"] == nil
	if wake {
		var notice object
		message, notice = linkAnswerNotice(card)
		input := object{"type": "message.dispatch", "commandId": command.id, "threadId": thread, "messageId": "message:link-request:" + rawString(card, "id"), "text": message, "notification": notice, "attachments": []any{}, "createdBy": "agent", "creationSource": "server", "dispatchMode": object{"type": "queue_after_active"}}
		queue := queuedSubmission{sidebarCommand: command, input: input, serverNotice: true}
		active, err := queue.load(tx)
		if err != nil {
			return err
		}
		if active {
			changes, err := queue.plan(s, tx, ts)
			if err != nil {
				return err
			}
			if err := command.checkPlannedModes(tx, s.policy, changes); err != nil {
				return err
			}
			seq, err = command.applyChangeBatch(tx, changes, ts, seq)
			if err != nil {
				return err
			}
		} else {
			start, seq, err = s.recordTurn(tx, input, nil)
			if err != nil {
				return err
			}
		}
	}
	if _, err := command.receipt(tx, ts, seq, nil); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.signalStream("shell", false)
	s.signalStream("thread/"+thread, false)
	if start != nil {
		s.startTurn(start, message, nil)
	}
	return nil
}

func linkAnswerNotice(card object) (string, object) {
	target := linkTarget(card)
	var text, outcome, summary string
	switch card["linkStatus"] {
	case "linked":
		label := rawString(card, "linkedLabel")
		text = "The user linked " + label + " with " + rawString(card, "linkedAccess") + " access. Pass environmentId " + rawString(card, "linkedEnvironmentId") + " to act there."
		outcome, summary = "completed", "Linked "+label
	case "failed":
		text = "Linking " + target + " failed: " + rawString(card, "failure") + ". Call t3_environment_link again if the user still wants it."
		outcome, summary = "failed", "Could not link "+target
	default:
		text = "The user declined to link " + target + "."
		outcome, summary = "cancelled", "Declined to link "+target
	}
	return text, object{"source": object{"kind": "background_task"}, "outcome": outcome, "summary": summary}
}

func applyNotificationItem(item, notice object) {
	if notice == nil {
		return
	}
	for _, k := range []string{"notification", "messageId", "inputIntent", "text", "attachments", "createdBy", "creationSource", "scheduledTaskId", "modelSwitch"} {
		delete(item, k)
	}
	item["type"] = "notification"
	maps.Copy(item, notice)
}
