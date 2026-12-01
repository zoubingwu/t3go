package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

func peerReadFailure(reason string, label any, message string, cause any) *rpcFailure {
	v := object{"_tag": "PeerLinkThreadReadError", "reason": reason, "label": label, "message": message}
	if cause != nil {
		v["cause"] = cause
	}
	return &rpcFailure{v}
}

func peerReadLinkFailure(err error, label any) error {
	var failure *rpcFailure
	if !errors.As(err, &failure) {
		return err
	}
	reason := rawString(failure.value, "reason")
	message := err.Error()
	switch reason {
	case "unknown_link", "expired", "incompatible":
	default:
		reason = "unreachable"
	}
	if label == nil {
		message = "This environment could not read its links."
	}
	return peerReadFailure(reason, label, message, namedCause("PeerLinkError", err.Error(), asObject(failure.value["cause"])))
}

func peerReadStatus(status int, code, label string) *rpcFailure {
	switch status {
	case 404:
		if code == "thread_not_found" {
			return peerReadFailure("thread_not_found", label, "That thread is no longer on "+label+".", nil)
		}
		return peerReadFailure("incompatible", label, label+" runs a T3 Code version that does not share its threads over a link. Update it to read its threads from here.", nil)
	case 401, 403:
		msg := label + " refused the read. Its link may have been revoked there; link it again."
		if code == "linked_environments_off" {
			msg = label + " has Linked environments turned off. Turn it on in its Settings → Labs."
		}
		return peerReadFailure("rejected", label, msg, nil)
	default:
		return peerReadFailure("unreachable", label, label+" did not answer.", fmt.Sprintf("HTTP %d", status))
	}
}

func (s *Server) recordPeerRead(ctx context.Context, id string, failure *rpcFailure) {
	if failure == nil || failure.value["reason"] == "thread_not_found" {
		_, _ = s.db.ExecContext(ctx, "UPDATE peer_environment_links SET last_reached_at=?,last_error=NULL WHERE environment_id=?", now(), id)
	} else {
		_, _ = s.db.ExecContext(ctx, "UPDATE peer_environment_links SET last_error=? WHERE environment_id=?", failure.Error(), id)
	}
}

type peerReadResponse struct {
	response *http.Response
	label    string
	timeout  time.Duration
	cancel   context.CancelFunc
}

func (r peerReadResponse) unreachable(cause any) *rpcFailure {
	return peerReadFailure("unreachable", r.label, r.label+" did not answer.", cause)
}

func (s *Server) withPeerThread(ctx context.Context, input object, route, extra string, receive func(peerReadResponse) error) error {
	if !s.linksEnabled() {
		return peerReadFailure("disabled", nil, linkedEnvironmentsOff, nil)
	}
	id := rawString(input, "environmentId")
	links, err := s.readPeerLinks(ctx, id)
	if err != nil {
		return peerReadLinkFailure(err, nil)
	}
	if len(links) == 0 {
		return peerReadFailure("unknown_link", nil, "This environment is no longer linked to the one this thread is on.", nil)
	}
	link := links[0]
	label := link.Label
	peer, err := s.resolvePeer(ctx, link)
	if err != nil {
		return peerReadLinkFailure(err, label)
	}
	if peer.capabilities["linkThreadStream"] != true {
		return peerReadStatus(404, "", label)
	}
	query := "thread=" + url.QueryEscape(rawString(input, "threadId")) + extra
	target := peer.origin + peerThreadPath + route + "?" + query
	u, _ := url.Parse(peer.origin)
	timeout := peerAddressTimeout(u.Hostname())
	operation, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(operation, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+peer.token)
	deadline := time.AfterFunc(timeout, cancel)
	resp, err := peerHTTP.Do(req)
	deadline.Stop()
	unreachable := func(cause any) *rpcFailure {
		return peerReadFailure("unreachable", label, label+" did not answer.", cause)
	}
	if err != nil {
		cause := namedCause("HttpClientError", "Transport error (GET "+target+")", namedCause("TypeError", "fetch failed", nil))
		if operation.Err() != nil {
			cause = namedCause("TimeoutError", "Operation timed out", nil)
		}
		failure := unreachable(cause)
		s.recordPeerRead(ctx, id, failure)
		return failure
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		deadline = time.AfterFunc(timeout, cancel)
		defer deadline.Stop()
		var refusal object
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&refusal)
		failure := peerReadStatus(resp.StatusCode, rawString(refusal, "error"), label)
		s.recordPeerRead(ctx, id, failure)
		return failure
	}
	s.recordPeerRead(ctx, id, nil)
	if ms, ok := legacyTime(resp.Header.Get("T3-Link-Expires-At")); ok {
		expiry := iso(time.UnixMilli(ms))
		_, _ = s.db.ExecContext(ctx, "UPDATE peer_environment_links SET expires_at=? WHERE environment_id=? AND expires_at<?", expiry, id, expiry)
	}
	return receive(peerReadResponse{resp, label, timeout, cancel})
}

func (s *Server) readPeerThread(ctx context.Context, method string, input object) (object, error) {
	route, shape, param, field := "item", "OrchestrationV2GetTurnItemResult", "item", "itemId"
	if method == "peerLinks.threadHistoryPage" {
		route, shape, param, field = "history", "OrchestrationV2ThreadHistoryPage", "cursor", "cursor"
	}
	var result object
	err := s.withPeerThread(ctx, input, route, "&"+param+"="+url.QueryEscape(rawString(input, field)), func(r peerReadResponse) error {
		deadline := time.AfterFunc(r.timeout, r.cancel)
		defer deadline.Stop()
		var body any
		data, err := io.ReadAll(r.response.Body)
		if r.response.Request.Context().Err() != nil {
			return r.unreachable(namedCause("TimeoutError", "Operation timed out", nil))
		}
		if err != nil || json.Unmarshal(data, &body) != nil {
			return r.unreachable(namedCause("HttpClientError", "Decode error (200 GET "+r.response.Request.URL.String()+")", nil))
		}
		root := storageContracts.Roots[shape]
		v, ok := decodeStoredShape(root, body, "")
		if !ok {
			return r.unreachable(namedCause("SchemaError", settingShapeError(root, body, "").Error(), nil))
		}
		result = asObject(v)
		return nil
	})
	return result, err
}
