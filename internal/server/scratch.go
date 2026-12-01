package server

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"
)

type scratchProbe struct {
	mu         sync.Mutex
	done       bool
	repository string
}

func (s *Server) projectOwnerAt(root string) (string, error) {
	var id string
	err := s.db.QueryRow("SELECT project_id FROM projection_projects WHERE workspace_root=? AND deleted_at IS NULL LIMIT 1", root).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func scratchFailure(name, msg string, nested object) error {
	return projectDispatchFailure(msg, namedCause(name, msg, nested))
}

func (s *Server) probeScratch() error {
	p := &s.scratch
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.done {
		r := gitRun(s.ctx, s.Base, 10*time.Second, "rev-parse", "--show-toplevel")
		switch {
		case r.code == 0:
			p.repository = strings.TrimSpace(r.stdout)
		case strings.Contains(r.stderr, "not a git repository"):
		default:
			if _, err := exec.LookPath("git"); !errors.Is(err, exec.ErrNotFound) {
				return scratchFailure("ScratchUnavailableError", "Threads without a project are not available on this environment.", nil)
			}
		}
		p.done = true
	}
	if p.repository != "" {
		msg := fmt.Sprintf("Threads without a project are off because the T3 home %s is inside the Git repository %s. If that repository was created by mistake, move %s/.git out of the way; otherwise point T3CODE_HOME (or --base-dir) at a folder outside it. Then restart T3 Code.", s.Base, p.repository, p.repository)
		return scratchFailure("ScratchUnavailableError", msg, nil)
	}
	return nil
}

func (s *Server) scratchRoot() (string, error) {
	if err := s.probeScratch(); err != nil {
		return "", err
	}
	root := filepath.Join(s.Base, "scratch")
	if real, err := filepath.EvalSymlinks(root); err == nil && real != root {
		if owner, _ := s.projectOwnerAt(real); owner != "" {
			return real, nil
		}
	}
	return root, nil
}

// A pruned scratch thread has no branch to restore. Only its project-owned leaf can be recreated.
func (s *Server) restoreScratchFolder(thread object) {
	folder := rawString(thread, "worktreePath")
	if thread["branch"] != nil || !filepath.IsAbs(folder) || filepath.Clean(folder) != folder {
		return
	}
	if _, err := os.Stat(folder); !errors.Is(err, os.ErrNotExist) {
		return
	}
	parent := filepath.Dir(folder)
	root := filepath.Join(s.Base, "scratch")
	if parent != root {
		if real, err := filepath.EvalSymlinks(root); err != nil || parent != real {
			return
		}
	}
	var projectRoot string
	if err := s.exportReaders.QueryRow("SELECT workspace_root FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", thread["projectId"]).Scan(&projectRoot); err != nil {
		return
	}
	if absolute, err := filepath.Abs(projectRoot); err == nil && parent == absolute {
		// The provider reports the missing workspace if best-effort recreation fails.
		_ = os.MkdirAll(folder, 0755)
	}
}

func mkdirCause(path string, err error) object {
	kind := "Unknown"
	switch {
	case errors.Is(err, os.ErrExist):
		kind = "AlreadyExists"
	case errors.Is(err, os.ErrNotExist):
		kind = "NotFound"
	case errors.Is(err, os.ErrPermission):
		kind = "PermissionDenied"
	case errors.Is(err, syscall.ENOTDIR):
		kind = "BadResource"
	}
	return namedCause("PlatformError", fmt.Sprintf("%s: FileSystem.makeDirectory (%s)", kind, path), fileCause(err, "mkdir", path))
}

const scratchFolderMsg = "Failed to create the folder for threads without a project."

func mkdirScratch(root string) error {
	err := os.MkdirAll(root, 0777)
	if err != nil {
		if f, e := os.Stat(root); e == nil && !f.IsDir() {
			err = syscall.EEXIST
		}
		return scratchFailure("ScratchFolderError", scratchFolderMsg, mkdirCause(root, err))
	}
	return nil
}

func scratchProjectError(err error) error {
	return scratchFailure("ScratchProjectError", "Failed to create the project for threads without a project.", projectErrorCause(err))
}

func (s *Server) ensureScratch() (object, error) {
	root, err := s.scratchRoot()
	if err != nil {
		return nil, err
	}
	if err = mkdirScratch(root); err != nil {
		return nil, err
	}
	id, created, err := s.bootstrapProject(root, "No project", "scratch-project:")
	if err != nil {
		return nil, scratchProjectError(err)
	}
	if !created {
		return object{"projectId": id}, nil
	}
	if _, err = s.mutate(object{"type": "project.update", "projectId": id, "commandId": "scratch-project-icon:" + id, "projectIcon": object{"kind": "lucide", "name": "message-square-dashed", "color": "gray"}}); err != nil {
		return nil, scratchProjectError(err)
	}
	return object{"projectId": id}, nil
}

var latinFolds = strings.NewReplacer("Ŀ", "L", "ŀ", "l", "ŉ", "n", "Đ", "D", "đ", "d", "Ð", "D", "ð", "d", "ß", "ss", "ẞ", "SS", "Ł", "L", "ł", "l", "Ø", "O", "ø", "o", "Æ", "AE", "æ", "ae", "Œ", "OE", "œ", "oe", "Þ", "TH", "þ", "th", "Ħ", "H", "ħ", "h", "ı", "i", "ĸ", "q", "Ŋ", "N", "ŋ", "n", "Ŧ", "T", "ŧ", "t")
var scratchWords = regexp.MustCompile("[a-z0-9]+")

func foldLatin(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 0x300 && r <= 0x36f {
			return -1
		}
		return r
	}, norm.NFKD.String(latinFolds.Replace(text)))
}

func scratchSlug(text string) string {
	words := strings.Join(scratchWords.FindAllString(strings.ToLower(foldLatin(text)), 5), "-")
	return strings.TrimRight(words[:min(len(words), 48)], "-")
}

func (s *Server) allocateScratch(root, id, text string) (string, error) {
	if err := mkdirScratch(root); err != nil {
		return "", err
	}
	date := time.Now().UTC().Format(time.DateOnly)
	if slug := scratchSlug(text); slug != "" {
		date += "-" + slug
	}
	id = strings.Join(scratchWords.FindAllString(strings.ToLower(id), -1), "")
	for attempt := 1; ; attempt++ {
		suffix := id
		if attempt == 1 && len(id) > 8 {
			suffix = id[len(id)-8:]
		}
		folder := filepath.Join(root, date)
		if suffix != "" {
			folder += "-" + suffix
		}
		if attempt > 2 {
			folder += "-" + uuid.NewString()[:8]
		}
		if err := os.Mkdir(folder, 0777); err == nil {
			return folder, nil
		} else if !errors.Is(err, os.ErrExist) {
			return "", scratchFailure("ScratchFolderError", scratchFolderMsg, mkdirCause(folder, err))
		}
		if err := s.ctx.Err(); err != nil {
			return "", err
		}
	}
}

func (s *Server) bootstrapProject(root, title, prefix string) (string, bool, error) {
	folder, err := normalizeDirectory(root, false)
	if err != nil {
		cause := workspaceRootCause(absDir(expandHome(root)), err)
		if cause == nil {
			return "", false, err
		}
		return "", false, mutationFailure("", namedCause("ProjectOperationError", "Project operation 'normalize-workspace' failed.", cause))
	}
	root = folder
	owner, err := s.projectOwnerAt(root)
	if err != nil {
		return "", false, err
	}
	if owner != "" {
		return owner, false, nil
	}
	id := uuid.NewString()
	if _, err = s.mutate(object{"type": "project.create", "projectId": id, "commandId": prefix + id, "workspaceRoot": root, "title": title}); err != nil {
		var f *rpcFailure
		if errors.As(err, &f) && rawString(asObject(f.value["cause"]), "name") == "ProjectConflictError" {
			if owner, e := s.projectOwnerAt(root); e == nil && owner != "" {
				return owner, false, nil
			}
		}
		return id, false, err
	}
	return id, true, nil
}
