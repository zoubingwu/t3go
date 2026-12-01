package server

import (
	"database/sql"
	"slices"
)

func (c sidebarCommand) reorderQueue(tx *sql.Tx, input object, ts string) ([]threadChange, string, error) {
	runs, byID, err := queueInputs(tx, c.thread)
	if err != nil {
		return nil, "", err
	}
	queued := slices.DeleteFunc(runs, func(r object) bool { return r["status"] != "queued" })
	var moving object
	var automatic, manual []object
	for _, r := range queueDeliveryOrder(queued, byID) {
		if r["id"] == input["runId"] {
			moving = r
			continue
		}
		if byID[rawString(r, "userMessageId")]["delegatedCompletion"] != nil {
			automatic = append(automatic, r)
		} else {
			manual = append(manual, r)
		}
	}
	if moving == nil {
		return nil, "Run " + rawString(input, "runId") + " is not queued.", nil
	}
	msg := byID[rawString(moving, "userMessageId")]
	if msg["delegatedCompletion"] != nil || msg["notification"] != nil {
		return nil, "Automatic completion deliveries cannot be reordered.", nil
	}
	before := input["beforeRunId"]
	index := len(manual)
	if before != nil {
		matches := func(r object) bool { return r["id"] == before }
		if slices.ContainsFunc(automatic, matches) {
			return nil, "Queued messages cannot be reordered ahead of automatic completion delivery.", nil
		}
		index = slices.IndexFunc(manual, matches)
		if index < 0 {
			return nil, "Queue target " + rawString(input, "beforeRunId") + " is not queued.", nil
		}
	}
	ordered := append(automatic, slices.Insert(manual, index, moving)...)
	var changes []threadChange
	for i, r := range ordered {
		if r["queuePosition"] == float64(i+1) {
			continue
		}
		r["queuePosition"] = i + 1
		changes = append(changes, threadChange{"run.updated", ts, r, changeMeta(r["id"], r["rootNodeId"], r["providerInstanceId"], nil), nil})
	}
	if len(changes) == 0 {
		return nil, "Command produced no domain events.", nil
	}
	return changes, "", nil
}
