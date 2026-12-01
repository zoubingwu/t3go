package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"
)

const peerStorageMessage = "Linked environments could not be read or saved here. The server log has details."

type invalidPeerDate struct{}

func (invalidPeerDate) Error() string { return "Invalid date" }
func (e invalidPeerDate) failure() object {
	return object{"_tag": "Die", "defect": namedCause("IllegalArgumentError", e.Error(), nil)}
}

func peerStorageError(cause object) error {
	return &rpcFailure{object{"_tag": "PeerLinkError", "reason": "storage", "message": peerStorageMessage, "cause": cause}}
}

type peerLink struct {
	EnvironmentID string   `json:"environmentId"`
	Label         string   `json:"label"`
	URLs          []string `json:"urls"`
	Access        string   `json:"access"`
	LinkedAt      string   `json:"linkedAt"`
	ExpiresAt     string   `json:"expiresAt"`
	LastReachedAt *string  `json:"lastReachedAt"`
	LastError     *string  `json:"lastError"`
	Status        string   `json:"status"`
}

func (s *Server) readPeerLinks(ctx context.Context) ([]peerLink, error) {
	rows, err := s.exportReaders.QueryContext(ctx, `SELECT environment_id,label,urls_json,access,linked_at,CASE WHEN fenced=1 THEN expires_at ELSE linked_at END,last_reached_at,last_error FROM peer_environment_links ORDER BY label,environment_id`)
	if err != nil {
		return nil, peerStorageError(sqliteFailure(err))
	}
	defer rows.Close()
	links := []peerLink{}
	for rows.Next() {
		var link peerLink
		var urls string
		if err := rows.Scan(&link.EnvironmentID, &link.Label, &urls, &link.Access, &link.LinkedAt, &link.ExpiresAt, &link.LastReachedAt, &link.LastError); err != nil {
			return nil, peerStorageError(sqliteFailure(err))
		}
		var raw any
		if json.Unmarshal([]byte(urls), &raw) != nil {
			return nil, peerStorageError(namedCause("SchemaError", "Expected a valid JSON string", nil))
		}
		entries, ok := raw.([]any)
		if !ok {
			return nil, peerStorageError(namedCause("SchemaError", "Expected array", nil))
		}
		link.URLs = make([]string, len(entries))
		for i, entry := range entries {
			if link.URLs[i], ok = entry.(string); !ok {
				return nil, peerStorageError(namedCause("SchemaError", fmt.Sprintf("Expected string\n  at [%d]", i), nil))
			}
		}
		if link.Access != "read-only" && !slices.Contains(mcpRuntimeModes, link.Access) {
			return nil, peerStorageError(namedCause("SchemaError", `Expected "read-only" | "approval-required" | "auto-accept-edits" | "auto" | "full-access"`, nil))
		}
		for _, field := range []*string{&link.LinkedAt, &link.ExpiresAt, link.LastReachedAt} {
			if field == nil {
				continue
			}
			ms, ok := legacyTime(*field)
			if !ok {
				return nil, invalidPeerDate{}
			}
			*field = iso(time.UnixMilli(ms))
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, peerStorageError(sqliteFailure(err))
	}
	return links, nil
}

func (s *Server) listPeerLinks(ctx context.Context, namesOnly bool) (object, error) {
	links, err := s.readPeerLinks(ctx)
	if err != nil {
		return nil, err
	}
	if !namesOnly {
		s.checkPeerStatuses(ctx, links)
		return object{"links": links}, ctx.Err()
	}
	at := time.Now().UnixMilli()
	names := []object{}
	for _, link := range links {
		if expires, _ := legacyTime(link.ExpiresAt); expires > at {
			names = append(names, object{"environmentId": link.EnvironmentID, "label": link.Label})
		}
	}
	return object{"links": names}, nil
}

func (s *Server) checkPeerStatuses(ctx context.Context, links []peerLink) {
	at := time.Now().UnixMilli()
	var probes sync.WaitGroup
	for i := range links {
		link := &links[i]
		if expires, _ := legacyTime(link.ExpiresAt); expires <= at {
			link.Status = "expired"
			continue
		}
		link.Status = "unreachable"
		if len(link.URLs) > 0 {
			probes.Go(func() { s.probePeerLink(ctx, link) })
		}
	}
	probes.Wait()
}

var peerHTTP = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func peerDescriptor(ctx context.Context, origin string) object {
	raw, status := readEnvironmentDescriptor(ctx, origin, peerHTTP)
	if status != "" {
		return nil
	}
	var descriptor object
	if json.Unmarshal(raw, &descriptor) != nil {
		return nil
	}
	result, ok := decodeStoredShape(storageContracts.Roots["ExecutionEnvironmentDescriptor"], descriptor, "")
	if !ok {
		return nil
	}
	return asObject(result)
}

func (s *Server) probePeerLink(ctx context.Context, link *peerLink) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, descriptor := firstAnsweringPeer(ctx, link.EnvironmentID, link.URLs, nil)
	if descriptor == nil {
		return
	}
	link.Status = "reachable"
	if label := rawString(descriptor, "label"); label != link.Label {
		_, _ = s.db.ExecContext(ctx, "UPDATE peer_environment_links SET label=? WHERE environment_id=?", label, link.EnvironmentID)
		link.Label = label
	}
}

func firstAnsweringPeer(ctx context.Context, id string, urls []string, accept func(context.Context, string) bool) (string, object) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		origin     string
		descriptor object
	}
	answers := make(chan answer, len(urls))
	for _, address := range urls {
		go func() {
			var found answer
			defer func() { answers <- found }()
			u, err := url.Parse(address)
			if err != nil || u.User != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				return
			}
			origin := u.Scheme + "://" + u.Host
			timeout := 10 * time.Second
			if loopback(u.Hostname()) {
				timeout = 3 * time.Second
			}
			probe, stop := context.WithTimeout(ctx, timeout)
			defer stop()
			desc := peerDescriptor(probe, origin)
			if desc == nil {
				select {
				case <-probe.Done():
					return
				case <-time.After(time.Second):
				}
				desc = peerDescriptor(probe, origin)
			}
			if desc == nil || desc["environmentId"] != id {
				return
			}
			if accept != nil {
				operation, finish := context.WithTimeout(ctx, timeout)
				defer finish()
				if !accept(operation, origin) {
					return
				}
			}
			found = answer{origin, desc}
		}()
	}
	for range urls {
		select {
		case found := <-answers:
			if found.descriptor != nil {
				return found.origin, found.descriptor
			}
		case <-ctx.Done():
			return "", nil
		}
	}
	return "", nil
}
