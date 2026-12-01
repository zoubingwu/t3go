package server

import (
	"crypto/sha256"
	"encoding/base64"
	"io"
	"maps"
	"slices"
	"strings"
)

type identityChange struct {
	root  string
	value object
}

func (s *Server) signalIdentity(change identityChange) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		if sub.topic != "shell" {
			continue
		}
		if len(sub.identities) >= 256 {
			sub.identities = sub.identities[1:]
		}
		sub.identities = append(sub.identities, change)
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
}

func (s *Server) enrichShellProjects(snap object) []string {
	var roots []string
	seen := map[string]bool{}
	for _, p := range snap["projects"].([]object) {
		root := rawString(p, "workspaceRoot")
		if resolved := s.enrichProject(p); resolved && !seen[root] {
			roots = append(roots, root)
			seen[root] = true
		}
	}
	return roots
}

func identityFrame(snap object, roots []string) object {
	selected := map[string]bool{}
	for _, root := range roots {
		selected[root] = true
	}
	projects := []object{}
	for _, p := range snap["projects"].([]object) {
		if selected[rawString(p, "workspaceRoot")] {
			projects = append(projects, p)
		}
	}
	frame := maps.Clone(snap)
	frame["projects"], frame["threads"], frame["archivedThreads"] = projects, []object{}, []object{}
	return object{"kind": "snapshot", "snapshot": frame, "resolvedRepositoryIdentityRoots": roots}
}

func (s *Server) liveIdentityFrame(changes []identityChange) (object, error) {
	tx, err := s.exportReaders.BeginTx(s.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var seq int64
	if err = tx.QueryRow(shellSequenceSQL).Scan(&seq); err != nil {
		return nil, err
	}
	rows, err := projectRows(tx, true)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	roots := []string{}
	byRoot := map[string]object{}
	for _, change := range changes {
		if _, seen := byRoot[change.root]; !seen {
			roots = append(roots, change.root)
		}
		byRoot[change.root] = change.value
	}
	for _, p := range rows {
		p["repositoryIdentity"] = byRoot[rawString(p, "workspaceRoot")]
	}
	return identityFrame(object{"schemaVersion": 2, "snapshotSequence": seq, "projects": rows}, roots), nil
}

func dedupeIdentityFrames(frames []object, last *string) []object {
	out := frames[:0]
	for _, frame := range frames {
		if roots, ok := frame["resolvedRepositoryIdentityRoots"].([]string); ok {
			keys := slices.Clone(roots)
			slices.Sort(keys)
			key := jsonValue([]any{keys, asObject(frame["snapshot"])["projects"]})
			if key == *last {
				continue
			}
			*last = key
		} else if k := frame["kind"]; k == "snapshot" || k == "project.updated" || k == "project.removed" {
			*last = ""
		}
		out = append(out, frame)
	}
	return out
}

// The client returns this digest when resuming a cached HTTP snapshot. The reference
// hashes JSON.stringify output, including the insertion order of each identity field.
func projectIdentitiesDigest(projects []object) string {
	hash := sha256.New()
	for _, p := range projects {
		identity := "null"
		if v := asObject(p["repositoryIdentity"]); v != nil {
			identity = orderedIdentityJSON(v, "canonicalKey", "locator", "rootPath", "displayName", "provider", "owner", "name", "origin")
		}
		io.WriteString(hash, "["+jsJSON(p["id"])+","+identity+"]")
	}
	return base64.RawURLEncoding.EncodeToString(hash.Sum(nil))
}

func orderedIdentityJSON(v object, fields ...string) string {
	parts := make([]string, 0, len(fields))
	for _, key := range fields {
		value, ok := v[key]
		if !ok {
			continue
		}
		var raw string
		switch key {
		case "locator":
			raw = orderedIdentityJSON(asObject(value), "source", "remoteName", "remoteUrl")
		case "origin":
			raw = orderedIdentityJSON(asObject(value), "canonicalKey", "remoteUrl", "displayName")
		default:
			raw = jsJSON(value)
		}
		parts = append(parts, `"`+key+`":`+raw)
	}
	return "{" + strings.Join(parts, ",") + "}"
}
