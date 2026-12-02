package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/maphash"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func (s *Server) addTaskRepository(ctx context.Context, id, input string) (*taskCheckout, error) {
	refuse := func(detail string) error { return taskFolderFailure("add-repository", detail, nil) }
	var path, branch sql.NullString
	var project string
	err := s.db.QueryRowContext(ctx, `SELECT json_extract(payload_json,'$.worktreePath'),json_extract(payload_json,'$.branch'),project_id FROM orchestration_v2_projection_threads WHERE thread_id=? AND deleted_at IS NULL`, id).Scan(&path, &branch, &project)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, taskFolderFailure("add-repository", "Could not read the thread: Could not read the shell snapshot.", sqliteFailure(err))
	}
	if !path.Valid || !branch.Valid {
		return nil, refuse("This thread does not work in a worktree.")
	}
	settings, err := s.settings()
	if err != nil {
		return nil, refuse("Could not read settings: " + err.Error())
	}
	require := func(p string) (*taskCheckout, error) {
		t, err := s.findTask(p)
		if err == nil && t == nil {
			err = refuse(fmt.Sprintf("%q is not inside a task folder.", p))
		}
		return t, err
	}
	t, err := require(path.String)
	if err != nil {
		return nil, err
	}
	slot := &s.taskLeases[maphash.String(gitSlotSeed, t.Root)%uint64(len(s.taskLeases))]
	slot.Lock()
	defer slot.Unlock()
	t, err = require(t.Root)
	if err != nil {
		return nil, err
	}
	name := branch.String
	var checked string
	if t.ProjectIsWorktree {
		checked = t.ProjectPath
	} else if len(t.Repositories) > 0 {
		checked = t.Repositories[0].Checkout
	}
	if checked != "" {
		if active := gitRead(ctx, checked, "branch", "--show-current"); active != "" {
			name = active
		}
	}
	root, stored, found, cause := s.storedFolderProject(t.ProjectID)
	if cause != nil {
		return nil, taskFolderFailure("add-repository", "Could not read the project: Project store operation 'get' failed.", cause)
	}
	if !found {
		return nil, refuse("Project " + t.ProjectID + " was not found.")
	}
	repo := taskRepository{Path: absDir(input)}
	for _, v := range projectFolders(root, stored) {
		f := asObject(v)
		if rawString(f, "path") == repo.Path {
			repo.Name = rawString(f, "name")
			break
		}
	}
	if repo.Name == "" {
		return nil, refuse(fmt.Sprintf("%q is not a tracked folder of the project.", input))
	}
	if !folderExists(filepath.Join(repo.Path, ".git")) {
		return nil, refuse(fmt.Sprintf("%q is not a Git repository.", input))
	}
	if taskSubmodule(repo.Path) {
		return nil, refuse(repo.Name + " is a submodule, so it comes with its repository.")
	}
	if slices.ContainsFunc(t.Repositories, func(v taskRepository) bool { return v.Path == repo.Path }) {
		return nil, refuse(repo.Name + " already has a worktree in this thread.")
	}
	if !inDirectory(t.Anchor, repo.Path) {
		return nil, refuse(repo.Name + " lies outside the folders this thread's worktree was laid out for. Start a new worktree thread to include it.")
	}
	repo.Checkout = t.mapped(repo.Path)
	linked := false
	occupied := refuse(repo.Checkout + " already holds files, so no worktree can go there.")
	if err = s.checkTaskLocation(t); err != nil {
		return nil, refuse(err.Error())
	}
	if !t.ProjectIsWorktree && repo.Path != t.ProjectRoot && inDirectory(t.ProjectRoot, repo.Path) {
		_, e := os.Readlink(repo.Checkout)
		linked = e == nil
		ready, e := openLinkedTaskPath(t.ProjectRoot, t.ProjectPath, repo.Path)
		if e != nil {
			return nil, refuse("Could not prepare the folder: " + e.Error())
		}
		if !ready {
			return nil, occupied
		}
	}
	if !safeTaskDestination(t.Root, repo.Checkout) || taskOccupied(repo.Checkout) {
		return nil, occupied
	}
	relink := func() {
		if linked {
			if info, e := os.Lstat(repo.Checkout); e == nil && info.IsDir() {
				_ = os.Remove(repo.Checkout)
			}
			_ = os.Symlink(repo.Path, repo.Checkout)
		}
	}
	r := gitInput{cwd: repo.Path, name: name}
	if !taskHasCommit(ctx, r.cwd, "refs/heads/"+name) {
		r.newRef = name
		r.name, r.baseRef, err = taskBranchStart(ctx, r.cwd, "", taskStartsFromOrigin(settings, project))
	}
	if err == nil {
		err = os.MkdirAll(filepath.Dir(repo.Checkout), 0755)
	}
	if err == nil {
		err = createGitWorktree(ctx, r, repo.Checkout, submoduleSetting(settings, ""))
	}
	if err != nil {
		relink()
		var nested object
		var f *rpcFailure
		if errors.As(err, &f) {
			nested = f.value
		}
		return nil, taskFolderFailure("add-repository", "Could not create the "+repo.Name+" worktree: "+taskErrorDetail(err), nested)
	}
	t.Repositories = append(t.Repositories, repo)
	if err = s.putTask(*t); err != nil {
		cleanup := context.WithoutCancel(ctx)
		if removeGitWorktree(cleanup, r.cwd, repo.Checkout, true) == nil && r.newRef != "" {
			gitRun(cleanup, r.cwd, 10*time.Second, "branch", "-D", "--", name)
		}
		relink()
		return nil, taskFolderFailure("read", "Could not read task folders.", sqliteFailure(err))
	}
	return t, nil
}

func openLinkedTaskPath(source, target, repo string) (bool, error) {
	rel, err := filepath.Rel(source, repo)
	if err != nil || !filepath.IsLocal(rel) {
		return false, err
	}
	parts := strings.Split(rel, string(filepath.Separator))
	for i, part := range parts {
		source, target = filepath.Join(source, part), filepath.Join(target, part)
		link, e := os.Readlink(target)
		last := i == len(parts)-1
		if e == nil {
			if resolveFrom(filepath.Dir(target), link) != source {
				return false, nil
			}
			if e = os.Remove(target); e != nil {
				return false, e
			}
			if !last {
				e = linkTaskProject(source, target, filepath.Join(source, parts[i+1]), nil)
			}
		} else if !last {
			e = os.MkdirAll(target, 0755)
		} else {
			e = nil
		}
		if e != nil {
			return false, e
		}
	}
	return true, nil
}
