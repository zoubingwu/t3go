package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
)

const trackedFolderLimit = 128

type scannedFolder struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Source string `json:"source"`
	Git    bool   `json:"isGitRepository"`
}

type folderScan struct {
	Root    string          `json:"workspaceRoot"`
	Git     bool            `json:"isGitRepository"`
	File    *string         `json:"codeWorkspaceFile"`
	Folders []scannedFolder `json:"folders"`
}

func resolveFrom(root, entry string) string {
	if filepath.IsAbs(entry) {
		return filepath.Clean(entry)
	}
	return filepath.Join(root, entry)
}

func folderExists(path string) bool { _, err := os.Stat(path); return err == nil }
func folderDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func folderState(path string) string {
	if folderExists(filepath.Join(path, ".git")) {
		return "git"
	}
	if folderExists(path) {
		return "plain"
	}
	return "missing"
}

func boundedFolderName(name string) string {
	return strings.TrimRight(utf16Prefix(strings.TrimLeft(name, jsWhitespace), 128), jsWhitespace)
}

func directoryNames(path string) ([]string, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name()
	}
	slices.SortFunc(names, func(a, b string) int { return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b))) })
	return names, nil
}

func folderDocument(file string) object {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	var doc object
	if json.Unmarshal(lenientJSON(b), &doc) != nil {
		return nil
	}
	return doc
}

func listedWorkspace(root, file string) ([]scannedFolder, bool) {
	doc := folderDocument(file)
	if doc == nil {
		return nil, false
	}
	rows, ok := doc["folders"].([]any)
	if _, present := doc["folders"]; present && !ok {
		return nil, false
	}
	var listed []scannedFolder
	for _, row := range rows {
		f, ok := row.(object)
		if !ok {
			return nil, false
		}
		for _, key := range []string{"path", "name"} {
			if v, has := f[key]; has {
				if _, ok := v.(string); !ok {
					return nil, false
				}
			}
		}
		entry := strings.Trim(rawString(f, "path"), jsWhitespace)
		if entry == "" {
			continue
		}
		path := resolveFrom(root, entry)
		name := boundedFolderName(rawString(f, "name"))
		if name == "" {
			name = boundedFolderName(filepath.Base(path))
		}
		listed = append(listed, scannedFolder{Path: path, Name: name, Source: "code-workspace"})
	}
	return listed, true
}

var moduleSection = regexp.MustCompile(`^\s*\[((?:"(?:\\.|[^"\\])*"|[^\]"])*)\]`)
var submoduleHeader = regexp.MustCompile(`(?i)^submodule(?:\s+"|\.)`)
var moduleKey = regexp.MustCompile(`(?i)^\s*([a-z][a-z0-9-]*)\s*=(.*)$`)

func modulePaths(file string) map[string]bool {
	set := map[string]bool{}
	for _, p := range orderedModulePaths(file) {
		set[p] = true
	}
	return set
}

func orderedModulePaths(file string) []string {
	b, _ := os.ReadFile(file)
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	var paths []string
	inSubmodule := false
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		for {
			h := moduleSection.FindStringSubmatch(line)
			if h == nil {
				break
			}
			inSubmodule = submoduleHeader.MatchString(h[1])
			line = line[len(h[0]):]
		}
		key := moduleKey.FindStringSubmatch(line)
		if key == nil {
			continue
		}
		raw := key[2]
		var val, spaces strings.Builder
		quoted := false
		for j := 0; j < len(raw); j++ {
			ch := raw[j]
			if !quoted && (ch == ' ' || ch == '\t' || ch == '\r') {
				if val.Len() > 0 {
					spaces.WriteByte(ch)
				}
				continue
			}
			if !quoted && (ch == '#' || ch == ';') {
				break
			}
			val.WriteString(spaces.String())
			spaces.Reset()
			switch ch {
			case '"':
				quoted = !quoted
			case '\\':
				if j+1 == len(raw) {
					i++
					if i < len(lines) {
						raw += lines[i]
					}
					continue
				}
				j++
				ch = raw[j]
				switch ch {
				case 'n':
					ch = '\n'
				case 't':
					ch = '\t'
				case 'b':
					ch = '\b'
				}
				val.WriteByte(ch)
			default:
				val.WriteByte(ch)
			}
		}
		if path := strings.TrimRight(val.String(), "/"); inSubmodule && strings.EqualFold(key[1], "path") && path != "" {
			paths = append(paths, path)
		}
	}
	return paths
}

func visibleFolder(name string) bool { return !strings.HasPrefix(name, ".") && name != "node_modules" }

func scanFolders(workspace string, limit int) (folderScan, error) {
	root := absDir(expandHome(strings.Trim(workspace, jsWhitespace)))
	out := folderScan{Root: root, Git: folderExists(filepath.Join(root, ".git")), Folders: []scannedFolder{}}
	names, err := directoryNames(root)
	if err != nil {
		return out, &rpcFailure{object{"_tag": "WorkspaceFoldersError", "operation": "scan", "detail": "Could not read " + root + "."}}
	}
	var candidates []scannedFolder
	for _, name := range names {
		if strings.HasSuffix(name, ".code-workspace") {
			path := filepath.Join(root, name)
			if listed, ok := listedWorkspace(root, path); ok {
				out.File = &path
				candidates = listed
			}
			break
		}
	}
	child := func(path string) {
		candidates = append(candidates, scannedFolder{Path: path, Name: boundedFolderName(filepath.Base(path)), Source: "child"})
	}
	for _, name := range names {
		if !visibleFolder(name) {
			continue
		}
		path := filepath.Join(root, name)
		git := filepath.Join(path, ".git")
		if folderDirectory(git) {
			child(path)
			continue
		}
		if folderExists(git) {
			continue
		}
		children, _ := directoryNames(path)
		for _, name := range children {
			if visibleFolder(name) && folderDirectory(filepath.Join(path, name, ".git")) {
				child(filepath.Join(path, name))
			}
		}
	}
	realRoot := realOrClean(root)
	modules := modulePaths(filepath.Join(root, ".gitmodules"))
	seen := map[string]bool{}
	for _, f := range candidates {
		real := realOrClean(f.Path)
		if seen[real] || inDirectory(real, realRoot) {
			continue
		}
		seen[real] = true
		rel, _ := filepath.Rel(root, f.Path)
		if modules[filepath.ToSlash(rel)] {
			continue
		}
		state := folderState(f.Path)
		if state == "missing" {
			continue
		}
		f.Git = state == "git"
		out.Folders = append(out.Folders, f)
		if limit > 0 && len(out.Folders) == limit {
			break
		}
	}
	return out, nil
}

func projectFile(root string) object {
	return decodeProjectFile(folderDocument(filepath.Join(root, "t3.json")))
}
func decodeProjectFile(doc object) object {
	if doc == nil {
		return nil
	}
	cfg, ok := decodeStoredShape(storageContracts.Roots["T3ProjectFile"], doc, "")
	if !ok {
		return nil
	}
	return cfg.(object)
}

func discoveredFolders(root string) []any {
	var ignored []string
	for _, v := range arrayField(projectFile(root), "ignoreRepositories") {
		ignored = append(ignored, resolveFrom(root, v.(string)))
	}
	isIgnored := func(path string) bool {
		return slices.ContainsFunc(ignored, func(parent string) bool { return inDirectory(parent, path) })
	}
	discovered := []any{}
	if !isIgnored(root) {
		scan, _ := scanFolders(root, 0)
		realRoot := realOrClean(root)
		for _, f := range scan.Folders {
			if !f.Git || isIgnored(f.Path) || !folderDirectory(filepath.Join(f.Path, ".git")) {
				continue
			}
			real := realOrClean(f.Path)
			if real != realRoot && inDirectory(realRoot, real) {
				discovered = append(discovered, object{"path": f.Path, "name": f.Name, "discovered": true})
			}
		}
	}
	return discovered
}

func mergeProjectFolders(discovered, stored []any) []any {
	found := make(map[string]bool, len(discovered))
	for _, v := range discovered {
		found[rawString(asObject(v), "path")] = true
	}
	added := []any{}
	for _, v := range stored {
		f := asObject(v)
		if f["discovered"] != true && !found[rawString(f, "path")] {
			added = append(added, f)
			if len(added) == trackedFolderLimit {
				break
			}
		}
	}
	limit := min(len(discovered), trackedFolderLimit-len(added))
	return append(discovered[:limit:limit], added...)
}

func projectFolders(root string, stored []any) []any {
	return mergeProjectFolders(discoveredFolders(root), stored)
}

func arrayField(m object, key string) []any { v, _ := m[key].([]any); return v }

func (s *Server) storedFolderProject(id string) (root string, stored []any, found bool, cause object) {
	var raw string
	err := s.db.QueryRow("SELECT workspace_root,tracked_folders_json FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", id).Scan(&root, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, sqliteFailure(err)
	}
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return "", nil, false, namedCause("SchemaError", "Expected a valid JSON string\n  at [0][\"trackedFolders\"]", nil)
	}
	shape := storageContracts.Roots["ProjectTrackedFolders"]
	result, ok := decodeStoredShape(shape, v, "")
	if !ok {
		return "", nil, false, namedCause("SchemaError", settingShapeError(shape, v, "[0][\"trackedFolders\"]").Error(), nil)
	}
	return root, result.([]any), true, nil
}

func (s *Server) listFolders(id string) (object, error) {
	root, stored, found, cause := s.storedFolderProject(id)
	if cause != nil {
		return nil, &rpcFailure{object{"_tag": "WorkspaceFoldersError", "operation": "list", "detail": "Failed to read project."}}
	}
	if !found {
		return nil, &rpcFailure{object{"_tag": "WorkspaceFoldersError", "operation": "list", "detail": fmt.Sprintf("Project %s was not found.", id)}}
	}
	list := projectFolders(root, stored)
	for _, v := range list {
		f := asObject(v)
		f["state"] = folderState(rawString(f, "path"))
	}
	return object{"folders": list}, nil
}
