package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
)

func (s *Server) unlinkPeer(ctx context.Context, id string) (object, error) {
	var name, encoded string
	err := s.db.QueryRowContext(ctx, "DELETE FROM peer_environment_links WHERE environment_id=? RETURNING secret_name,urls_json", id).Scan(&name, &encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return object{"removed": false, "endedThere": false}, nil
	}
	if err != nil {
		return nil, peerStorageError(sqliteFailure(err))
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return nil, peerStorageError(namedCause("SecretStoreNameError", "Refused secret "+jsJSON(name)+": a secret name cannot contain a path separator.", nil))
	}
	path := s.slotPath(name)
	token, readErr := os.ReadFile(path)
	if err = os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, peerStorageError(namedCause("SecretStoreRemoveError", "Failed to remove secret "+name+".", fileCause(err, "remove", path)))
	}
	var urls []string
	ended := false
	if readErr == nil && json.Unmarshal([]byte(encoded), &urls) == nil {
		_, peer := firstAnsweringPeer(ctx, id, urls, func(ctx context.Context, origin string) bool {
			body := url.Values{"token": {string(token)}}
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/oauth/mcp/revoke", strings.NewReader(body.Encode()))
			if err != nil {
				return false
			}
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			response, err := peerHTTP.Do(request)
			if err != nil {
				return false
			}
			response.Body.Close()
			return response.StatusCode == http.StatusOK
		})
		ended = peer != nil
	}
	return object{"removed": true, "endedThere": ended}, nil
}
