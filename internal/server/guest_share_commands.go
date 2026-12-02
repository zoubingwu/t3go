package server

import (
	"database/sql"
	"maps"
	"slices"
	"time"
)

type guestShareChange struct{ released []string }

func (g *guestShareChange) apply(t, input object, ts string) (string, object, string, error) {
	before := asObject(t["guestShare"])
	var after object
	switch input["type"] {
	case "thread.guest-share.open":
		if t["archivedAt"] != nil {
			return "", nil, "Archived threads cannot be shared.", nil
		}
		for _, msg := range arrayField(before, "messages") {
			if asObject(msg)["status"] == "pending" {
				return "", nil, "Answer or dismiss waiting guest messages before replacing this link.", nil
			}
		}
		after = object{"id": input["shareId"], "host": input["host"], "createdAt": ts, "expiresAt": input["expiresAt"], "guestName": nil, "messages": []any{}}
	case "thread.guest-share.redeem":
		at, _ := time.Parse(time.RFC3339Nano, ts)
		if before == nil || before["id"] != input["shareId"] || guestShareExpired(before, at) {
			return "", nil, guestAccessMessages["inactive"], nil
		}
		if before["guestName"] != nil {
			return "", nil, guestAccessMessages["used"], nil
		}
		after = maps.Clone(before)
		after["guestName"] = input["guestName"]
	case "thread.guest-message.dismiss":
		var detail string
		after, _, detail = resolveGuestMessage(before, rawString(input, "guestMessageId"), "dismissed")
		if detail != "" {
			return "", nil, detail, nil
		}
	case "thread.guest-share.close":
		if before == nil {
			return "", nil, "", nil
		}
	}
	g.released = releasedGuestAttachmentIDs(before, after)
	t["guestShare"], t["updatedAt"] = nil, ts
	if after != nil {
		t["guestShare"] = after
	}
	return "thread.guest-share-updated", t, "", nil
}

func resolveGuestMessage(share object, id, status string) (object, object, string) {
	if share == nil {
		return nil, nil, "This thread has no guest link."
	}
	messages := arrayField(share, "messages")
	idx := slices.IndexFunc(messages, func(m any) bool { return asObject(m)["id"] == id })
	if idx < 0 || asObject(messages[idx])["status"] != "pending" {
		return nil, nil, "Guest message " + id + " is not pending."
	}
	after := maps.Clone(share)
	// A share keeps every unanswered message and the newest twenty resolved messages.
	kept := make([]any, 0, len(messages))
	resolved := 0
	for _, v := range slices.Backward(messages) {
		msg := asObject(v)
		if msg["id"] == id {
			msg = maps.Clone(msg)
			msg["status"] = status
		}
		if msg["status"] != "pending" {
			if resolved == 20 {
				continue
			}
			resolved++
		}
		kept = append(kept, msg)
	}
	slices.Reverse(kept)
	after["messages"] = kept
	return after, asObject(messages[idx]), ""
}

func releasedGuestAttachmentIDs(before, after object) []string {
	keep := map[string]bool{}
	if after != nil && after["id"] == before["id"] {
		for _, v := range arrayField(after, "messages") {
			msg := asObject(v)
			if msg["status"] == "dismissed" {
				continue
			}
			for _, a := range arrayField(msg, "attachments") {
				keep[rawString(asObject(a), "id")] = true
			}
		}
	}
	var ids []string
	for _, v := range arrayField(before, "messages") {
		msg := asObject(v)
		if msg["status"] != "pending" {
			continue
		}
		for _, a := range arrayField(msg, "attachments") {
			if id := rawString(asObject(a), "id"); !keep[id] {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func (c sidebarCommand) enqueueGuestCleanup(tx *sql.Tx, ids []string, ts string) error {
	if len(ids) == 0 {
		return nil
	}
	req := object{"type": "attachment.cleanup", "attachmentIds": ids}
	return insertLocalEffect(tx, c, "attachment.cleanup", req, "effect:"+c.id+":guest-attachment.cleanup", ts)
}

// Resolve against the same transaction that will persist the dispatch. The owner supplies
// the message ID. Its text, attachments and attribution belong to the pending guest record.
func planGuestSend(thread, cmd object, ts string) (*threadChange, string) {
	id := rawString(cmd, "guestMessageId")
	if id == "" {
		delete(asObject(cmd["context"]), "guest")
		return nil, ""
	}
	next, msg, detail := resolveGuestMessage(asObject(thread["guestShare"]), id, "sent")
	if detail != "" {
		return nil, detail
	}
	name := rawString(next, "guestName")
	if name == "" {
		name = "Guest"
	}
	text := rawString(msg, "text")
	guest := object{"guestMessageId": id, "shareId": next["id"], "name": name, "text": text}
	cmd["text"] = "Message from guest " + name + ", sent by the owner:\n\n" + text
	cmd["context"] = object{"version": 1, "records": []any{}, "guest": guest}
	items := arrayField(msg, "attachments")
	if items == nil {
		items = []any{}
	}
	cmd["attachments"] = items
	thread["guestShare"], thread["updatedAt"] = next, ts
	snapshot := maps.Clone(thread)
	return &threadChange{"thread.guest-share-updated", ts, snapshot, changeMeta(nil, nil, thread["providerInstanceId"], nil), snapshot}, ""
}
