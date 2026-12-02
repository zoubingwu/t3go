package server

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

var editorPosition = regexp.MustCompile(`^(.+?):([0-9]+)(?::([0-9]+))?$`)
var editorNumericSegment = regexp.MustCompile(`:[0-9]+(:|$)`)

func editorArgs(style, target, root string, pos object) []string {
	path, line, column := target, "", ""
	if pos != nil {
		if pos["line"] != nil {
			line = fmt.Sprint(pos["line"])
		}
		if pos["column"] != nil {
			column = fmt.Sprint(pos["column"])
		}
	} else if m := editorPosition.FindStringSubmatch(target); m != nil {
		path, line, column = m[1], m[2], m[3]
	}
	loc := path
	if line != "" {
		loc += ":" + line
		if column != "" {
			loc += ":" + column
		}
	}
	switch style {
	case "goto":
		if info, err := os.Stat(target); err == nil && info.IsDir() {
			return []string{"--new-window", target}
		}
		if pos != nil && slices.ContainsFunc(strings.Split(target, ":"), func(s string) bool {
			_, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
			return strings.TrimSpace(s) == "" || err == nil
		}) {
			return []string{target}
		}
		if line != "" {
			return []string{"--goto", loc}
		}
	case "line-column":
		if line != "" {
			var args []string
			if root != "" {
				args = append(args, root)
			}
			args = append(args, "--line", line)
			if column != "" {
				n, _ := strconv.ParseInt(column, 10, 64)
				args = append(args, "--column", strconv.FormatInt(max(0, n-1), 10))
			}
			return append(args, path)
		}
	default:
		return []string{loc}
	}
	return []string{target}
}

func editorError(tag, id string, fields object) error {
	if fields == nil {
		fields = object{}
	}
	fields["_tag"], fields["editor"] = "ExternalLauncher"+tag+"Error", id
	return &rpcFailure{fields}
}

func (s *Server) launchEditor(ctx context.Context, input object) error {
	id, target := str(input, "editor"), expandHome(str(input, "cwd"))
	idx := slices.IndexFunc(editorCatalog, func(e editorDefinition) bool { return e.ID == id })
	if idx < 0 {
		return editorError("UnknownEditor", id, nil)
	}
	def := editorCatalog[idx]
	var command string
	var args []string
	wait := false
	if id == "file-manager" {
		command, _ = fileManager(ctx)
		if command == "" {
			return editorError("UnsupportedEditor", id, nil)
		}
		args = []string{target}
		if input["reveal"] == true {
			if _, err := os.Stat(target); os.IsNotExist(err) {
				return editorError("RevealTargetMissing", id, object{"target": target})
			}
			switch runtime.GOOS {
			case "darwin":
				args, wait = []string{"-R", target}, true
			case "linux":
				if revealLinuxFile(ctx, target) {
					return nil
				}
				args = []string{filepath.Dir(target)}
			case "windows":
				args = []string{"/select,", filepath.Clean(target)}
			}
		}
	} else {
		found, ok := def.resolve(ctx)
		if !ok {
			return editorError("CommandNotFound", id, object{"command": def.Commands[0]})
		}
		command = found.path
		pos := asObject(input["position"])
		if id == "zed" && pos["line"] != nil {
			loc := editorArgs("direct-path", target, "", pos)[0]
			if _, err := os.Stat(loc); err == nil || editorNumericSegment.MatchString(target) {
				pos = object{}
			}
		}
		args = append(slices.Clone(found.args), editorArgs(def.LaunchStyle, target, expandHome(str(input, "projectRoot")), pos)...)
	}
	cmd := exec.Command(command, args...)
	if wait {
		cmd = exec.CommandContext(ctx, command, args...)
	}
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.EqualFold(strings.SplitN(entry, "=", 2)[0], "ELECTRON_RUN_AS_NODE")
	})
	if err := prepareEditorProcess(cmd, id, wait); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return editorSpawnError(id, command, target, args, err)
	}
	if wait {
		if err := cmd.Wait(); err != nil {
			return editorSpawnError(id, command, target, args, err)
		}
	} else {
		go cmd.Wait()
	}
	return nil
}

func editorSpawnError(id, command, target string, args []string, err error) error {
	return editorError("EditorSpawn", id, object{"command": command, "target": target, "args": args, "cause": object{"name": "Error", "message": err.Error()}})
}

func revealLinuxFile(ctx context.Context, target string) bool {
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	u := url.URL{Scheme: "file", Path: absDir(target)}
	items := jsonValue([]string{u.String()})
	return exec.CommandContext(probe, "gdbus", "call", "--session", "--dest", "org.freedesktop.FileManager1", "--object-path", "/org/freedesktop/FileManager1", "--method", "org.freedesktop.FileManager1.ShowItems", items, "").Run() == nil
}
