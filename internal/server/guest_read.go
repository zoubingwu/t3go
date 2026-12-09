package server

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"

	"t3go/internal/httpbody"
)

func (s *Server) guestRead(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	param := "item"
	switch r.URL.Path {
	case "/api/guest/media":
		param = "path"
	case "/api/guest/history":
		param = "cursor"
	case "/api/guest/attachment":
		param = "id"
	}
	value := r.URL.Query().Get(param)
	if value == "" {
		guestBadRequest(w)
		return
	}
	claims, reason := s.authorizeGuest(r.Context(), s.guestSessionToken(r), false)
	if reason != "" {
		guestError(w, reason)
		return
	}
	switch param {
	case "path":
		s.guestMedia(w, r, claims, value)
	case "id":
		s.guestAttachment(w, r, claims, value)
	case "item":
		if r.URL.Path == "/api/guest/command-output" {
			s.guestCommandOutput(w, r, claims, value)
			return
		}
		item, err := s.guestThreadItem(claims.Thread, value)
		if err != nil || item == nil {
			guestError(w, "unavailable")
			return
		}
		if r.URL.Path == "/api/guest/render" {
			s.guestRender(w, r, item)
			return
		}
		omitGuestFileText(item)
		response(w, 200, object{"item": detailItem(item)})
	case "cursor":
		cursor, err := decodeCursor(value)
		if err != nil {
			guestError(w, "unavailable")
			return
		}
		page, err := s.historyPage(claims.Thread, cursor, "", "", false, false)
		if err != nil {
			guestError(w, "unavailable")
			return
		}
		for _, row := range page["items"].([]object) {
			s.guestImages.remember(claims.Share, asObject(row["item"]))
			omitGuestFileText(asObject(row["item"]))
		}
		response(w, 200, page)
	}
}

func omitGuestFileText(item object) {
	if item["type"] == "file_change" {
		delete(item, "diffStr")
		delete(item, "oldStr")
		delete(item, "newStr")
	}
}

func (s *Server) guestThreadItem(thread, id string) (object, error) {
	if err := s.ensureLegacyTranscript(thread); err != nil {
		return nil, err
	}
	item, err := s.storedTurnItem(thread, id)
	if err != nil || item != nil {
		return item, err
	}
	tx, err := s.exportReaders.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p, err := threadRow(tx, thread)
	if err != nil || p["forkedFrom"] == nil {
		return nil, err
	}
	index, err := readHistoryIndex(tx, thread, map[string]bool{})
	if err != nil {
		return nil, err
	}
	for _, row := range index["visibleTurnItems"].([]object) {
		if row["sourceItemId"] == id {
			rows, err := materializeHistory(tx, []object{row})
			if err != nil {
				return nil, err
			}
			if len(rows) > 0 {
				return asObject(rows[0]["item"]), nil
			}
		}
	}
	return nil, nil
}

func guestAttachmentByID(items []any, id string) object {
	for _, v := range items {
		a := asObject(v)
		if a["id"] == id {
			return a
		}
	}
	return nil
}

func (s *Server) findGuestAttachment(ctx context.Context, claims guestClaims, id string) (object, error) {
	if err := s.ensureLegacyTranscript(claims.Thread); err != nil {
		return nil, err
	}
	tx, err := s.exportReaders.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t, err := threadRow(tx, claims.Thread)
	if err != nil {
		return nil, err
	}
	share := asObject(t["guestShare"])
	if share["id"] != claims.Share || t["archivedAt"] != nil || t["deletedAt"] != nil {
		return nil, nil
	}
	for _, v := range arrayField(share, "messages") {
		msg := asObject(v)
		if msg["status"] != "dismissed" {
			if a := guestAttachmentByID(arrayField(msg, "attachments"), id); a != nil {
				return a, nil
			}
		}
	}
	var raw []byte
	err = tx.QueryRowContext(ctx, `SELECT m.payload_json FROM orchestration_v2_projection_messages m
 WHERE m.thread_id=? AND EXISTS (SELECT 1 FROM json_each(m.payload_json,'$.attachments') a WHERE json_extract(a.value,'$.id')=?) ORDER BY m.created_at,m.message_id LIMIT 1`, claims.Thread, id).Scan(&raw)
	if err == nil {
		msg, _ := decodeStoredJSON("OrchestrationV2ConversationMessageJson", raw).(object)
		return guestAttachmentByID(arrayField(msg, "attachments"), id), nil
	}
	if err != sql.ErrNoRows || t["forkedFrom"] == nil {
		return nil, err
	}
	index, err := readHistoryIndex(tx, claims.Thread, map[string]bool{})
	if err != nil {
		return nil, err
	}
	var sources []historySource
	for _, r := range index["visibleTurnItems"].([]object) {
		if item := asObject(r["item"]); item["type"] == "user_message" && item["threadId"] == r["sourceThreadId"] {
			sources = append(sources, historySourceOf(r))
		}
	}
	err = tx.QueryRowContext(ctx, `SELECT i.payload_json FROM json_each(?) s JOIN orchestration_v2_projection_turn_items i
 ON i.thread_id=json_extract(s.value,'$.t') AND i.turn_item_id=json_extract(s.value,'$.i')
 WHERE EXISTS (SELECT 1 FROM json_each(i.payload_json,'$.attachments') a WHERE json_extract(a.value,'$.id')=?) LIMIT 1`, jsonValue(sources), id).Scan(&raw)
	if err != nil {
		return nil, err
	}
	item, _ := decodeStoredJSON("OrchestrationV2TurnItemJson", raw).(object)
	return guestAttachmentByID(arrayField(item, "attachments"), id), nil
}

func (s *Server) guestAttachment(w http.ResponseWriter, r *http.Request, claims guestClaims, id string) {
	a, err := s.findGuestAttachment(r.Context(), claims, id)
	path := attachmentRelative(a)
	if err != nil || path == "" {
		guestError(w, "unavailable")
		return
	}
	file, err := s.openAttachmentFile(path)
	if err != nil {
		guestError(w, "unavailable")
		return
	}
	defer file.Close()
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	mime := rawString(a, "mimeType")
	if a["type"] != "image" || !nativeImageMIME(mime) {
		mime = "application/octet-stream"
		w.Header().Set("Content-Disposition", downloadDisposition(rawString(a, "name")))
	}
	w.Header().Set("Content-Type", mime)
	serveGuestFile(w, r, file)
}

func (s *Server) guestRender(w http.ResponseWriter, r *http.Request, item object) {
	if item["type"] != "dynamic_tool" || !isHTMLRenderTool(rawString(item, "toolName")) {
		guestError(w, "unavailable")
		return
	}
	out := compactToolOutput(item["output"])
	id := rawString(asObject(out["htmlRender"]), "attachmentId")
	match := attachmentID.FindStringSubmatch(id)
	if out["isError"] == true || match == nil || match[1] != attachmentSegment(rawString(item, "threadId")) {
		guestError(w, "unavailable")
		return
	}
	path, _ := storedAttachment(s.attachmentDir(), id)
	if path == "" {
		guestError(w, "unavailable")
		return
	}
	file, err := s.openAttachmentFile(path)
	if err != nil {
		guestError(w, "unavailable")
		return
	}
	defer file.Close()
	w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-popups allow-downloads")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Accept-Ranges", "bytes")
	serveGuestFile(w, r, file)
}

func serveGuestFile(w http.ResponseWriter, r *http.Request, file *os.File) {
	info, err := file.Stat()
	if err != nil {
		w.WriteHeader(500)
		return
	}
	w.Header().Set("ETag", fmt.Sprintf(`"%x-%x"`, info.Size(), info.ModTime().UnixMilli()))
	w.Header().Set("Last-Modified", info.ModTime().UTC().Format(http.TimeFormat))
	httpbody.Stream(w, r, 200, info.Size(), file)
}
