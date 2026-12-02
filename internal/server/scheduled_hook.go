package server

import (
	"bytes"

	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

type scheduledHooks struct {
	mu    sync.Mutex
	tasks map[string]*hookWindow
}

type hookWindow struct {
	lastUse                             time.Time
	created                             string
	refused, runs, filtered, duplicates hookRate
	queue                               []hookJob
	working                             bool
	immediate                           int
}

type hookRate struct {
	times  []int64
	logged bool
}

func (w *hookRate) reserve(now int64, limit int) (allowed, log bool) {
	w.times = slices.DeleteFunc(w.times, func(t int64) bool { return t <= now-60000 })
	if len(w.times) >= limit {
		first := !w.logged
		w.logged = true
		return false, first
	}
	w.times = append(w.times, now)
	w.logged = false
	return true, true
}

type hookReply struct {
	status  int
	outcome string
	body    object
}

func hookError(code int, outcome, reason string) hookReply {
	return hookReply{code, outcome, object{"error": reason}}
}
func hookAccepted(id, outcome string) hookReply {
	return hookReply{202, outcome, object{"deliveryId": id}}
}

type hookDelivery struct {
	id, taskID, received string
	payload              hookExpressions
	raw                  []byte
	verified             bool
}

func (d *hookDelivery) log(tx *sql.Tx, outcome string, missing []string, prompt, problem *string) error {
	if missing == nil {
		missing = []string{}
	}
	body, truncated := d.logBody()
	if prompt != nil {
		v := utf16Prefix(*prompt, 65536)
		prompt = &v
	}
	_, err := tx.Exec(`INSERT INTO scheduled_task_webhook_deliveries(delivery_id,task_id,received_at,method,query,headers_json,body,body_bytes,body_truncated,outcome,signature_verified,missing_fields_json,rendered_prompt,error)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(delivery_id) DO UPDATE SET outcome=excluded.outcome, signature_verified=excluded.signature_verified, missing_fields_json=excluded.missing_fields_json, rendered_prompt=excluded.rendered_prompt,error=excluded.error`, d.id, d.taskID, d.received, d.payload.Method, redactHookQuery(d.payload.Query), jsJSON(d.payload.redactedHeaders()), body, len(d.raw), truncated, outcome, d.verified, jsJSON(missing), prompt, problem)
	if err != nil {
		return err
	}
	return pruneHookLog(tx, d.taskID, outcome, problem)
}

func pruneHookLog(tx *sql.Tx, taskID, outcome string, problem *string) error {
	bucket, limit := "main", 50
	if outcome == "filtered" {
		bucket, limit = "filtered", 20
	}
	if outcome == "duplicate" || outcome == "coalesced" || outcome == "rate_limited" || problem != nil && *problem == hookTooLong {
		bucket, limit = "dedupe", 20
	}
	const group = `CASE WHEN outcome='filtered' THEN 'filtered' WHEN outcome IN ('duplicate','coalesced','rate_limited') OR error='The filled-in prompt is too long.' THEN 'dedupe' ELSE 'main' END`
	_, err := tx.Exec(`DELETE FROM scheduled_task_webhook_deliveries WHERE rowid IN (SELECT rowid FROM scheduled_task_webhook_deliveries WHERE task_id=? AND `+group+`=? ORDER BY received_at DESC,rowid DESC LIMIT -1 OFFSET ?)`, taskID, bucket, limit)
	return err
}

func (d *hookDelivery) logBody() (string, bool) {
	truncated := len(d.raw) > 65536
	body := d.payload.Body
	if truncated {
		part := d.raw[:65536]
		for back := len(part) - 1; back >= len(part)-utf8.UTFMax && back >= 0; back-- {
			if utf8.RuneStart(part[back]) {
				if !utf8.FullRune(part[back:]) {
					part = part[:back]
				}
				break
			}
		}
		body = string(bytes.Runes(bytes.TrimPrefix(part, []byte{0xef, 0xbb, 0xbf})))
	}
	return body, truncated
}
func (d *hookDelivery) replaceLoggedRequest(tx *sql.Tx, owner string) error {
	body, truncated := d.logBody()
	_, err := tx.Exec("UPDATE scheduled_task_webhook_deliveries SET method=?,query=?,headers_json=?,body=?,body_bytes=?,body_truncated=? WHERE delivery_id=?", d.payload.Method, redactHookQuery(d.payload.Query), jsJSON(d.payload.redactedHeaders()), body, len(d.raw), truncated, owner)
	return err
}

const hookTooLong = "The filled-in prompt is too long."

func validHookSignature(signature object, secret *string, headers map[string]string, raw []byte) bool {
	if secret == nil {
		return false
	}
	value, ok := headers[strings.ToLower(rawString(signature, "header"))]
	if !ok {
		return false
	}
	value = strings.Trim(value, jsWhitespace)
	prefix := rawString(signature, "prefix")
	if len(value) < len(prefix) || !strings.EqualFold(value[:len(prefix)], prefix) {
		return false
	}
	tag := value[len(prefix):]
	var got []byte
	var err error
	if signature["encoding"] == "hex" {
		got, err = hex.DecodeString(tag)
	} else {
		got, err = base64.StdEncoding.DecodeString(tag)
	}
	mac := hmac.New(sha256.New, []byte(*secret))
	mac.Write(raw)
	return err == nil && hmac.Equal(mac.Sum(nil), got)
}

func (s *Server) acceptScheduledHook(r *http.Request, raw []byte) (hookReply, error) {
	id := strings.Trim(r.PathValue("hookId"), jsWhitespace)
	missing := hookError(404, "not_found", "hook_not_found")
	if id == "" {
		return missing, nil
	}
	// Reject an unknown credential before reserving the single SQLite writer.
	var token *string
	err := s.exportReaders.QueryRowContext(r.Context(), "SELECT webhook_token FROM scheduled_tasks WHERE task_id=?", id).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return missing, nil
	}
	if err != nil {
		return hookReply{}, err
	}
	if token == nil {
		return missing, nil
	}
	expected := sha256.Sum256([]byte(*token))
	actual := sha256.Sum256([]byte(r.PathValue("token")))
	if !hmac.Equal(expected[:], actual[:]) {
		return missing, nil
	}
	input := webhookInput(r, raw)
	headers := input["headers"].(map[string]string)
	if _, ok := r.Header["Content-Length"]; ok || r.ContentLength > 0 {
		headers["content-length"] = fmt.Sprint(r.ContentLength)
	}
	req := hookPayload{r.Method, "/api/hooks/" + githubURIComponent(r.PathValue("hookId")), r.URL.RawQuery, headers, rawString(input, "body")}
	t := time.Now()
	received := iso(t)
	relay := s.relayDeliveryID(r.Header, r.PathValue("hookId"))
	delivery := "delivery:" + uuid.NewString()
	if relay != "" {
		delivery = "delivery:relay:" + relay
		if ms, ok := legacyTime(r.Header.Get("X-T3-Relay-Received-At")); ok && ms < t.UnixMilli() {
			received = iso(time.UnixMilli(ms))
		}
	}
	d := hookDelivery{id: delivery, taskID: id, received: received, payload: hookExpressions{hookPayload: req}, raw: raw}
	s.hooks.mu.Lock()
	defer s.hooks.mu.Unlock()
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return hookReply{}, err
	}
	defer tx.Rollback()
	var secret *string
	err = tx.QueryRow("SELECT webhook_secret FROM scheduled_tasks WHERE task_id=? AND webhook_token=?", id, *token).Scan(&secret)
	if errors.Is(err, sql.ErrNoRows) {
		return missing, nil
	}
	if err != nil {
		return hookReply{}, err
	}
	task, err := s.scanScheduledTask(tx.QueryRow(scheduledTaskSelect+" WHERE task_id=?", id), s.webhookRelayBase())
	if err != nil {
		return hookReply{}, err
	}
	schedule := asObject(task["schedule"])
	if schedule["type"] != "webhook" {
		return missing, nil
	}
	if relay != "" {
		res, err := tx.Exec("INSERT INTO scheduled_task_webhook_relay_deliveries(relay_delivery_id,task_id,seen_at) VALUES(?,?,?) ON CONFLICT DO NOTHING", relay, id, iso(t))
		if err != nil {
			return hookReply{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return hookAccepted(delivery, "duplicate"), nil
		}
		if _, err := tx.Exec("DELETE FROM scheduled_task_webhook_relay_deliveries WHERE seen_at<?", iso(t.Add(-48*time.Hour))); err != nil {
			return hookReply{}, err
		}
	}
	w := s.hookWindow(task)
	reply, job, err := d.admit(tx, w, task, secret, t)
	if err != nil {
		return hookReply{}, err
	}
	if relay != "" && slices.Contains([]string{"duplicate", "filtered", "rate_limited", "queue_full", "prompt_too_long"}, reply.outcome) {
		if _, err := tx.Exec("DELETE FROM scheduled_task_webhook_relay_deliveries WHERE relay_delivery_id=?", relay); err != nil {
			return hookReply{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return hookReply{}, err
	}
	if job != nil {
		w.immediate++
		w.queue = append(w.queue, *job)
		s.startHookWorker(id, w)
	}
	return reply, nil
}

func (s *Server) hookWindow(task object) *hookWindow {
	if s.hooks.tasks == nil {
		s.hooks.tasks = map[string]*hookWindow{}
	}
	id, created := rawString(task, "id"), rawString(task, "createdAt")
	w := s.hooks.tasks[id]
	if w == nil || w.created != created {
		w = &hookWindow{created: created}
		s.hooks.tasks[id] = w
	}
	w.lastUse = time.Now()
	return w
}

func (d *hookDelivery) admit(tx *sql.Tx, w *hookWindow, task object, secret *string, t time.Time) (hookReply, *hookJob, error) {
	ms := t.UnixMilli()
	rate := func(log bool) (hookReply, *hookJob, error) {
		var err error
		if log {
			err = d.log(tx, "rate_limited", nil, nil, nil)
		}
		return hookError(429, "rate_limited", "rate_limited"), nil, err
	}
	if ok, log := w.refused.reserve(ms, 60); !ok {
		return rate(log)
	}
	refund := func() { w.refused.times = w.refused.times[:len(w.refused.times)-1] }
	schedule := asObject(task["schedule"])
	if task["enabled"] != true {
		return hookError(409, "disabled", "hook_disabled"), nil, d.log(tx, "disabled", nil, nil, nil)
	}
	if sig := asObject(schedule["signature"]); sig != nil {
		if !validHookSignature(sig, secret, d.payload.Headers, d.raw) {
			return hookError(401, "rejected_signature", "invalid_signature"), nil, d.log(tx, "rejected_signature", nil, nil, nil)
		}
		d.verified = true
	}
	if age, ok := schedule["maxDeliveryAgeMinutes"].(float64); ok {
		start, _ := legacyTime(d.received)
		if float64(ms-start) > age*60000 {
			return hookError(410, "expired", "delivery_too_old"), nil, d.log(tx, "expired", nil, nil, nil)
		}
	}
	if problem := d.payload.failedFilter(arrayField(schedule, "filters")); problem != "" {
		refund()
		var err error
		if ok, _ := w.filtered.reserve(ms, 10); ok {
			err = d.log(tx, "filtered", nil, nil, &problem)
		}
		return hookAccepted(d.id, "filtered"), nil, err
	}
	dedupe := asObject(schedule["dedupe"])
	key := func(name string) string {
		template := rawString(dedupe, name)
		if template == "" {
			return ""
		}
		value, missing := d.payload.render(template, "")
		if len(missing) > 0 || value == "" {
			return ""
		}
		return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
	}
	replay := key("replayKey")
	if replay != "" {
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM scheduled_task_webhook_replay_keys WHERE task_id=? AND replay_key=? AND expires_at>?)", d.taskID, replay, ms).Scan(&exists); err != nil {
			return hookReply{}, nil, err
		}
		if exists {
			refund()
			var err error
			if ok, _ := w.duplicates.reserve(ms, 10); ok {
				err = d.log(tx, "duplicate", nil, nil, nil)
			}
			return hookAccepted(d.id, "duplicate"), nil, err
		}
	}
	group := key("coalesceKey")
	owner := ""
	if group != "" {
		err := tx.QueryRow("SELECT delivery_id FROM scheduled_task_webhook_pending WHERE task_id=? AND coalesce_key=? AND state='pending' AND due_at>?", d.taskID, group, ms).Scan(&owner)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return hookReply{}, nil, err
		}
	}
	var prompt string
	var missing []string
	if owner == "" {
		if dedupe == nil && len(w.runs.times) >= 60 && w.runs.times[0] > ms-60000 {
			_, log := w.runs.reserve(ms, 60)
			return rate(log)
		}
		if group == "" {
			prompt, missing = d.payload.render(rawString(task, "prompt"), hex.EncodeToString(peerRandom(6)))
			if jsLength(strings.Trim(prompt, jsWhitespace)) > 120000 {
				msg := hookTooLong
				return hookAccepted(d.id, "prompt_too_long"), nil, d.log(tx, "dispatch_failed", missing, &prompt, &msg)
			}
		}
		var n int
		if err := tx.QueryRow("SELECT COUNT(*) FROM scheduled_task_webhook_pending WHERE task_id=? AND state IN ('pending','dispatching','running')", d.taskID).Scan(&n); err != nil {
			return hookReply{}, nil, err
		}
		refund()
		if n+w.immediate >= 20 {
			return hookError(429, "queue_full", "queue_full"), nil, nil
		}
		if ok, log := w.runs.reserve(ms, 60); !ok {
			return rate(log)
		}
	}
	if replay != "" {
		target := owner
		if target == "" {
			target = d.id
		}
		if _, err := tx.Exec("DELETE FROM scheduled_task_webhook_replay_keys WHERE expires_at<=?", ms); err != nil {
			return hookReply{}, nil, err
		}
		if _, err := tx.Exec("INSERT INTO scheduled_task_webhook_replay_keys VALUES(?,?,?,?)", d.taskID, replay, target, ms+7*24*3600000); err != nil {
			return hookReply{}, nil, err
		}
	}
	if group != "" {
		return d.coalesce(tx, w, task, group, owner, ms)
	}
	return hookAccepted(d.id, "accepted"), &hookJob{id: d.id, created: rawString(task, "createdAt"), prompt: prompt}, d.log(tx, "accepted", missing, &prompt, nil)
}

func (d *hookDelivery) coalesce(tx *sql.Tx, w *hookWindow, task object, group, owner string, ms int64) (hookReply, *hookJob, error) {
	req := jsJSON(d.payload.hookPayload)
	if owner != "" {
		_, err := tx.Exec("UPDATE scheduled_task_webhook_pending SET request_json=?,delivery_ids_json=json_insert(delivery_ids_json,'$[#]',?) WHERE delivery_id=?", req, d.id, owner)
		if err == nil {
			// Coalescing changes the winning request, preserving its original receipt and signature result.
			err = d.replaceLoggedRequest(tx, owner)
		}
		if err == nil {
			if ok, _ := w.duplicates.reserve(ms, 10); ok {
				err = d.log(tx, "coalesced", nil, nil, nil)
			}
		}
		return hookAccepted(d.id, "coalesced"), nil, err
	}
	if _, err := tx.Exec("UPDATE scheduled_task_webhook_pending SET state='dispatching' WHERE task_id=? AND coalesce_key=? AND state='pending' AND due_at<=?", d.taskID, group, ms); err != nil {
		return hookReply{}, nil, err
	}
	seconds, ok := asObject(asObject(task["schedule"])["dedupe"])["coalesceWindowSeconds"].(float64)
	if !ok {
		seconds = 120
	}
	_, err := tx.Exec("INSERT INTO scheduled_task_webhook_pending(delivery_id,task_id,coalesce_key,due_at,task_json,request_json,delivery_ids_json) VALUES(?,?,?,?,?,?,json_array(?))", d.id, d.taskID, group, ms+int64(seconds*1000), jsJSON(task), req, d.id)
	if err == nil {
		err = d.log(tx, "accepted", nil, nil, nil)
	}
	return hookAccepted(d.id, "accepted"), nil, err
}
