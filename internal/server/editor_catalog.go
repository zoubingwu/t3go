package server

import (
	"context"
	_ "embed"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

type editorDefinition struct {
	ID, Label, LaunchStyle string
	Commands, BaseArgs     []string
}

//go:embed editor_catalog.json
var editorCatalogData []byte
var editorCatalog []editorDefinition

func init() {
	if err := json.Unmarshal(editorCatalogData, &editorCatalog); err != nil {
		panic(err)
	}
}

type editorCache struct {
	sync.Mutex
	expires time.Time
	ids     []string
	reveal  string
}

var editorBundleVersion = regexp.MustCompile(`^[0-9][0-9.]*$`)
var editorInstallNames = map[string][]string{
	"vscode": {"Visual Studio Code"}, "vscode-insiders": {"Visual Studio Code - Insiders"},
	"antigravity": {"Antigravity IDE"}, "idea": {"IntelliJ IDEA", "IntelliJ IDEA CE", "IntelliJ IDEA Ultimate"},
	"pycharm": {"PyCharm", "PyCharm CE"}, "rider": {"Rider", "JetBrains Rider"},
}

func (e editorDefinition) installPaths() []string {
	names := editorInstallNames[e.ID]
	if names == nil {
		names = []string{e.Label}
	}
	home, _ := os.UserHomeDir()
	cmd := e.Commands[0]
	jetbrains := e.LaunchStyle == "line-column"
	var candidates []string
	switch runtime.GOOS {
	case "darwin":
		for _, root := range []string{filepath.Join(home, "Applications"), "/Applications"} {
			entries, _ := os.ReadDir(root)
			for _, name := range names {
				bundles := []string{name + ".app"}
				for _, entry := range entries {
					version, ok := strings.CutPrefix(entry.Name(), name+" ")
					if ok && strings.HasSuffix(version, ".app") && editorBundleVersion.MatchString(strings.TrimSuffix(version, ".app")) {
						bundles = append(bundles, entry.Name())
					}
				}
				for _, bundle := range bundles {
					base := filepath.Join(root, bundle, "Contents")
					switch {
					case jetbrains:
						candidates = append(candidates, filepath.Join(base, "MacOS", cmd))
					case e.ID == "zed":
						candidates = append(candidates, filepath.Join(base, "MacOS", "cli"))
					default:
						candidates = append(candidates, filepath.Join(base, "Resources/app/bin", cmd), filepath.Join(base, "Resources/app/bin/code"))
					}
				}
			}
		}
		if jetbrains {
			candidates = append(candidates, filepath.Join(home, "Library/Application Support/JetBrains/Toolbox/scripts", cmd))
		}
	case "linux":
		dirs := []string{filepath.Join(home, ".local/bin"), "/usr/local/bin", "/usr/bin", "/snap/bin"}
		if jetbrains {
			data := os.Getenv("XDG_DATA_HOME")
			if data == "" {
				data = filepath.Join(home, ".local/share")
			}
			dirs = append(dirs, filepath.Join(data, "JetBrains/Toolbox/scripts"))
		}
		for _, dir := range dirs {
			for _, name := range e.Commands {
				candidates = append(candidates, filepath.Join(dir, name))
			}
		}
	case "windows":
		if jetbrains && os.Getenv("LOCALAPPDATA") != "" {
			candidates = append(candidates, filepath.Join(os.Getenv("LOCALAPPDATA"), "JetBrains/Toolbox/scripts", cmd+".cmd"))
		}
		for _, root := range []string{os.Getenv("LOCALAPPDATA"), os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramW6432")} {
			if root == "" {
				continue
			}
			if root == os.Getenv("LOCALAPPDATA") {
				root = filepath.Join(root, "Programs")
			}
			if jetbrains {
				for _, prefix := range []string{root, filepath.Join(root, "JetBrains")} {
					entries, _ := os.ReadDir(prefix)
					for _, entry := range entries {
						if slices.ContainsFunc(names, func(n string) bool { return entry.Name() == n || strings.HasPrefix(entry.Name(), n+" ") }) {
							dir := filepath.Join(prefix, entry.Name(), "bin")
							candidates = append(candidates, filepath.Join(dir, cmd+"64.exe"), filepath.Join(dir, cmd+".exe"))
						}
					}
				}
			} else {
				name := e.Label
				if e.ID == "vscode" {
					name = "Microsoft VS Code"
				} else if e.ID == "vscode-insiders" {
					name = "Microsoft VS Code Insiders"
				}
				for _, sub := range []string{"resources/app/bin", "bin"} {
					dir := filepath.Join(root, name, sub)
					candidates = append(candidates, filepath.Join(dir, cmd+".cmd"), filepath.Join(dir, "code.cmd"))
				}
				if e.ID == "zed" {
					candidates = append(candidates, filepath.Join(root, name, "bin/zed.exe"), filepath.Join(root, name, "zed.exe"))
				}
			}
		}
	}
	return candidates
}

type editorCommand struct {
	path string
	args []string
}

func (e editorDefinition) resolve(ctx context.Context) (editorCommand, bool) {
	var candidates []string
	if e.ID == "zed" && runtime.GOOS == "darwin" {
		candidates = append(e.installPaths(), e.Commands...)
	} else {
		candidates = slices.Clone(e.Commands)
		if e.ID == "zed" && runtime.GOOS == "linux" {
			slices.Reverse(candidates)
		}
	}
	find := func(paths []string) (editorCommand, bool) {
		for _, candidate := range paths {
			path, err := exec.LookPath(candidate)
			if err != nil {
				continue
			}
			isZed := e.ID == "zed" && runtime.GOOS != "windows" && filepath.Base(candidate) == "zed"
			if isZed || e.ID == "cursor" && runtime.GOOS != "windows" {
				probe, cancel := context.WithTimeout(ctx, 2*time.Second)
				out, err := exec.CommandContext(probe, path, "--version").Output()
				slow := probe.Err() == context.DeadlineExceeded
				cancel()
				if isZed && !strings.HasPrefix(string(out), "Zed") || err != nil && !(e.ID == "cursor" && slow) {
					continue
				}
			}
			args := e.BaseArgs
			if e.ID == "kiro" && filepath.IsAbs(candidate) && runtime.GOOS != "linux" {
				args = nil
			}
			return editorCommand{path, args}, true
		}
		return editorCommand{}, false
	}
	if cmd, ok := find(candidates); ok {
		return cmd, true
	}
	if e.ID == "zed" && runtime.GOOS == "darwin" {
		return editorCommand{}, false
	}
	return find(e.installPaths())
}

func fileManager(ctx context.Context) (command, kind string) {
	switch runtime.GOOS {
	case "darwin":
		command, kind = "open", "finder"
	case "windows":
		command, kind = "explorer", "file-explorer"
	case "linux":
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return "", ""
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "xdg-mime", "query", "default", "inode/directory").Output()
		if err != nil || strings.TrimSpace(string(out)) == "" {
			return "", ""
		}
		command, kind = "xdg-open", "files"
	default:
		return "", ""
	}
	if _, err := exec.LookPath(command); err != nil {
		return "", ""
	}
	return command, kind
}

func (s *Server) availableEditors() ([]string, string) {
	cache := &s.editors
	cache.Lock()
	defer cache.Unlock()
	if time.Now().Before(cache.expires) {
		return cache.ids, cache.reveal
	}
	ids := make([]string, 0, len(editorCatalog))
	manager, kind := fileManager(s.ctx)
	for _, e := range editorCatalog {
		if e.ID == "file-manager" {
			if manager != "" {
				ids = append(ids, e.ID)
			}
		} else if _, ok := e.resolve(s.ctx); ok {
			ids = append(ids, e.ID)
		}
	}
	cache.expires, cache.ids, cache.reveal = time.Now().Add(time.Minute), ids, kind
	return ids, kind
}
