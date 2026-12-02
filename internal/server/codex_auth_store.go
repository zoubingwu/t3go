package server

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type chatAccountStore struct {
	dir, instance string
}

func (s chatAccountStore) path(kind string) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%d:%s%s", len(kind), kind, s.instance)))
	return filepath.Join(s.dir, "secrets", fmt.Sprintf("provider-auth-%x.bin", digest))
}

func (s chatAccountStore) read(kind, list, selected string) (object, error) {
	b, err := os.ReadFile(s.path(kind))
	if errors.Is(err, os.ErrNotExist) {
		return object{list: []any{}, selected: nil}, nil
	}
	var data object
	if err != nil || json.Unmarshal(b, &data) != nil || data == nil {
		return nil, errors.New("The saved ChatGPT connection is invalid.")
	}
	if _, ok := data[list].([]any); !ok {
		if str(data, "clientId") == "" {
			return nil, errors.New("The saved ChatGPT connection is invalid.")
		}
		return object{list: []any{data}, selected: data["clientId"]}, nil
	}
	return data, nil
}

const registrationKind = "codex-chatgpt-registration"
const credentialKind = "codex-chatgpt"

type chatAccounts struct{ registrations, credentials object }

func (s chatAccountStore) load() (a chatAccounts, err error) {
	if a.registrations, err = s.read(registrationKind, "profiles", "lastClientId"); err != nil {
		return
	}
	a.credentials, err = s.read(credentialKind, "sessions", "activeClientId")
	return
}

func chatRecord(records object, list, id string) object {
	for _, v := range arrayField(records, list) {
		if r := asObject(v); r["clientId"] == id {
			return r
		}
	}
	return nil
}

func (a chatAccounts) profile(id string) object { return chatRecord(a.registrations, "profiles", id) }
func (a chatAccounts) session(id string) object { return chatRecord(a.credentials, "sessions", id) }
func (a chatAccounts) selected() string {
	if id := str(a.credentials, "activeClientId"); id != "" {
		return id
	}
	return str(a.registrations, "lastClientId")
}

func (a chatAccounts) methods() []object {
	regs := arrayField(a.registrations, "profiles")
	selected := a.profile(a.selected())
	first := object{"id": "chatgpt", "name": "Sign in with ChatGPT", "description": nil, "type": "agent"}
	if email := str(selected, "email"); email != "" {
		first["accountEmail"], first["description"] = email, "Reconnect "+email+"."
	}
	methods := []object{first, {"id": "chatgpt-change-account", "name": "Use a different ChatGPT account", "description": "Register a connection for another ChatGPT account.", "type": "agent"}}
	for _, v := range regs {
		r := asObject(v)
		id := str(r, "clientId")
		email := str(r, "email")
		name := email
		if name == "" {
			name = "ChatGPT account"
		}
		m := object{"id": "chatgpt-profile:" + id, "name": name + " · " + str(r, "connectionLabel"), "type": "agent", "description": "Reuse this account's original sign-in registration.", "canRemove": r["subject"] == nil && a.session(id) == nil}
		if email != "" {
			m["accountEmail"] = email
		}
		if r["clientId"] == selected["clientId"] {
			methods = slices.Insert(methods, 2, m)
		} else {
			methods = append(methods, m)
		}
	}
	return methods[:min(32, len(methods))]
}

func (s chatAccountStore) put(kind string, data object) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return atomicFile(s.path(kind), b)
}

func replaceChatRecord(data object, list string, r object) {
	old := arrayField(data, list)
	out := []any{r}
	for _, v := range old {
		if asObject(v)["clientId"] != r["clientId"] {
			out = append(out, v)
		}
	}
	data[list] = out
}

func (s chatAccountStore) save(a chatAccounts, record object, redirect string) error {
	id := str(record, "clientId")
	reg := a.profile(id)
	label := str(reg, "connectionLabel")
	if label == "" {
		profiles := arrayField(a.registrations, "profiles")
		for n := len(profiles) + 1; ; n++ {
			label = fmt.Sprintf("Connection %d", n)
			if !slices.ContainsFunc(profiles, func(v any) bool { return asObject(v)["connectionLabel"] == label }) {
				break
			}
		}
	}
	scopes, _ := record["scopes"].([]string)
	sharing := slices.Contains(scopes, "chatgpt.tokens.use.direct")
	profile := object{"clientId": id, "connectionLabel": label, "email": record["email"], "subject": record["subject"], "redirectUri": redirect, "sharingEnabled": sharing}
	replaceChatRecord(a.registrations, "profiles", profile)
	a.registrations["lastClientId"] = id
	if err := s.put(registrationKind, a.registrations); err != nil {
		return err
	}
	replaceChatRecord(a.credentials, "sessions", record)
	if sharing || str(a.credentials, "activeClientId") == "" {
		a.credentials["activeClientId"] = id
	}
	return s.put(credentialKind, a.credentials)
}

func (a chatAccounts) selectedMethod(method string) (object, object) {
	if method == "chatgpt-change-account" {
		return nil, nil
	}
	id := a.selected()
	if strings.HasPrefix(method, "chatgpt-profile:") {
		id = strings.TrimPrefix(method, "chatgpt-profile:")
	}
	return a.profile(id), a.session(id)
}

func (s chatAccountStore) clearActive(a chatAccounts) error {
	id := str(a.credentials, "activeClientId")
	record, profile := a.session(id), a.profile(id)
	if record != nil && profile != nil && (profile["subject"] == nil || profile["email"] == nil) {
		profile["subject"], profile["email"] = record["subject"], record["email"]
		if err := s.put(registrationKind, a.registrations); err != nil {
			return err
		}
	}
	sessions := slices.DeleteFunc(arrayField(a.credentials, "sessions"), func(v any) bool { return asObject(v)["clientId"] == id })
	a.credentials["activeClientId"], a.credentials["sessions"] = nil, sessions
	if len(sessions) > 0 {
		return s.put(credentialKind, a.credentials)
	}
	if err := os.Remove(s.path(credentialKind)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
