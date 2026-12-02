package server

import (
	"context"
	"database/sql"
)

func scheduledTaskError(id, message string, cause object) error {
	failure := object{"_tag": "ScheduledTaskError", "message": message}
	if id != "" {
		failure["taskId"] = id
	}
	if cause != nil {
		failure["cause"] = cause
	}
	return &rpcFailure{failure}
}

func (s *Server) webhookDeliveries(ctx context.Context, input object, detail bool) (object, error) {
	id := rawString(input, "id")
	columns := `d.delivery_id, d.task_id, d.received_at, d.method, d.headers_json, d.body_bytes,
		d.outcome, d.signature_verified, d.missing_fields_json, d.error,
		EXISTS (SELECT 1 FROM scheduled_task_webhook_pending p
			WHERE p.delivery_id = d.delivery_id AND p.state IN ('pending', 'dispatching'))`
	filter := " WHERE d.task_id = ?"
	args := []any{id}
	message := "Could not list webhook deliveries."
	if detail {
		columns += ", d.query, d.body, d.body_truncated, d.rendered_prompt"
		filter += " AND d.delivery_id = ?"
		args = append(args, input["deliveryId"])
		message = "Could not load webhook delivery."
	}
	if input["acceptAnyOutcome"] != true {
		filter += " AND d.outcome IN ('accepted','dispatch_failed','rejected_signature','disabled','rate_limited','expired')"
	}
	rows, err := s.exportReaders.QueryContext(ctx, "SELECT "+columns+" FROM scheduled_task_webhook_deliveries d"+filter+" ORDER BY d.received_at DESC, d.rowid DESC", args...)
	if err != nil {
		return nil, scheduledTaskError(id, message, sqliteReadFailure(err))
	}
	defer rows.Close()
	list := []object{}
	for rows.Next() {
		item, err := scanWebhookDelivery(rows, detail)
		if err != nil {
			return nil, scheduledTaskError(id, message, sqliteReadFailure(err))
		}
		if detail {
			return object{"delivery": item}, nil
		}
		list = append(list, item)
	}
	if err := rows.Err(); err != nil {
		return nil, scheduledTaskError(id, message, sqliteReadFailure(err))
	}
	if detail {
		return nil, scheduledTaskError(id, "Webhook delivery not found.", nil)
	}
	return object{"deliveries": list}, nil
}

func scanWebhookDelivery(rows *sql.Rows, detail bool) (object, error) {
	var id, task, receivedAt, method, headersJSON, outcome, missingJSON, query, body string
	var bodyBytes, verified, pending, truncated int64
	var failure, prompt *string
	fields := []any{&id, &task, &receivedAt, &method, &headersJSON, &bodyBytes, &outcome, &verified, &missingJSON, &failure, &pending}
	if detail {
		fields = append(fields, &query, &body, &truncated, &prompt)
	}
	if err := rows.Scan(fields...); err != nil {
		return nil, err
	}
	headers := asObject(legacyDecode("WebhookDeliveryHeaders", headersJSON))
	if headers == nil {
		headers = object{}
	}
	missing := legacyDecode("WebhookDeliveryMissingFields", missingJSON)
	if missing == nil {
		missing = []string{}
	}
	item := object{"id": id, "taskId": task, "receivedAt": receivedAt, "method": method,
		"contentType": headers["content-type"], "bodyBytes": bodyBytes, "outcome": outcome,
		"signatureVerified": verified == 1, "pendingWindow": outcome == "accepted" && pending == 1,
		"missingFields": missing, "error": failure}
	if detail {
		item["query"], item["headers"], item["body"] = query, headers, body
		item["bodyTruncated"], item["renderedPrompt"] = truncated == 1, prompt
	}
	return item, nil
}
