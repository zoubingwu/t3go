package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

var reservedFolder = regexp.MustCompile("^(con|prn|aux|nul|com[1-9]|lpt[1-9])$")
var iconWords = regexp.MustCompile(`[\p{L}\p{N}]+`)
var iconXML = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;")
var iconColors = [...]string{"#dc2626", "#ea580c", "#d97706", "#16a34a", "#059669", "#0d9488", "#0891b2", "#0284c7", "#2563eb", "#4f46e5", "#7c3aed", "#9333ea", "#c026d3", "#db2777", "#e11d48"}
var missingGitIdentity = regexp.MustCompile("(?i)identity unknown|tell me who you are|no (name|email) was given")

func projectFolderName(name string) string {
	slug := strings.Join(scratchWords.FindAllString(strings.ToLower(foldLatin(name)), -1), "-")
	slug = strings.TrimRight(slug[:min(64, len(slug))], "-")
	if slug == "" {
		return "project"
	}
	if reservedFolder.MatchString(slug) {
		return slug + "-project"
	}
	return slug
}

func projectIconSVG(name string) string {
	initials := ""
	for _, word := range iconWords.FindAllString(name, 2) {
		r, _ := utf8.DecodeRuneInString(word)
		initials += string(r)
	}
	if initials == "" {
		r, _ := utf8.DecodeRuneInString(name)
		initials = string(r)
	} else {
		initials = cases.Upper(language.Und).String(initials)
	}
	var hash uint32
	for _, r := range name {
		hash = hash*31 + uint32(r)
	}
	size := 32
	if jsLength(initials) > 1 {
		size = 26
	}
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64">
  <rect width="64" height="64" rx="14" fill="%s"/>
  <text x="32" y="32" dy="0.35em" text-anchor="middle" font-family="ui-sans-serif, system-ui, -apple-system, sans-serif" font-size="%d" font-weight="600" fill="#ffffff">%s</text>
</svg>
`, iconColors[hash%uint32(len(iconColors))], size, iconXML.Replace(initials))
}

func namedFailure(name, msg string, cause any) error {
	detail := namedCause(name, msg, nil)
	detail["cause"] = cause
	return projectDispatchFailure(msg, detail)
}

func namedFolderError(cause any) error {
	return namedFailure("NamedProjectFolderError", "Failed to create the project folder.", cause)
}

func (s *Server) claimNamedFolder(name string) (string, error) {
	root := filepath.Join(s.Base, "projects")
	if err := os.MkdirAll(root, 0777); err != nil {
		if info, e := os.Stat(root); e == nil && !info.IsDir() {
			err = syscall.EEXIST
		}
		return "", namedFolderError(mkdirCause(root, err))
	}
	slug := projectFolderName(name)
	for i := 1; i <= 100; i++ {
		folder := filepath.Join(root, slug)
		if i > 1 {
			folder += "-" + strconv.Itoa(i)
		}
		if err := os.Mkdir(folder, 0777); err == nil {
			return folder, nil
		} else if !errors.Is(err, os.ErrExist) {
			return "", namedFolderError(mkdirCause(folder, err))
		}
	}
	return "", namedFolderError(fmt.Sprintf("Every folder name for %q is taken.", slug))
}

func projectGit(ctx context.Context, root, op string, timeout time.Duration, args ...string) (gitOutput, error) {
	r := gitExec(ctx, root, timeout, gitOptions{worktreeProcess: true, limit: 16 << 20}, args...)
	if err := ctx.Err(); err != nil {
		return r, err
	}
	if r.code == 0 {
		return r, nil
	}
	message := "Git command exited with a non-zero status."
	var nested object
	missing := false
	switch {
	case r.timedOut:
		message = "Git command timed out."
	case r.code < 0:
		message = "Failed to spawn Git process."
		if _, e := exec.LookPath("git"); errors.Is(e, exec.ErrNotFound) {
			missing = true
			parts := make([]string, len(args))
			for i, a := range args {
				parts[i] = a
				if strings.ContainsAny(a, "= ") {
					parts[i] = "'" + a + "'"
				}
			}
			command := "git " + strings.Join(parts, " ")
			nested = namedCause("PlatformError", "NotFound: ChildProcess.spawn ("+command+")", namedCause("Error", "spawn git ENOENT", nil))
		}
	}
	gitCause := namedCause("GitCommandError", fmt.Sprintf("Git command failed in ManagedProjectFolders.%s (%s): %s", op, root, message), nested)
	if missing {
		return r, namedFailure("NamedProjectFolderError", "Git isn't installed on this machine. Install Git to create a project.", gitCause)
	}
	return r, namedFolderError(gitCause)
}

func writeNamedFile(path, contents string) error {
	if err := os.WriteFile(path, []byte(contents), 0666); err != nil {
		return namedFolderError(reviewFileCause(err, "writeFile", path))
	}
	return nil
}

func scaffoldProject(ctx context.Context, root, name string) (string, error) {
	branch := strings.TrimSpace(gitRead(ctx, root, "config", "--get", "init.defaultBranch"))
	if branch == "" {
		branch = "main"
	}
	if _, err := projectGit(ctx, root, "init", 10*time.Second, "init", "--initial-branch="+branch); err != nil {
		return "", err
	}
	readme := "<img src=\"assets/icon.svg\" width=\"64\" height=\"64\" alt=\"\">\n\n# " + name + "\n\nCreated in [T3 Code](https://t3.codes).\n"
	if err := writeNamedFile(filepath.Join(root, "README.md"), readme); err != nil {
		return "", err
	}
	assets := filepath.Join(root, "assets")
	if err := os.Mkdir(assets, 0777); err != nil {
		return "", namedFolderError(mkdirCause(assets, err))
	}
	if err := writeNamedFile(filepath.Join(assets, "icon.svg"), projectIconSVG(name)); err != nil {
		return "", err
	}
	if _, err := projectGit(ctx, root, "add", 10*time.Second, "-c", "core.safecrlf=false", "add", "--force", "--", "README.md", "assets/icon.svg"); err != nil {
		return "", err
	}
	r, err := projectGit(ctx, root, "commit", 30*time.Second, "commit", "--message", "Initial commit")
	if err == nil {
		return "", nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if r.code < 0 || r.timedOut {
		var failure *rpcFailure
		if errors.As(err, &failure) {
			return rawString(asObject(asObject(failure.value["cause"])["cause"]), "message"), nil
		}
	}
	if missingGitIdentity.MatchString(r.stderr) {
		return "Git has no name or email on this machine. Set user.name and user.email, then commit.", nil
	}
	lines := strings.Split(strings.TrimSpace(r.stderr), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
		return last, nil
	}
	return "Git could not make the first commit.", nil
}

func (s *Server) discardUnownedFolder(root string, original os.FileInfo) {
	s.projectMu.Lock()
	defer s.projectMu.Unlock()
	owner, err := s.projectOwnerAt(root)
	if owner != "" || err != nil {
		return
	}
	if current, err := os.Lstat(root); err == nil && os.SameFile(original, current) {
		_ = os.RemoveAll(root)
	}
}

func (s *Server) createNamedProject(ctx context.Context, name string) (object, error) {
	root, err := s.claimNamedFolder(name)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, namedFolderError(reviewFileCause(err, "stat", root))
	}
	commitError, err := scaffoldProject(ctx, root, name)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		s.discardUnownedFolder(root, info)
		return nil, err
	}
	id := uuid.NewString()
	_, err = s.mutate(object{"type": "project.create", "projectId": id, "commandId": "named-project:" + id, "workspaceRoot": root, "title": name})
	if err != nil {
		s.discardUnownedFolder(root, info)
		return nil, namedFailure("NamedProjectCreateError", "Failed to create the project.", projectErrorCause(err))
	}
	result := object{"projectId": id, "workspaceRoot": root}
	if commitError != "" {
		result["commitError"] = commitError
	}
	return result, nil
}
