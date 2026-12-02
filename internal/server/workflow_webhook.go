package server

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/text/encoding/unicode"
	"t3go/internal/workflows"
)

const workflowHookBodyLimit = 1 << 20

func (s *Server) receiveWebhook(w http.ResponseWriter, r *http.Request) {
	send := func(status int, outcome string, body object) {
		w.Header().Set("x-t3-hook-outcome", outcome)
		response(w, status, body)
	}
	failure := func(status int, outcome, code string) { send(status, outcome, object{"error": code}) }
	if r.Method == "HEAD" {
		w.Header().Set("Allow", "GET, POST, PUT, PATCH")
		failure(405, "method_not_allowed", "method_not_allowed")
		return
	}
	if r.ContentLength > workflowHookBodyLimit {
		failure(413, "body_too_large", "body_too_large")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, workflowHookBodyLimit))
	if err != nil {
		failure(413, "body_too_large", "body_too_large_or_unreadable")
		return
	}
	id := r.PathValue("hookId")
	if s.policy != nil && asObject(s.policy.data["limits"])["webhookTasks"] == false {
		failure(403, "blocked_by_policy", "blocked_by_policy")
		return
	}
	if !strings.HasPrefix(id, "wf-") {
		reply, err := s.acceptScheduledHook(r, raw)
		if err != nil {
			failure(500, "error", "internal_error")
			return
		}
		send(reply.status, reply.outcome, reply.body)
		return
	}
	hook, err := s.findWorkflowHook(r.Context(), id, r.PathValue("token"))
	if err != nil {
		failure(500, "error", "internal_error")
		return
	}
	if hook == nil {
		failure(404, "not_found", "hook_not_found")
		return
	}
	defer hook.definition.Module.Release()
	input := webhookInput(r, raw)
	var key struct {
		Key     *string
		Problem string
	}
	err = hook.definition.Module.Call(r.Context(), object{"op": "hook", "tag": hook.definition.Tag, "key": hook.name, "input": input}, &key, nil, nil)
	if key.Problem != "" {
		send(400, "invalid", object{"error": "invalid_request", "problem": key.Problem})
		return
	}
	if err != nil {
		failure(500, "error", "internal_error")
		return
	}
	keyText := "hook:" + id + ":" + s.workflowDeliveryKey(key.Key, r.Header, id)
	allowed, err := s.admitWorkflowHook(r.Context(), hook, id, keyText)
	if err != nil {
		failure(500, "error", "internal_error")
		return
	}
	if !allowed {
		w.Header().Set("Retry-After", "60")
		failure(429, "rate_limited", "rate_limited")
		return
	}
	run, err := s.startWorkflow(r.Context(), object{"workflow": hook.definition.Summary.Name, "idempotencyKey": keyText, "input": input}, hook.defs)
	if err != nil {
		var f *rpcFailure
		if errors.As(err, &f) {
			send(400, "invalid", object{"error": "invalid_request", "problem": err.Error()})
		} else {
			failure(500, "error", "internal_error")
		}
		return
	}
	send(202, "accepted", object{"runId": asObject(run["run"])["runId"]})
}

func webhookInput(r *http.Request, raw []byte) object {
	body, _ := unicode.UTF8BOM.NewDecoder().Bytes(raw)
	headers := map[string]string{"host": r.Host}
	for name, values := range r.Header {
		if !strings.EqualFold(name, "cookie") {
			headers[strings.ToLower(name)] = strings.Join(values, ", ")
		}
	}
	if r.ContentLength > 0 {
		headers["content-length"] = strconv.FormatInt(r.ContentLength, 10)
	}
	if len(r.TransferEncoding) > 0 {
		headers["transfer-encoding"] = strings.Join(r.TransferEncoding, ", ")
	}
	return object{"method": r.Method, "headers": headers, "query": r.URL.RawQuery, "body": string(body)}

}

func (s *Server) workflowDeliveryKey(authored *string, headers http.Header, hookID string) string {
	if authored != nil {
		return *authored
	}
	for _, name := range []string{"x-github-delivery", "x-gitea-delivery", "x-gitlab-event-uuid", "linear-delivery", "webhook-id", "idempotency-key"} {
		if value := strings.Join(headers.Values(name), ", "); value != "" {
			return name + ":" + value
		}
	}
	if relay := s.relayDeliveryID(headers, hookID); relay != "" {
		return "relay:" + relay
	}
	return uuid.NewString()
}

type activeWorkflowHook struct {
	files      *workflowFiles
	defs       map[string]workflows.Definition
	definition workflows.Definition
	name       string
}

func (s *Server) findWorkflowHook(ctx context.Context, id, token string) (*activeWorkflowHook, error) {
	if !strings.HasPrefix(id, "wf-") {
		return nil, nil
	}
	var stored string
	err := s.exportReaders.QueryRowContext(ctx, "SELECT token FROM workflow_hooks WHERE hook_id=?", id).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(stored)) != 1 {
		return nil, nil
	}
	w := &s.workflows
	w.mu.Lock()
	defer w.mu.Unlock()
	files := s.currentWorkflowFiles()
	if files == nil {
		return nil, nil
	}
	defs := files.good.byTag()
	for _, summary := range files.good.summaries() {
		for _, label := range summary.Triggers {
			name, ok := strings.CutPrefix(label, "webhook ")
			if !ok || workflowHookID(summary.Name, name) != id {
				continue
			}
			d := defs[summary.Name+"@"+jsJSON(summary.Version)]
			if d.Module != nil && d.Module.Retain() {
				return &activeWorkflowHook{files, defs, d, name}, nil
			}
		}
	}
	return nil, nil
}

func (s *Server) admitWorkflowHook(ctx context.Context, h *activeWorkflowHook, id, key string) (bool, error) {
	var exists bool
	if err := s.exportReaders.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_runs WHERE workflow=? AND idempotency_key=?)", h.definition.Summary.Name, key).Scan(&exists); err != nil || exists {
		return exists, err
	}
	s.workflows.mu.Lock()
	defer s.workflows.mu.Unlock()
	at := time.Now()
	recent := slices.DeleteFunc(h.files.hookStarts[id], func(t time.Time) bool { return at.Sub(t) >= time.Minute })
	if len(recent) >= 60 {
		return false, nil
	}
	h.files.hookStarts[id] = append(recent, at)
	return true, nil
}
