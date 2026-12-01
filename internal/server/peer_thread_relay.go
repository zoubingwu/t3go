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

func (s *Server) readPeerThread(ctx context.Context, method string, input object) (object, error) {
	if !s.linksEnabled() {
		return nil, peerReadFailure("disabled", nil, linkedEnvironmentsOff, nil)
	}
	id := rawString(input, "environmentId")
	links, err := s.readPeerLinks(ctx, id)
	if err != nil {
		return nil, peerReadLinkFailure(err, nil)
	}
	if len(links) == 0 {
		return nil, peerReadFailure("unknown_link", nil, "This environment is no longer linked to the one this thread is on.", nil)
	}
	link := links[0]
	label := link.Label
	peer, err := s.resolvePeer(ctx, link)
	if err != nil {
		return nil, peerReadLinkFailure(err, label)
	}
	if peer.capabilities["linkThreadStream"] != true {
		return nil, peerReadStatus(404, "", label)
	}
	route, shape := "item", "OrchestrationV2GetTurnItemResult"
	query := "thread=" + url.QueryEscape(rawString(input, "threadId"))
	if method == "peerLinks.threadItem" {
		query += "&item=" + url.QueryEscape(rawString(input, "itemId"))
	} else {
		route, shape = "history", "OrchestrationV2ThreadHistoryPage"
		query += "&cursor=" + url.QueryEscape(rawString(input, "cursor"))
	}
	target := peer.origin + peerThreadPath + route + "?" + query
	u, _ := url.Parse(peer.origin)
	timeout := peerAddressTimeout(u.Hostname())
	operation, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(operation, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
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
		return nil, failure
	}
	defer resp.Body.Close()
	deadline = time.AfterFunc(timeout, cancel)
	defer deadline.Stop()
	if resp.StatusCode != 200 {
		var refusal object
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&refusal)
		failure := peerReadStatus(resp.StatusCode, rawString(refusal, "error"), label)
		s.recordPeerRead(ctx, id, failure)
		return nil, failure
	}
	s.recordPeerRead(ctx, id, nil)
	if ms, ok := legacyTime(resp.Header.Get("T3-Link-Expires-At")); ok {
		expiry := iso(time.UnixMilli(ms))
		_, _ = s.db.ExecContext(ctx, "UPDATE peer_environment_links SET expires_at=? WHERE environment_id=? AND expires_at<?", expiry, id, expiry)
	}
	var body any
	data, err := io.ReadAll(resp.Body)
	if operation.Err() != nil {
		return nil, unreachable(namedCause("TimeoutError", "Operation timed out", nil))
	}
	if err != nil || json.Unmarshal(data, &body) != nil {
		return nil, unreachable(namedCause("HttpClientError", "Decode error (200 GET "+target+")", nil))
	}
	root := storageContracts.Roots[shape]
	v, ok := decodeStoredShape(root, body, "")
	if !ok {
		return nil, unreachable(namedCause("SchemaError", settingShapeError(root, body, "").Error(), nil))
	}
	return asObject(v), nil
}
