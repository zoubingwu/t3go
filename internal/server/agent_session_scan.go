package server

import (
	"bufio"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

type cliTranscript struct {
	driver, instance, path, id, cwd, project, branch, name string
	info                                                   os.FileInfo
}
type cliWorkspace struct {
	root, branch string
	git          object
}
type sessionDiscovery struct {
	files      []cliTranscript
	workspaces map[string]cliWorkspace
	truncated  bool
}

func realCLIPath(p string) string {
	p = filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return p
}
func pathAtOrUnder(parent, path string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && filepath.IsLocal(rel)
}

func (s *Server) sessionWorkspace(ctx context.Context, cwd string) cliWorkspace {
	path := expandHome(strings.TrimSpace(cwd))
	if !filepath.IsAbs(path) {
		return cliWorkspace{}
	}
	path = filepath.Clean(path)
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return cliWorkspace{}
	}
	real := realCLIPath(path)
	home, _ := os.UserHomeDir()
	for _, base := range []string{home, os.TempDir(), "/tmp", "/private/tmp"} {
		if real == realCLIPath(base) {
			return cliWorkspace{}
		}
	}
	for _, base := range []string{s.Base, filepath.Join(home, "Downloads"), filepath.Join(home, "Documents", "Codex")} {
		if pathAtOrUnder(realCLIPath(base), real) {
			return cliWorkspace{}
		}
	}
	w := cliWorkspace{root: path}
	info, err = os.Stat(filepath.Join(path, ".git"))
	if err != nil {
		return w
	}
	if !info.IsDir() {
		common, code := identityGit(ctx, path, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if code != 0 || filepath.Base(common) != ".git" {
			return cliWorkspace{}
		}
		w.root = filepath.Dir(common)
		w.branch, _ = identityGit(ctx, path, "symbolic-ref", "--short", "-q", "HEAD")
	}
	w.git = object{"remoteKey": nil, "repository": nil}
	if remote, code := identityGit(ctx, w.root, "config", "--local", "--get", "remote.origin.url"); code == 0 {
		if repo, ok := githubRemote(remote); ok {
			w.git["repository"] = repo.owner + "/" + repo.name
			w.git["remoteKey"] = pullRemoteKey(remote)
		}
	}
	return w
}

func readCLIRecords(ctx context.Context, path string, info os.FileInfo, limit int64, visit func(object) bool) error {
	f, err := os.OpenFile(path, os.O_RDONLY|nonblockFlag|nofollowFlag, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if opened, e := f.Stat(); e != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return errors.New("transcript changed")
	}
	var r io.Reader = f
	if strings.HasSuffix(path, ".zst") {
		d, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(128<<20))
		if err != nil {
			return err
		}
		defer d.Close()
		r = d
	}
	budget := &io.LimitedReader{R: r, N: limit + 1}
	sc := bufio.NewScanner(budget)
	sc.Buffer(make([]byte, 4096), int(min(limit+1, 32<<20)))
	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var row object
		if json.Unmarshal(sc.Bytes(), &row) == nil && !visit(row) {
			return nil
		}
	}
	if budget.N == 0 {
		return errors.New("transcript exceeded read budget")
	}
	return sc.Err()
}

func codexSessionRoots(ctx context.Context, home string) map[string]string {
	path := filepath.Join(home, "state_5.sqlite")
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	db, err := sql.Open("sqlite", sqliteFileURI(path, "ro"))
	if err != nil {
		return nil
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT t.id,p.path FROM threads t JOIN project_roots p ON p.project_id=t.project_id ORDER BY t.rowid DESC,p.position LIMIT 100000`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	result := map[string]string{}
	for rows.Next() {
		var id, root string
		if rows.Scan(&id, &root) == nil && result[id] == "" {
			result[id] = root
		}
	}
	return result
}

func codexSessionNames(ctx context.Context, home string) map[string]string {
	file := filepath.Join(home, "session_index.jsonl")
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	names := map[string]string{}
	_ = readCLIRecords(ctx, file, info, 1<<20, func(m object) bool {
		if name := strings.TrimSpace(rawString(m, "thread_name")); name != "" {
			names[str(m, "id")] = name
		}
		return true
	})
	return names
}

func (s *Server) discoverSessions(ctx context.Context) (sessionDiscovery, error) {
	d := sessionDiscovery{workspaces: map[string]cliWorkspace{}}
	settings, err := s.runtimeSettings()
	if err != nil {
		return d, err
	}
	entries := providerEntries(settings)
	home, _ := os.UserHomeDir()
	for _, driver := range []string{"claudeAgent", "codex"} {
		var ids []string
		for id, v := range entries {
			if asObject(v)["driver"] == driver && configuredProvider(settings, id).enabled {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		if n := slices.Index(ids, driver); n > 0 {
			copy(ids[1:n+1], ids[:n])
			ids[0] = driver
		}
		seen := map[string]bool{}
		for _, id := range ids {
			instance := asObject(entries[id])
			cfg := asObject(instance["config"])
			variable, folder, sub := "CODEX_HOME", ".codex", "sessions"
			if driver == "claudeAgent" {
				variable, folder, sub = "CLAUDE_CONFIG_DIR", ".claude", "projects"
			}
			fromEnv := os.Getenv(variable)
			for _, v := range arrayField(instance, "environment") {
				if p := asObject(v); p["name"] == variable {
					fromEnv = rawString(p, "value")
				}
			}
			base := realCLIPath(expandHome(cmp.Or(strings.TrimSpace(rawString(cfg, "homePath")), fromEnv, filepath.Join(home, folder))))
			if seen[base] {
				continue
			}
			seen[base] = true
			s.scanCLIHome(ctx, &d, driver, id, base, sub)
			if ctx.Err() != nil {
				return d, ctx.Err()
			}
		}
	}
	return d, nil
}

func readCLIHeader(ctx context.Context, driver, id, path string, info os.FileInfo) cliTranscript {
	f := cliTranscript{driver: driver, instance: id, path: path, info: info}
	if driver == "claudeAgent" {
		f.id = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	_ = readCLIRecords(ctx, path, info, 1<<20, func(r object) bool {
		p := asObject(r["payload"])
		if driver == "codex" && r["type"] == "session_meta" {
			source := asObject(p["source"])
			if source["subagent"] != nil || source["subAgent"] != nil {
				return false
			}
			f.id = cmp.Or(str(p, "id"), str(p, "session_id"))
		}
		f.cwd = cmp.Or(rawString(r, "cwd"), rawString(p, "cwd"))
		if driver == "claudeAgent" && rawString(r, "sessionId") != "" {
			f.id = rawString(r, "sessionId")
		}
		return f.cwd == ""
	})
	return f
}

func (s *Server) scanCLIHome(ctx context.Context, d *sessionDiscovery, driver, id, base, sub string) {
	var roots, names map[string]string
	if driver == "codex" {
		roots = codexSessionRoots(ctx, base)
		names = codexSessionNames(ctx, base)
	}
	dir := filepath.Join(base, sub)
	visits, count := 0, 0
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return fs.SkipAll
		}
		if walkErr != nil {
			return nil
		}
		visits++
		if visits > 20000 || count >= 5000 {
			d.truncated = true
			return fs.SkipAll
		}
		rel, _ := filepath.Rel(dir, path)
		depth := strings.Count(rel, string(filepath.Separator))
		maxDepth := 3
		if driver == "claudeAgent" {
			maxDepth = 1
		}
		if entry.IsDir() {
			if depth >= maxDepth {
				return fs.SkipDir
			}
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 || depth != maxDepth {
			return nil
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".jsonl") && !(driver == "codex" && strings.HasSuffix(name, ".jsonl.zst")) {
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		count++
		f := readCLIHeader(ctx, driver, id, path, info)
		if f.cwd == "" {
			return nil
		}
		w, exists := d.workspaces[f.cwd]
		if !exists {
			w = s.sessionWorkspace(ctx, f.cwd)
			d.workspaces[f.cwd] = w
		}
		if w.root == "" && roots[f.id] != "" {
			f.cwd = roots[f.id]
			w = s.sessionWorkspace(ctx, f.cwd)
			d.workspaces[f.cwd] = w
		}
		if w.root != "" {
			f.project, f.branch, f.name = w.root, w.branch, names[f.id]
			d.files = append(d.files, f)
		}
		return nil
	})
}

func (s *Server) scanAgentSessions(ctx context.Context) (object, error) {
	d, err := s.discoverSessions(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.exportReaders.QueryContext(ctx, "SELECT project_id,workspace_root FROM projection_projects WHERE deleted_at IS NULL")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	projects := map[string][2]string{}
	for rows.Next() {
		var id, path string
		if err := rows.Scan(&id, &path); err != nil {
			return nil, err
		}
		projects[realCLIPath(path)] = [2]string{id, path}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	type group struct {
		path    string
		git     object
		sources []string
		count   int
		last    time.Time
	}
	groups := map[string]*group{}
	for _, f := range d.files {
		key := realCLIPath(f.project)
		g := groups[key]
		if g == nil {
			g = &group{path: f.project, git: d.workspaces[f.cwd].git}
			groups[key] = g
		}
		g.count++
		if !slices.Contains(g.sources, f.driver) {
			g.sources = append(g.sources, f.driver)
		}
		if f.info.ModTime().After(g.last) {
			g.last = f.info.ModTime()
		}
	}
	out := []object{}
	for key, g := range groups {
		p, known := projects[key]
		row := object{"sources": g.sources, "threadCount": g.count, "lastActiveAt": iso(g.last), "alreadyImported": known, "git": g.git}
		if known {
			row["projectId"] = p[0]
			g.path = p[1]
		}
		row["title"], row["path"] = filepath.Base(g.path), g.path
		out = append(out, row)
	}
	slices.SortFunc(out, func(a, b object) int {
		if c := strings.Compare(str(b, "lastActiveAt"), str(a, "lastActiveAt")); c != 0 {
			return c
		}
		return strings.Compare(str(a, "path"), str(b, "path"))
	})
	result := object{"scannedAt": now(), "candidates": out}
	if d.truncated {
		result["truncated"] = true
	}
	return result, nil
}
