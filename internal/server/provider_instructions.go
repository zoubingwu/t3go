package server

import (
	_ "embed"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

//go:embed browser_instructions.txt
var browserInstructions string

//go:embed orchestration_instructions.txt
var orchestrationInstructionText string

var orchestrationSections = strings.Split(strings.TrimSpace(orchestrationInstructionText), "\n\n---\n\n")

func (t *turn) codexAdditionalContext(params object, browser bool) codexContextEntries {
	application := func(text string) codexContextEntry {
		return codexContextEntry{Kind: "application", Value: strings.TrimSpace(text)}
	}
	context := codexContextEntries{
		"t3_code_runtime": application(harnessRuntimeInfo("Codex", rawString(params, "model"), rawString(params, "effort"))),
	}
	// Codex sorts keys and truncates each entry separately at 4,000 bytes.
	for i, section := range orchestrationSections {
		context[fmt.Sprintf("t3_code_orchestration_%02d", i+1)] = application(section)
	}
	if browser {
		context["t3_code_tools"] = application(browserInstructions)
	}
	if workspace := t.workspaceInstructions(); workspace != "" {
		context["t3_code_workspace"] = application(workspace)
	}
	return context
}

func (t *turn) instructionFolders() []scannedFolder {
	root, stored, found, _ := t.s.storedFolderProject(rawString(t.thread, "projectId"))
	if worktree := rawString(t.thread, "worktreePath"); worktree != "" {
		task, _ := t.s.findTask(worktree)
		if task == nil {
			return nil
		}
		folders := make([]scannedFolder, 0, len(task.Repositories))
		for _, repo := range task.Repositories {
			folders = append(folders, scannedFolder{Name: repo.Name, Path: repo.Checkout, Git: true})
		}
		if found {
			for _, v := range projectFolders(root, stored) {
				f := asObject(v)
				path := rawString(f, "path")
				if !inDirectory(task.Anchor, path) {
					continue
				}
				checkout := task.mapped(path)
				if slices.ContainsFunc(folders, func(folder scannedFolder) bool { return folder.Path == checkout || folder.Path == path }) {
					continue
				}
				cwd, real := realOrClean(worktree), realOrClean(checkout)
				if real != cwd && inDirectory(cwd, real) && folderState(checkout) == "git" {
					folders = append(folders, scannedFolder{Name: rawString(f, "name"), Path: checkout, Git: true})
				}
			}
		}
		return folders
	}
	var folders []scannedFolder
	if found {
		for _, v := range projectFolders(root, stored) {
			f := asObject(v)
			path := rawString(f, "path")
			if state := folderState(path); state != "missing" {
				folders = append(folders, scannedFolder{Name: rawString(f, "name"), Path: path, Git: state == "git"})
			}
		}
	}
	return folders
}

func (t *turn) workspaceInstructions() string {
	folders := t.instructionFolders()
	if len(folders) == 0 {
		return ""
	}
	lineBreaking := func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }
	path := func(text string) string {
		return strings.Map(func(r rune) rune {
			switch {
			case lineBreaking(r):
				return '?'
			case r == '<':
				return '‹'
			case r == '>':
				return '›'
			}
			return r
		}, text)
	}
	const tail = "</workspace_folders>"
	lines := []string{
		"<workspace_folders>",
		"This project spans several folders. Each Git repository has its own history and branches: run Git commands inside the repository you change, and commit each one separately.",
		"- Your working directory: " + path(t.cwd),
	}
	budget := 3600 - len(strings.Join(lines, "\n")) - len(tail) - 33
	for i, folder := range folders {
		name := strings.Map(func(r rune) rune {
			if lineBreaking(r) || strings.ContainsRune("<>`", r) {
				return ' '
			}
			return r
		}, folder.Name)
		label := []rune(strings.Join(strings.Fields(name), " "))
		if len(label) == 0 {
			label = []rune("folder")
		}
		if len(label) > 64 {
			label = append(label[:63], '…')
		}
		kind := "folder"
		if folder.Git {
			kind = "Git repository"
		}
		line := fmt.Sprintf("- %s (%s): %s", string(label), kind, path(folder.Path))
		budget -= len(line) + 1
		if budget < 0 {
			lines = append(lines, fmt.Sprintf("- Not listed: %d more", len(folders)-i))
			break
		}
		lines = append(lines, line)
	}
	return strings.Join(append(lines, tail), "\n")
}
