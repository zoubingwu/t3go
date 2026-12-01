package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type taskRepository struct {
	Name     string `json:"name"`
	Path     string `json:"repositoryPath"`
	Checkout string `json:"worktreePath"`
}
type taskCheckout struct {
	layoutRefusal     func() string
	Root              string           `json:"root"`
	ProjectID         string           `json:"projectId"`
	ProjectRoot       string           `json:"projectRoot"`
	Anchor            string           `json:"anchor"`
	ProjectPath       string           `json:"projectPath"`
	ProjectIsWorktree bool             `json:"projectIsWorktree"`
	Repositories      []taskRepository `json:"repositories"`
}
type taskPlan struct {
	taskCheckout
	selected, tracked []taskRepository
	createdBranches   map[string]bool
}

func (s *Server) taskPlan(ctx context.Context, cwd string) (*taskPlan, error) {
	var id string
	err := s.db.QueryRow("SELECT project_id FROM projection_projects WHERE workspace_root=? AND deleted_at IS NULL ORDER BY created_at,project_id LIMIT 1", cwd).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.selectedTaskPlan(ctx, id, "", nil)
}
func (s *Server) selectedTaskPlan(ctx context.Context, id, title string, requested []any) (*taskPlan, error) {
	root, stored, found, cause := s.storedFolderProject(id)
	if cause != nil {
		return nil, errors.New("Could not read the project: Project store operation 'get' failed.")
	}
	if !found {
		return nil, nil
	}
	p := &taskPlan{taskCheckout: taskCheckout{ProjectID: id, ProjectRoot: root, Anchor: root, ProjectIsWorktree: folderExists(filepath.Join(root, ".git")), Repositories: []taskRepository{}}}
	folders := projectFolders(root, stored)
	for _, v := range folders {
		f := asObject(v)
		path := rawString(f, "path")
		if path == root || !folderExists(filepath.Join(path, ".git")) || taskSubmodule(path) {
			continue
		}
		parent := p.Anchor
		for !inDirectory(parent, path) && filepath.Dir(parent) != parent {
			parent = filepath.Dir(parent)
		}
		if !inDirectory(parent, path) {
			continue
		}
		p.Anchor = parent
		p.tracked = append(p.tracked, taskRepository{Name: rawString(f, "name"), Path: path})
	}
	if len(p.tracked) == 0 && len(requested) == 0 && asObject(projectFile(root)["worktreeLayout"]) == nil {
		return nil, nil
	}
	candidates := p.tracked
	if requested != nil {
		candidates = nil
		for _, v := range requested {
			name := rawString(asObject(v), "path")
			source := absDir(name)
			i := slices.IndexFunc(folders, func(f any) bool { return rawString(asObject(f), "path") == source })
			if i < 0 {
				return nil, fmt.Errorf("%q is not a tracked folder of project %q.", name, title)
			}
			if taskSubmodule(source) {
				continue
			}
			if source == root || !folderExists(filepath.Join(source, ".git")) {
				return nil, fmt.Errorf("%q is not a Git repository, so it cannot get a worktree.", name)
			}
			if !inDirectory(p.Anchor, source) {
				return nil, fmt.Errorf("%q shares no common root with the project folder %s, so the two cannot be laid out in one worktree folder.", source, root)
			}
			if !slices.ContainsFunc(candidates, func(r taskRepository) bool { return r.Path == source }) {
				candidates = append(candidates, taskRepository{Name: rawString(asObject(folders[i]), "name"), Path: source})
			}
		}
	} else if len(candidates) > 8 {
		candidates = nil
	}
	for _, repo := range candidates {
		if taskHasCommit(ctx, repo.Path, "HEAD") {
			p.selected = append(p.selected, repo)
		}
	}
	return p, nil
}
func taskSubmodule(path string) bool {
	for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if folderExists(filepath.Join(dir, ".git")) {
			rel, _ := filepath.Rel(dir, path)
			return modulePaths(filepath.Join(dir, ".gitmodules"))[filepath.ToSlash(rel)]
		}
	}
	return false
}
func taskHasCommit(ctx context.Context, cwd, ref string) bool {
	return gitRead(ctx, cwd, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}") != ""
}
func taskBranchStart(ctx context.Context, cwd, wanted string, origin bool) (ref, base string) {
	name := strings.TrimPrefix(strings.TrimPrefix(wanted, "refs/heads/"), "origin/")
	if name == "" || name == "HEAD" || (!taskHasCommit(ctx, cwd, "refs/heads/"+name) && !taskHasCommit(ctx, cwd, "refs/remotes/origin/"+name)) {
		name = strings.TrimPrefix(gitRead(ctx, cwd, "rev-parse", "--verify", "--quiet", "--symbolic-full-name", "refs/remotes/origin/HEAD"), "refs/remotes/origin/")
		if name == "" {
			name = reviewHead(ctx, cwd)
		}
	}
	ref = "HEAD"
	if name != "" {
		if taskHasCommit(ctx, cwd, "refs/heads/"+name) {
			ref = name
		} else if taskHasCommit(ctx, cwd, "refs/remotes/origin/"+name) {
			ref = "origin/" + name
		}
	}
	if origin && ref != "HEAD" {
		remote := gitRead(ctx, cwd, "config", "--get", "branch."+ref+".remote")
		merge := strings.TrimPrefix(gitRead(ctx, cwd, "config", "--get", "branch."+ref+".merge"), "refs/heads/")
		if remote == "" || remote == "." || merge == "" {
			remote = "origin"
			merge = name
		}
		if slices.Contains(strings.Split(gitRead(ctx, cwd, "remote"), "\n"), remote) && gitRun(ctx, cwd, 5*time.Second, "check-ref-format", "refs/heads/"+merge).code == 0 {
			target := "refs/remotes/" + remote + "/" + merge
			if gitRun(ctx, cwd, time.Minute, "fetch", "--no-tags", "--", remote, "+refs/heads/"+merge+":"+target).code == 0 {
				if sha := gitRead(ctx, cwd, "rev-parse", "--verify", target+"^{commit}"); sha != "" {
					return sha, target
				}
			}
		}
	}
	return ref, ref
}

var temporaryTaskBranch = regexp.MustCompile(`^(?:t3(?:code)?[-/][0-9a-f]{8}|t3code/[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12})$`)

func (p *taskPlan) branch(ctx context.Context, wanted string) (string, error) {
	read := func(cwd string) []string {
		return strings.Fields(gitRead(ctx, cwd, "for-each-ref", "--format=%(refname:strip=2)", "refs/heads"))
	}
	var names, project []string
	if p.ProjectIsWorktree {
		project = read(p.ProjectRoot)
		names = append(names, project...)
	}
	for _, r := range p.selected {
		names = append(names, read(r.Path)...)
	}
	requested := wanted
	if temporaryTaskBranch.MatchString(strings.ToLower(wanted)) && slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(wanted, n+"/") }) {
		i := strings.IndexAny(wanted, "/-") + 1
		requested = "t3-" + strings.ToLower(wanted[i:i+8])
	}
	collides := func(candidate string, names []string) bool {
		return slices.ContainsFunc(names, func(n string) bool {
			return n == candidate || strings.HasPrefix(n, candidate+"/") || strings.HasPrefix(candidate, n+"/")
		})
	}
	if collides(requested, project) {
		return requested, nil
	}
	for i := 1; i <= 50; i++ {
		name := requested
		if i > 1 {
			name = fmt.Sprintf("%s-%d", requested, i)
		}
		if !collides(name, names) {
			return name, nil
		}
	}
	return "", fmt.Errorf("No branch name based on %q is free in every repository.", requested)
}
func (p *taskPlan) claim(parent, branch string) error {
	dir := filepath.Base(p.Anchor)
	if dir == "." || filepath.Dir(p.Anchor) == p.Anchor {
		dir = "workspace"
	}
	prefix := filepath.Join(parent, dir, worktreeBasename(branch, p.ProjectID+"\x00"+p.Anchor+"\x00"+branch))
	if err := os.MkdirAll(filepath.Dir(prefix), 0755); err != nil {
		return err
	}
	for i := 1; ; i++ {
		p.Root = prefix
		if i > 1 {
			p.Root = fmt.Sprintf("%s-%d", prefix, i)
		}
		err := os.Mkdir(p.Root, 0755)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		p.ProjectPath = p.mapped(p.ProjectRoot)
		return nil
	}
}
func (t *taskCheckout) mapped(path string) string {
	rel, _ := filepath.Rel(t.Anchor, path)
	return filepath.Join(t.Root, rel)
}
func (s *Server) putTask(t taskCheckout) error {
	_, err := s.db.Exec(`INSERT INTO task_folders(root,real_root,project_id,project_root,anchor,project_path,project_is_worktree,repositories_json,created_at)
	VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(root) DO UPDATE SET project_path=excluded.project_path,project_is_worktree=excluded.project_is_worktree,repositories_json=excluded.repositories_json`, t.Root, realOrClean(t.Root), t.ProjectID, t.ProjectRoot, t.Anchor, t.ProjectPath, t.ProjectIsWorktree, jsonValue(t.Repositories), now())
	return err
}
func (s *Server) findTask(target string) (*taskCheckout, error) {
	result, err := s.taskFolder(target)
	if err != nil || result["taskFolder"] == nil {
		return nil, err
	}
	b, err := json.Marshal(result["taskFolder"])
	if err != nil {
		return nil, err
	}
	var t taskCheckout
	return &t, json.Unmarshal(b, &t)
}
