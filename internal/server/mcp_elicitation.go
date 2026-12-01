package server

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"sync"
	"sync/atomic"
)

// A legacy client answers a server request in a separate POST on the same session.
type legacyMCPSession struct {
	form     bool
	done     chan struct{}
	sequence atomic.Uint64
	pending  sync.Map
}

type legacyMCPQuestion struct {
	id     any
	caller [32]byte
}

func supportsMCPForm(capabilities object) bool {
	elicit := asObject(capabilities["elicitation"])
	return elicit != nil && (elicit["form"] != nil || elicit["url"] == nil)
}

func (session *legacyMCPSession) answer(r *http.Request, id any, result object) {
	key := legacyMCPQuestion{id, sha256.Sum256([]byte(mcpBearer(r)))}
	if ch, ok := session.pending.LoadAndDelete(key); ok {
		action := rawString(result, "action")
		if action != "accept" {
			action = "decline"
		}
		ch.(chan string) <- action
	}
}

func writeMCPEvent(w http.ResponseWriter, msg object) error {
	if _, err := fmt.Fprintf(w, "data: %s\n\n", jsJSON(msg)); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

func (s *Server) legacyPullElicitation(rpc mcpRPC, r *http.Request, session *legacyMCPSession, caller mcpCaller, args, result object) {
	rpc.w.Header().Set("Content-Type", "text/event-stream")
	for result["resultType"] == "input_required" {
		req := asObject(asObject(result["inputRequests"])["push-hooks"])
		params := maps.Clone(asObject(req["params"]))
		delete(params, "mode")
		id := session.sequence.Add(1)
		key := legacyMCPQuestion{float64(id), sha256.Sum256([]byte(mcpBearer(r)))}
		answer := make(chan string, 1)
		session.pending.Store(key, answer)
		caller.hookState = rawString(result, "requestState")
		err := writeMCPEvent(rpc.w, object{"jsonrpc": "2.0", "method": "elicitation/create", "params": params, "id": id})
		caller.hookReply = ""
		if err == nil {
			select {
			case caller.hookReply = <-answer:
			case <-r.Context().Done():
			case <-session.done:
			case <-s.ctx.Done():
			}
		}
		session.pending.Delete(key)
		if caller.hookReply == "" {
			s.mcpThreads.takeHook(caller.thread, caller.hookState)
			return
		}
		result = s.mcpPullWrite(r.Context(), "pull_request_create", args, caller)
	}
	_ = writeMCPEvent(rpc.w, object{"jsonrpc": "2.0", "id": rpc.id, "result": result})
}
