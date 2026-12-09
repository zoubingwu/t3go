package server

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"t3go/internal/codex"
)

type handoffStartError struct {
	error
	message string
}

func (t *turn) recordHandoffFailure(tx *sql.Tx, failure *handoffStartError) error {
	ts := now()
	providerTurn := "provider-turn:provider:" + t.driver + ":native-turn:" + launchIDPart("failed:"+rawString(t.run, "activeAttemptId"))
	item := object{
		"id":       "turn-item:provider:" + t.driver + ":native-item:" + launchIDPart("terminal-failure:"+providerTurn),
		"threadId": t.thread["id"], "runId": t.run["id"], "nodeId": t.run["rootNodeId"],
		"providerThreadId": t.run["providerThreadId"], "providerTurnId": providerTurn, "nativeItemRef": nil, "parentItemId": nil,
		"type": "error", "title": "Provider error", "status": "failed", "startedAt": ts, "updatedAt": ts, "completedAt": ts,
		"failure": object{"class": "provider_error", "message": failure.message, "code": nil, "retryable": nil},
	}
	meta := changeMeta(t.run["id"], t.run["rootNodeId"], t.run["providerInstanceId"], nil)
	return storeSystemThreadChange(tx, rawString(t.thread, "id"), threadChange{"turn-item.updated", ts, item, meta, nil})
}

type handoffDelivery struct {
	pending  []object
	selected selectedHistory
	inline   string
}

func (t *turn) saveHandoffDelivery(d *handoffDelivery, native, status string) error {
	tx, err := t.s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := t.checkStart(tx); err != nil {
		return err
	}
	keep := map[any]bool{}
	for _, m := range d.selected.messages {
		keep[m["itemId"]] = true
	}
	omitted := map[string]bool{}
	for _, id := range d.selected.omitted {
		omitted[id] = true
	}
	for _, p := range d.pending {
		h := maps.Clone(p)
		if status != "" {
			history := asObject(h["history"])
			ids, missed := []any{}, slices.Clone(arrayField(history, "omittedItemIds"))
			if missed == nil {
				missed = []any{}
			}
			for _, value := range arrayField(history, "messages") {
				id := rawString(asObject(value), "itemId")
				if keep[id] {
					ids = append(ids, id)
				} else if omitted[id] {
					missed = append(missed, id)
				}
			}
			h["delivery"] = object{"nativeThreadId": native, "status": status, "runId": t.run["id"], "itemIds": ids, "omittedItemIds": missed}
		}
		ts := now()
		h["updatedAt"] = ts
		if err := storeSystemThreadChange(tx, rawString(t.thread, "id"), threadChange{"context-handoff.updated", ts, h, changeMeta(t.run["id"], nil, t.run["providerInstanceId"], nil), nil}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	t.changed()
	return nil
}

func (t *turn) promptWithHistory(client *codex.Client, native, input string) (string, *handoffDelivery, error) {
	prompt := withMessageSender(t.messageOrigin, projectMessageContext(input, t.messageContext))
	delivery, err := t.deliverHistory(client, native, prompt, handoffSlashCommand(input))
	if delivery != nil {
		prompt = delivery.inline + "\n\nUser message:\n" + prompt
	}
	return prompt, delivery, err
}

func (t *turn) deliverHistory(client *codex.Client, native, prompt string, slash bool) (*handoffDelivery, error) {
	if client == nil && slash {
		return nil, nil
	}
	thread := rawString(t.thread, "id")
	all, err := storedObjects(t.s.exportReaders, "OrchestrationV2ContextHandoffJson", `SELECT h.payload_json FROM orchestration_v2_projection_context_handoffs h
 JOIN orchestration_v2_projection_context_transfers x ON x.context_transfer_id=json_extract(h.payload_json,'$.transferId') AND x.type IN ('provider_handoff','fork','merge_back')
 JOIN orchestration_v2_projection_runs r ON r.run_id=h.target_run_id
 WHERE h.thread_id=? AND h.to_provider_thread_id=? AND h.status='ready' AND (h.target_run_id=? OR
 (json_extract(h.payload_json,'$.delivery.nativeThreadId')=? AND json_extract(h.payload_json,'$.delivery.status') IN ('injected','inline')) OR
 ((r.status IN ('failed','cancelled','interrupted') OR r.status='completed' AND EXISTS (SELECT 1 FROM orchestration_v2_projection_messages m WHERE m.message_id=json_extract(r.payload_json,'$.userMessageId') AND ltrim(json_extract(m.payload_json,'$.text')) LIKE '/%')) AND coalesce(json_extract(h.payload_json,'$.delivery.status'),'pending')='pending'))
 ORDER BY h.rowid`, thread, t.run["providerThreadId"], t.run["id"], native)
	if err != nil {
		return nil, err
	}
	d := &handoffDelivery{}
	seen := map[any]bool{}
	for _, h := range all {
		previous := asObject(h["delivery"])
		if previous["nativeThreadId"] == native && previous["status"] != "pending" {
			for _, id := range arrayField(previous, "itemIds") {
				seen[id] = true
			}
		} else {
			d.pending = append(d.pending, h)
		}
	}
	if len(d.pending) == 0 {
		return nil, nil
	}
	var headers, strategies, legacy, prior []string
	var messages []object
	count := 0
	for _, h := range d.pending {
		history := asObject(h["history"])
		strategy := rawString(h, "strategy")
		if !slices.Contains(strategies, strategy) {
			strategies = append(strategies, strategy)
		}
		coverage := rawString(history, "coverage")
		if history == nil {
			r := asObject(h["coveredRunOrdinals"])
			coverage = fmt.Sprintf("From thread %s, runs %v-%v. Recover history with t3_thread_read, view=activity, afterPosition=-1; paginate with afterPosition=nextPosition, and use itemId/textOffset for long items.", h["threadId"], r["from"], r["to"])
			legacy = append(legacy, rawString(h, "summaryText"))
		}
		if strategy == "fork_delta_summary" {
			strategy = "merge_back / fork_delta_summary"
		}
		headers = append(headers, fmt.Sprintf("Context handoff (%s):\n%s", strategy, coverage))
		for _, v := range arrayField(history, "messages") {
			m := asObject(v)
			if !seen[m["itemId"]] {
				seen[m["itemId"]] = true
				messages = append(messages, m)
			}
		}
		count += int(queueNumber(history, "omittedItems"))
		for _, v := range arrayField(history, "omittedItemIds") {
			if id, ok := v.(string); ok {
				prior = append(prior, id)
			}
		}
	}

	var window, used int
	err = t.s.exportReaders.QueryRow(`SELECT min(coalesce(json_extract(payload_json,'$.contextUsage.maxTokens'),128000),coalesce(json_extract(payload_json,'$.contextUsage.autoCompactThreshold'),2147483647)),coalesce(json_extract(payload_json,'$.contextUsage.usedTokens'),0) FROM orchestration_v2_projection_provider_threads WHERE provider_thread_id=?`, t.run["providerThreadId"]).Scan(&window, &used)
	if err != nil {
		return nil, err
	}
	current := int(jsStringBytes(prompt))
	for _, v := range t.attachments {
		if asObject(v)["type"] == "image" {
			current += 8192
		} else {
			current += 4096
		}
	}
	budget := max(0, min(handoffTokenCap(), window-used-current-min(max(16000, (window+3)/4), (window+1)/2)))
	coverage := strings.Join(headers, "\n")
	if (selectedHistory{context: coverage}).cost() > min(4000, budget/2) {
		coverage = fmt.Sprintf("Context handoff (%s). %d handoff records; detailed coverage references omitted. Recover an omitted item only when the request needs it, with t3_thread_read({threadId:\"%s\",view:\"activity\",itemId:\"<omitted item ID>\",maxCharsPerItem:4000}); continue long text with textOffset=nextTextOffset until null. Follow fork/handoff source references in activity. Items included below need no read.", strings.Join(strategies, ", "), len(d.pending), thread)
	}
	if old := strings.Join(legacy, "\n\n"); old != "" && (selectedHistory{context: coverage + "\n" + old}).cost()+512 <= budget {
		coverage += "\n" + old
	}
	d.selected = selectHistory(messages, coverage, prior, count, budget)
	if d.selected.cost() > budget {
		if slash {
			return nil, nil
		}
		const message = "The request leaves too little context for a provider handoff. Shorten the request or use a larger-context model; the current request has not been truncated."
		return nil, &handoffStartError{errors.New(message), message}
	}
	if err = t.saveHandoffDelivery(d, native, "pending"); err != nil {
		return nil, err
	}
	if client != nil {
		_, err = client.Call("thread/inject_items", object{"threadId": native, "items": d.selected.frames()})
		if err == nil {
			return nil, t.saveHandoffDelivery(d, native, "injected")
		}
		var failure *codex.RequestError
		if !errors.As(err, &failure) {
			return nil, err
		}
		if failure.Code != -32601 {
			return nil, &handoffStartError{err, "The provider could not start this turn. Retry the turn; if it keeps failing, check the provider setup and server logs."}
		}
	}
	if slash {
		return nil, t.saveHandoffDelivery(d, native, "")
	}
	d.inline = d.selected.summary()
	return d, nil
}

func handoffSlashCommand(text string) bool {
	text = strings.TrimLeft(text, jsWhitespace)
	if len(text) < 2 || text[0] != '/' {
		return false
	}
	word := strings.FieldsFunc(text[1:], func(r rune) bool { return strings.ContainsRune(jsWhitespace, r) })
	return len(word) > 0 && strings.HasPrefix(text[1:], word[0]) && !strings.Contains(word[0], "/")
}
