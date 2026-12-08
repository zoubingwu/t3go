package server

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/fsnotify/fsnotify"
)

const settingsString = `"(?:[^"\\]|\\.)*"`

var settingsComments = regexp.MustCompile(settingsString + `|//[^\r\n]*|/\*(?s:.*?)\*/`)
var settingsCommas = regexp.MustCompile(settingsString + `|,\s*[}\]]`)

func lenientJSON(b []byte) []byte {
	if !json.Valid(b) {
		b = settingsComments.ReplaceAllFunc(b, func(m []byte) []byte {
			if m[0] == '/' {
				return []byte(" ")
			}
			return m
		})
		b = settingsCommas.ReplaceAllFunc(b, func(m []byte) []byte {
			if m[0] == ',' {
				return m[1:]
			}
			return m
		})
	}
	return b
}

func readSettingsData(path string) (object, error) {
	b, e := os.ReadFile(path)
	if errors.Is(e, os.ErrNotExist) {
		return object{}, nil
	}
	if e != nil {
		return nil, e
	}
	b = lenientJSON(b)
	var raw object
	if e = json.Unmarshal(b, &raw); e != nil || raw == nil {
		msg := "Expected object"
		if !json.Valid(b) {
			msg = "Expected a valid JSON string"
		}
		return nil, &rpcFailure{object{"_tag": "ServerSettingsError", "settingsPath": path, "operation": "read-file", "cause": object{"name": "SchemaError", "message": msg}}}
	}
	if hosts := asObject(raw["sourceControlHosts"]); asObject(hosts["github"]) != nil {
		hosts["github"] = orderedGithubFields(asObject(hosts["github"]), func() json.RawMessage { return rawObjectField(rawObjectField(b, "sourceControlHosts"), "github") })
	} else if fields := asObject(raw["github"]); fields != nil {
		raw["github"] = orderedGithubFields(fields, func() json.RawMessage { return rawObjectField(b, "github") })
	}
	if style, ok := raw["sourceControlWritingStyle"]; ok {
		raw["sourceControlWritingStyle"] = decodeLegacyWritingStyle(style)
	}
	normalizeStoredModelSettings(raw)
	if e = decodeStoredProjectSettings(raw); e != nil {
		return nil, &rpcFailure{object{"_tag": "ServerSettingsError", "settingsPath": path, "operation": "read-file", "cause": object{"name": "SchemaError", "message": e.Error()}}}
	}
	return raw, nil
}

// Runtime readers consult policy without persisting its overlay to the user's file.
func (s *Server) readEffectiveSettings() (object, error) {
	raw, err := readSettingsData(s.settingsPath())
	if err != nil {
		return nil, err
	}
	return s.policy.applyManagedSettings(raw), nil
}

func settingsFileTarget(path string) (string, error) {
	// Readlink still resolves the intended file when a dotfiles target is missing.
	for hop := 0; hop <= 40; hop++ {
		info, e := os.Lstat(path)
		if errors.Is(e, os.ErrNotExist) {
			return path, nil
		}
		if e != nil {
			return "", e
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return path, nil
		}
		next, e := os.Readlink(path)
		if e != nil {
			return "", e
		}
		if !filepath.IsAbs(next) {
			base, err := filepath.EvalSymlinks(filepath.Dir(path))
			if err != nil {
				return "", err
			}
			next = filepath.Join(base, next)
		}
		path = filepath.Clean(next)
	}
	return "", errors.New("too many settings file symlinks")
}

func (s *Server) watchSettings() {
	w, e := fsnotify.NewWatcher()
	if e != nil {
		return
	}
	path := s.settingsPath()
	var target string
	syncPaths := func() {
		target, _ = settingsFileTarget(path)
		dirs := map[string]bool{filepath.Dir(path): true}
		if target != "" && target != path {
			dir := filepath.Dir(target)
			dirs[dir] = true
			dirs[filepath.Dir(dir)] = true
		}
		for _, p := range w.WatchList() {
			if !dirs[p] {
				_ = w.Remove(p)
			}
		}
		for dir := range dirs {
			_ = w.Add(dir)
		}
	}
	syncPaths()
	s.jobs.Go(func() {
		defer w.Close()
		timer := time.NewTimer(time.Hour)
		timer.Stop()
		defer timer.Stop()
		keyTimer := time.NewTimer(100 * time.Millisecond)
		defer keyTimer.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case _, open := <-w.Errors:
				if !open {
					return
				}
			case ev, open := <-w.Events:
				if !open {
					return
				}
				if ev.Name == s.keyPath() {
					keyTimer.Reset(100 * time.Millisecond)
				}
				if ev.Name == path || ev.Name == target || (target != "" && ev.Name == filepath.Dir(target)) {
					if target != "" && ev.Name == filepath.Dir(target) && ev.Op&(fsnotify.Create|fsnotify.Rename|fsnotify.Remove) != 0 {
						_ = w.Remove(ev.Name)
					}
					syncPaths()
					timer.Reset(100 * time.Millisecond)
				}
			case <-keyTimer.C:
				s.keys.mu.Lock()
				_, _ = s.reloadKeys(false)
				s.keys.mu.Unlock()
			case <-timer.C:
				s.settingsMu.Lock()
				raw, err := readSettingsData(path)
				if err == nil {
					if changed, e := s.reconcileProjectSettings(raw, false); e == nil {
						_ = s.migrateGithubSettings(raw, changed, false)
					}
				}
				settings, err := s.settings()
				if err == nil {
					s.publishConfig(object{"version": 1, "type": "settingsUpdated", "payload": object{"settings": settings}})
				}
				s.settingsMu.Unlock()
			}
		}
	})
}
