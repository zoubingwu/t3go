package server

import (
	"database/sql"
	"maps"
	"slices"
)

type guestShareChange struct{ released []string }

func (g *guestShareChange) apply(t, input object, ts string) (string, object, string, error) {
	before := asObject(t["guestShare"])
	var after object
	if input["type"] == "thread.guest-message.dismiss" {
		var detail string
		after, detail = dismissGuestMessage(before, rawString(input, "guestMessageId"))
		if detail != "" {
			return "", nil, detail, nil
		}
	} else if before == nil {
		return "", nil, "", nil
	}
	g.released = releasedGuestAttachmentIDs(before, after)
	t["guestShare"], t["updatedAt"] = nil, ts
	if after != nil {
		t["guestShare"] = after
	}
	return "thread.guest-share-updated", t, "", nil
}

func dismissGuestMessage(share object, id string) (object, string) {
	if share == nil {
		return nil, "This thread has no guest link."
	}
	messages := arrayField(share, "messages")
	idx := slices.IndexFunc(messages, func(m any) bool { return asObject(m)["id"] == id })
	if idx < 0 || asObject(messages[idx])["status"] != "pending" {
		return nil, "Guest message " + id + " is not pending."
	}
	after := maps.Clone(share)
	// A share keeps every unanswered message and the newest twenty resolved messages.
	kept := make([]any, 0, len(messages))
	resolved := 0
	for _, v := range slices.Backward(messages) {
		msg := asObject(v)
		if msg["id"] == id {
			msg = maps.Clone(msg)
			msg["status"] = "dismissed"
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
	return after, ""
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
