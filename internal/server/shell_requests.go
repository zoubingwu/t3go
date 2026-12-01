package server

func shellStoredRecord(thread object, field, schema string) (object, error) {
	if thread[field] == nil {
		return nil, nil
	}
	raw := []byte(rawString(thread, field))
	v, _ := decodeStoredJSON(schema, raw).(object)
	if v == nil {
		return nil, &projectionSchemaError{schema, raw}
	}
	return v, nil
}

func shellPendingRequest(thread object) (object, error) {
	var latest object
	var latestUpdated int64
	userAt, hasUser := legacyTime(rawString(thread, "latestUserAuthoredMessageAt"))
	for _, field := range []string{"_secret", "_link"} {
		card, err := shellStoredRecord(thread, field, "OrchestrationV2TurnItemJson")
		if err != nil {
			return nil, err
		}
		if card == nil {
			continue
		}
		created := rawString(card, "startedAt")
		if created == "" {
			created = rawString(card, "updatedAt")
		}
		started, _ := legacyTime(created)
		if card["type"] == "link_request" && hasUser && userAt > started {
			continue
		}
		updated, _ := legacyTime(rawString(card, "updatedAt"))
		if latest == nil || updated > latestUpdated {
			latest = card
			latestUpdated = updated
		}
	}
	req, err := shellStoredRecord(thread, "_request", "OrchestrationV2RuntimeRequestJson")
	if err != nil {
		return nil, err
	}
	var pending object
	if req != nil {
		pending = object{"id": req["id"], "kind": req["kind"], "createdAt": req["createdAt"], "blocking": asObject(req["responseCapability"])["type"] != "message"}
	}
	if latest["nodeId"] == nil || pending != nil && pending["kind"] != "user_input" {
		return pending, nil
	}
	at := rawString(latest, "startedAt")
	if at == "" {
		at = rawString(latest, "updatedAt")
	}
	cardAt, _ := legacyTime(at)
	reqAt, hasReq := legacyTime(rawString(pending, "createdAt"))
	if hasReq && reqAt > cardAt {
		return pending, nil
	}
	return object{"id": latest["id"], "kind": "user_input", "createdAt": at, "blocking": true, "userOnly": true}, nil
}
