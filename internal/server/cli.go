package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
)

type runtimeState struct {
	Port         int
	Host, Origin string
}

func ProjectCLI(ctx context.Context, args []string, version string) error {
	help := cliGroupHelp("project")
	cmd, err := parseCLIGroup(args, version, "t3go project", help, map[string]cliSubcommand{
		"add":    {argument: "path", flags: strings.Fields("--base-dir --title --track"), repeated: []string{"--track"}},
		"rename": {argument: "project", secondArgument: "title", flags: []string{"--base-dir"}},
		"remove": {argument: "project", flags: []string{"--base-dir", "--force"}, boolean: []string{"--force"}},
	})
	if err != nil || cmd == nil {
		return err
	}
	opts, err := authOptions(cmd, help, "")
	if err != nil {
		return err
	}
	var cfg Config
	if err = cfg.LoadManagedPolicy(); err != nil {
		return err
	}
	quiet := slices.Contains([]string{"warn", "warning", "error", "fatal", "none"}, cmd.level)
	s, err := openCLIAuth(ctx, opts.dir, cfg, cliMigrationLog(quiet, 29))
	if err != nil {
		return err
	}
	defer s.store.close()
	text, err := changeCLIState(ctx, s, standard, func() (string, error) {
		defer s.jobs.Wait()
		projects, err := projectRows(s.db, false)
		if err != nil {
			return "", err
		}
		return cmd.changeProject(projects, func(m object) error {
			_, err := s.mutate(m)
			if err != nil {
				cause := projectErrorCause(err)
				return authCLIError(rawString(cause, "name"), rawString(cause, "message"))
			}
			return nil
		})
	}, func(ctx context.Context, client cliControlClient) (string, error) {
		var snapshot struct{ Projects []object }
		if err := client.projectRequest(ctx, "/api/projects", nil, &snapshot); err != nil {
			return "", err
		}
		return cmd.changeProject(snapshot.Projects, func(m object) error {
			return client.projectRequest(ctx, "/api/projects/mutate", m, nil)
		})
	})
	if err != nil {
		return err
	}
	fmt.Println(text)
	return nil
}

func (c cliControlClient) projectRequest(ctx context.Context, path string, cmd object, result any) error {
	method := http.MethodGet
	if cmd != nil {
		method = http.MethodPost
	}
	res, err := c.request(ctx, method, path, cmd)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	decoder := json.NewDecoder(res.Body)
	if res.StatusCode != http.StatusOK {
		var failure struct{ Code, TraceID string }
		if decoder.Decode(&failure) == nil && failure.Code != "" && failure.TraceID != "" {
			return authCLIError("ProjectLiveServerDeclaredResponseError", fmt.Sprintf("Server request failed (%s, trace %s).", failure.Code, failure.TraceID))
		}
		return authCLIError("ProjectLiveServerUndeclaredStatusError", fmt.Sprintf("Server request failed with undeclared status %d.", res.StatusCode))
	}
	if result == nil {
		var project object
		result = &project
	}
	return decoder.Decode(result)
}

func (c *cliArgs) changeProject(projects []object, dispatch func(object) error) (string, error) {
	cmd := object{"commandId": uuid.NewString()}
	target := strings.Trim(c.target, jsWhitespace)
	root := absDir(expandHome(target))
	if c.sub == "add" {
		return c.addProject(projects, root, cmd, dispatch)
	}
	if target == "" {
		return "", authCLIError("ProjectIdentifierEmptyError", "Project identifier cannot be empty.")
	}
	i := slices.IndexFunc(projects, func(p object) bool { return p["id"] == target })
	if i < 0 {
		i = slices.IndexFunc(projects, func(p object) bool { return p["workspaceRoot"] == root })
	}
	if i < 0 {
		return "", authCLIError("ProjectNotFoundError", fmt.Sprintf("No active project found for '%s'.", target))
	}
	project := projects[i]
	id, old := rawString(project, "id"), rawString(project, "title")
	cmd["projectId"] = id
	if c.sub == "remove" {
		cmd["type"], cmd["force"] = "project.delete", c.enabled("--force")
		return fmt.Sprintf("Removed project %s (%s).", id, old), dispatch(cmd)
	}
	title := strings.Trim(c.second, jsWhitespace)
	if title == "" {
		return "", authCLIError("ProjectTitleEmptyError", "Project title cannot be empty.")
	}
	if old == title {
		return fmt.Sprintf("Project %s is already named %s.", id, title), nil
	}
	cmd["type"], cmd["title"] = "project.update", title
	return fmt.Sprintf("Renamed project %s to %s.", id, title), dispatch(cmd)
}

func (c *cliArgs) addProject(projects []object, root string, cmd object, dispatch func(object) error) (string, error) {
	if _, err := normalizeDirectory(root, false); err != nil {
		if cause := workspaceRootCause(root, err); cause != nil {
			return "", authCLIError(rawString(cause, "name"), rawString(cause, "message"))
		}
		return "", err
	}
	i := slices.IndexFunc(projects, func(p object) bool { return p["workspaceRoot"] == root })
	if i >= 0 && projects[i]["archivedAt"] == nil {
		return "", authCLIError("ProjectAlreadyExistsError", fmt.Sprintf("An active project already exists for '%s'.", root))
	}
	title := strings.Trim(filepath.Base(root), jsWhitespace)
	if title == "" || filepath.Dir(root) == root {
		title = "project"
	}
	if c.values["--title"] != nil {
		title = strings.Trim(c.first("--title"), jsWhitespace)
		if title == "" {
			return "", authCLIError("ProjectTitleEmptyError", "Project title cannot be empty.")
		}
		cmd["title"] = title
	}
	var previous []any
	if i >= 0 {
		previous = arrayField(projects[i], "trackedFolders")
	}
	folders, added := namedProjectFolders(previous, c.values["--track"])
	if len(folders) > trackedFolderLimit {
		return "", authCLIError("ProjectTooManyTrackedFoldersError", fmt.Sprintf("--track names %d folders, but a project tracks at most %d.", len(folders), trackedFolderLimit))
	}
	var text string
	if i >= 0 {
		project := projects[i]
		cmd["type"], cmd["projectId"], cmd["archived"] = "project.update", project["id"], false
		if c.values["--title"] == nil {
			title = rawString(project, "title")
		}
		text = fmt.Sprintf("Unarchived project %s (%s) at %s.", project["id"], title, root)
		if added > 0 {
			cmd["trackedFolders"] = folders
			text += fmt.Sprintf(" It now also covers %d more %s.", added, folderNoun(added))
		}
	} else {
		id := uuid.NewString()
		cmd["type"], cmd["projectId"], cmd["workspaceRoot"], cmd["title"] = "project.create", id, root, title
		text = fmt.Sprintf("Added project %s (%s) at %s.", id, title, root)
		folders = mergeProjectFolders(discoveredFolders(root), folders)
		if n := len(folders); n > 0 {
			cmd["trackedFolders"] = folders
			text += fmt.Sprintf(" It also covers %d other %s.", n, folderNoun(n))
		}
	}
	return text, dispatch(cmd)
}

func folderNoun(n int) string {
	if n == 1 {
		return "folder"
	}
	return "folders"
}

func namedProjectFolders(previous []any, paths []string) ([]any, int) {
	seen := map[string]bool{}
	var folders []any
	for _, v := range previous {
		f := asObject(v)
		if f["discovered"] != true {
			path := rawString(f, "path")
			seen[path] = true
			folders = append(folders, object{"path": path, "name": f["name"]})
		}
	}
	kept := len(folders)
	for _, v := range paths {
		path := absDir(expandHome(v))
		if seen[path] {
			continue
		}
		seen[path] = true
		name := strings.TrimLeft(filepath.Base(path), jsWhitespace)
		name = strings.Trim(utf16Prefix(name, 128), jsWhitespace)
		folders = append(folders, object{"path": path, "name": name})
	}
	return folders, len(folders) - kept
}
