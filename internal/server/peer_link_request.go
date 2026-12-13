package server

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/google/uuid"
)

func (s *Server) usablePeer(ctx context.Context, id string) (*peerLink, error) {
	if id == "" {
		return nil, nil
	}
	links, err := s.readPeerLinks(ctx, id)
	if err != nil || len(links) == 0 || links[0].ExpiresAt <= now() {
		return nil, err
	}
	return &links[0], nil
}

func readLinkCard(q queryer, thread, id string) (object, error) {
	rows, err := storedObjects(q, "OrchestrationV2TurnItemJson", `SELECT i.payload_json FROM orchestration_v2_projection_turn_items i
	 JOIN orchestration_v2_projection_threads t ON i.thread_id=t.thread_id
	 WHERE i.thread_id=? AND i.turn_item_id=? AND i.type='link_request' AND t.deleted_at IS NULL`, thread, id)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

func linkTarget(card object) string {
	for _, k := range []string{"url", "environmentId"} {
		if value := rawString(card, k); value != "" {
			return value
		}
	}
	return "a machine"
}

func linkCardResult(card object) object {
	result := object{"status": card["linkStatus"]}
	switch card["linkStatus"] {
	case "pending":
		result["turnItemId"] = card["id"]
	case "linked":
		result["environmentId"], result["access"], result["label"] = card["linkedEnvironmentId"], card["linkedAccess"], card["linkedLabel"]
		if result["label"] == nil {
			result["label"] = linkTarget(card)
		}
	case "failed":
		result["message"] = card["failure"]
		if result["message"] == nil {
			result["message"] = "The link could not be made."
		}
	}
	return mcpToolResult(orderedIdentityJSON(result, "status", "turnItemId", "environmentId", "label", "access", "message"))
}

func linkedCardOutcome(link *peerLink) object {
	return object{"linkStatus": "linked", "linkedEnvironmentId": link.EnvironmentID, "linkedLabel": link.Label, "linkedAccess": link.Access}
}

func (s *Server) mcpEnvironmentLink(ctx context.Context, caller mcpCaller, args object) object {
	if failure := s.checkEnvironmentWrite(ctx, caller, false); failure != nil {
		return failure
	}
	if caller.thread == "" {
		return mcpToolFailure("thread_credential_required", "t3_environment_link acts as the calling T3 thread, so it needs an agent running inside T3 Code. This MCP client signed in from outside a thread.")
	}
	if args["url"] != nil && args["environmentId"] != nil {
		return mcpToolFailure("invalid_request", "Pass either environmentId or url, not both. Pass neither to let the user pick the machine.")
	}
	key := strings.Trim(rawString(args, "clientRequestId"), jsWhitespace)
	retry := key != ""
	if !retry {
		key = uuid.NewString()
	}
	key = launchIDPart(key)
	namespace := launchIDPart(caller.namespace)
	id := "turn-item:link-request:" + launchIDPart(caller.thread) + ":" + namespace + ":" + key
	linked, err := s.usablePeer(ctx, strings.Trim(rawString(args, "environmentId"), jsWhitespace))
	if err != nil {
		return mcpToolFailure("orchestration_error", err.Error())
	}
	if linked != nil && !retry {
		return linkCardResult(linkedCardOutcome(linked))
	}
	if linked != nil {
		release, err := s.lockLinkCard(ctx, id)
		if err != nil {
			return mcpToolFailure("orchestration_error", err.Error())
		}
		defer release()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return mcpToolFailure("orchestration_error", err.Error())
	}
	defer tx.Rollback()
	card, err := readLinkCard(tx, caller.thread, id)
	if err != nil {
		return mcpToolFailure("orchestration_error", "Unable to read the link request: "+err.Error())
	}
	if linked != nil {
		outcome := linkedCardOutcome(linked)
		if card != nil && card["linkStatus"] == "pending" && card["runId"] != nil && card["nodeId"] != nil {
			err = s.recordLinkOutcome(tx, card, outcome, true)
			if err != nil {
				return mcpToolFailure("orchestration_error", "Could not close the link request: "+err.Error())
			}
		}
		return linkCardResult(outcome)
	}
	if card != nil {
		return linkCardResult(card)
	}
	runs, err := storedObjects(tx, "OrchestrationV2RunJson", `SELECT payload_json FROM orchestration_v2_projection_runs
		WHERE thread_id=? AND status IN ('preparing','starting','running','waiting') ORDER BY ordinal DESC LIMIT 1`, caller.thread)
	if err != nil {
		return mcpToolFailure("orchestration_error", "Unable to read the link request: "+err.Error())
	}
	if len(runs) == 0 || runs[0]["rootNodeId"] == nil || runs[0]["providerInstanceId"] != caller.provider {
		return mcpToolFailure("parent_not_active", "Asking to link an environment requires an active run owned by this MCP provider session.")
	}
	r := runs[0]
	command := sidebarCommand{id: "command:mcp:" + namespace + ":link-pending:" + key, op: "link_request.record", thread: caller.thread}
	recordError := func(err error) object {
		return mcpToolFailure("orchestration_error", "Could not record the link request: "+err.Error())
	}
	if replay, err := command.replay(tx); err != nil {
		return recordError(err)
	} else if replay != nil {
		return linkCardResult(object{"linkStatus": "pending", "id": id})
	}
	var stopped bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items
	 WHERE thread_id=? AND run_id=? AND type='run_interrupt_request')`, caller.thread, r["id"]).Scan(&stopped)
	if err != nil {
		return recordError(err)
	}
	if stopped {
		seq, err := threadSequence(tx, caller.thread)
		if err != nil {
			return recordError(err)
		}
		cause := command.dispatchCause("Run " + rawString(r, "id") + " is not active.")
		_, err = command.reject(tx, now(), seq, cause, rawString(cause, "cause"))
		var rejected *rpcFailure
		if errors.As(err, &rejected) && rejected.value["cause"] != nil && asObject(rejected.value["cause"])["name"] == "OrchestratorDispatchError" {
			return recordError(errors.New(rawString(cause, "message")))
		}
		return recordError(err)
	}
	var turnID *string
	err = tx.QueryRow(`SELECT provider_turn_id FROM orchestration_v2_projection_provider_turns
		WHERE thread_id=?1 AND (run_attempt_id=?2 OR provider_turn_id=(
			SELECT provider_turn_id FROM orchestration_v2_projection_run_attempts WHERE attempt_id=?2
		)) ORDER BY (run_attempt_id=?2) DESC, ordinal DESC LIMIT 1`, caller.thread, r["activeAttemptId"]).Scan(&turnID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return mcpToolFailure("orchestration_error", err.Error())
	}
	ts := now()
	card = object{"type": "link_request", "id": id, "threadId": caller.thread, "runId": r["id"], "nodeId": r["rootNodeId"], "providerThreadId": r["providerThreadId"], "providerTurnId": turnID, "nativeItemRef": nil, "parentItemId": nil, "reason": "", "title": "Link an environment", "status": "waiting", "linkStatus": "pending", "startedAt": ts, "updatedAt": ts, "completedAt": nil}
	for _, k := range []string{"url", "reason", "environmentId", "hint", "requestedAccess"} {
		if v, ok := args[k].(string); ok {
			card[k] = strings.Trim(v, jsWhitespace)
		}
	}
	if card["url"] != nil {
		card["title"] = card["url"]
	}
	changes := []threadChange{{"turn-item.updated", ts, card, changeMeta(r["id"], r["rootNodeId"], caller.provider, nil), nil}}
	if _, err = command.commitChanges(tx, changes, ts, 0); err != nil {
		return recordError(err)
	}
	s.signalStream("thread/"+caller.thread, false)
	s.signalStream("shell", false)
	return linkCardResult(card)
}
