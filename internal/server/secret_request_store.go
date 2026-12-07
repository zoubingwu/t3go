package server

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const secretRequestTTL = 24 * time.Hour

type secretRequestState struct {
	salt  cachedSigningSecret
	mu    sync.Mutex
	swept time.Time
}

func (s *Server) requestSecretLocation(thread, item, field string, asFile bool) (string, string, error) {
	root := filepath.Join(s.dir, "secrets")
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", "", err
	}
	salt, err := s.requestSecrets.salt.load(filepath.Join(root, "secret-request-salt.bin"))
	if err != nil {
		return "", "", err
	}
	data := thread + "\x00" + item
	if field != "" {
		data += "\x00" + field
	}
	key := hex.EncodeToString(assetMAC([]byte(hex.EncodeToString(salt)), data)[:16])
	if asFile {
		return filepath.Join(root, "files", key), "", nil
	}
	return filepath.Join(root, "secret-request-"+key+".bin"), "secret-ref:" + key, nil
}

func (s *Server) storeCardSecret(thread, item, field, project, value string, asFile bool) (string, error) {
	path, _, err := s.requestSecretLocation(thread, item, field, asFile)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	data := []byte(value)
	if !asFile {
		data = []byte(jsJSON(object{"projectId": project, "value": value, "savedAt": time.Now().UnixMilli()}))
	}
	if err := installSecretFile(path, data); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	return path, nil
}

func (s *Server) savedSecretResult(card object) (object, error) {
	thread, id := rawString(card, "threadId"), rawString(card, "id")
	files := arrayField(card, "fields")
	asFile := card["delivery"] == "file"
	location := func(field string) (string, string, error) {
		path, ref, err := s.requestSecretLocation(thread, id, field, asFile)
		if err != nil {
			return "", "", err
		}
		st, err := os.Stat(path)
		if err == nil && time.Since(st.ModTime()) >= secretRequestTTL {
			err = os.ErrNotExist
		}
		return path, ref, err
	}
	result := object{"status": "saved"}
	if len(files) == 0 {
		path, ref, err := location("")
		if asFile {
			result["file"] = path
		} else {
			result["secretRef"] = ref
		}
		return result, err
	}
	paths := make(object, len(files))
	for _, field := range files {
		name := rawString(asObject(field), "name")
		path, _, err := location(name)
		if err != nil {
			return nil, err
		}
		paths[name] = path
	}
	result["files"] = paths
	return result, nil
}

func (s *Server) sweepRequestSecrets() {
	s.requestSecrets.mu.Lock()
	defer s.requestSecrets.mu.Unlock()
	current := time.Now()
	if current.Sub(s.requestSecrets.swept) < time.Hour {
		return
	}
	s.requestSecrets.swept = current
	root := filepath.Join(s.dir, "secrets")
	for _, dir := range []string{root, filepath.Join(root, "files")} {
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if !entry.Type().IsRegular() {
				continue
			}
			key := entry.Name()
			if dir == root {
				if !strings.HasPrefix(key, "secret-request-") || !strings.HasSuffix(key, ".bin") {
					continue
				}
				key = strings.TrimSuffix(strings.TrimPrefix(key, "secret-request-"), ".bin")
			}
			if len(key) != 32 || strings.Trim(key, "0123456789abcdef") != "" {
				continue
			}
			if info, err := entry.Info(); err == nil && current.Sub(info.ModTime()) >= secretRequestTTL {
				_ = os.Remove(filepath.Join(dir, entry.Name()))
			}
		}
	}
}

func secretRequestError(reason string) error {
	return &rpcFailure{object{"_tag": "SecretRequestError", "reason": reason}}
}

func secretAnswerValues(card, answer object) (map[string]string, bool) {
	nonBlank := func(text string) bool { return text != "" && text == strings.Trim(text, jsWhitespace) }
	fields := arrayField(card, "fields")
	if len(fields) == 0 {
		text := rawString(answer, "secret")
		return map[string]string{"": text}, nonBlank(text)
	}
	input := asObject(answer["values"])
	if len(input) != len(fields) {
		return nil, false
	}
	values := make(map[string]string, len(fields))
	for _, v := range fields {
		name := rawString(asObject(v), "name")
		text := rawString(input, name)
		if !nonBlank(text) {
			return nil, false
		}
		values[name] = text
	}
	return values, true
}

func (s *Server) answerSecretRequest(ctx context.Context, input object) error {
	thread, id := rawString(input, "threadId"), rawString(input, "turnItemId")
	answer := asObject(input["answer"])
	var reference string
	if answer["type"] == "reference" {
		card, err := lookupSecretCard(s.exportReaders, thread, id)
		if err != nil {
			return secretRequestError("load_failed")
		}
		if card == nil {
			return secretRequestError("not_found")
		}
		if card["secretStatus"] != "pending" {
			return secretRequestError("already_answered")
		}
		if len(arrayField(card, "fields")) != 0 {
			return secretRequestError("fields_mismatch")
		}
		active, err := secretRunActive(s.exportReaders, card)
		if err != nil {
			return secretRequestError("load_failed")
		}
		if !active {
			return secretRequestError("agent_stopped")
		}
		ref := asObject(answer["reference"])
		s.hostFiles.RLock()
		raw, _ := readSettingsData(s.settingsPath())
		s.hostFiles.RUnlock()
		providers := asObject(raw["secretProviders"])
		reference = s.secrets.read(ctx, providers, ref, true)
		if reference == "" {
			return &rpcFailure{object{"_tag": "SecretRequestError", "reason": "reference_unreadable", "provider": secretLabel(providers, ref)}}
		}
	}
	lock := s.lockQueue(thread)
	defer lock.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return secretRequestError("load_failed")
	}
	defer tx.Rollback()
	card, err := lookupSecretCard(tx, thread, id)
	if err != nil {
		return secretRequestError("load_failed")
	}
	if card == nil || card["runId"] == nil || card["nodeId"] == nil {
		return secretRequestError("not_found")
	}
	if card["secretStatus"] != "pending" {
		return secretRequestError("already_answered")
	}
	active, err := secretRunActive(tx, card)
	if err != nil {
		return secretRequestError("load_failed")
	}
	if !active {
		return secretRequestError("agent_stopped")
	}
	var project string
	if err := tx.QueryRow("SELECT project_id FROM orchestration_v2_projection_threads WHERE thread_id=?", thread).Scan(&project); err != nil {
		return secretRequestError("load_failed")
	}
	result := "saved"
	values := map[string]string{}
	switch answer["type"] {
	case "save":
		var ok bool
		values, ok = secretAnswerValues(card, answer)
		if !ok {
			return secretRequestError("fields_mismatch")
		}
	case "reference":
		values[""] = reference
	case "decline":
		result = "declined"
	default:
		return secretRequestError("fields_mismatch")
	}
	var paths []string
	committed := false
	defer func() {
		if !committed {
			for _, path := range paths {
				_ = os.Remove(path)
			}
		}
	}()
	for name, value := range values {
		path, err := s.storeCardSecret(thread, id, name, project, value, card["delivery"] == "file")
		if err != nil {
			return secretRequestError("store_failed")
		}
		paths = append(paths, path)
	}
	endSecretCard(card, result)
	if err := s.commitSecretCard(tx, card, nil); err != nil {
		return secretRequestError("record_failed")
	}
	committed = true
	return nil
}
