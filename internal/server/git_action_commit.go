package server

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed git_writer_prompts.json
var gitWriterJSON []byte

type gitWriterTemplate struct {
	Prompt string
	Schema json.RawMessage
}

var gitWriterTemplates = func() map[string]gitWriterTemplate {
	var templates map[string]gitWriterTemplate
	if err := json.Unmarshal(gitWriterJSON, &templates); err != nil {
		panic(err)
	}
	return templates
}()

func (a *gitAction) generate(ctx context.Context, shape, op string, fields ...string) (object, error) {
	settings, err := a.s.runtimeSettings()
	if err != nil {
		return nil, err
	}
	project := a.projectID(ctx)
	overrides := asObject(asObject(settings[projectOverrides])[project])
	model := asObject(settings["textGenerationModelSelection"])
	writer := asObject(settings["sourceControlWriterModelSelection"])
	if v, ok := overrides["textGenerationModelSelection"]; ok {
		model = asObject(v)
	}
	if v, ok := overrides["sourceControlWriterModelSelection"]; ok {
		writer = asObject(v)
	}
	if writer != nil {
		model = writer
	}
	t := gitWriterTemplates[shape]
	if !projectProviderEnabled(settings, project, str(model, "instanceId")) {
		err = errors.New("The selected provider is disabled for this project.")
	} else {
		var output object
		output, err = a.s.generateStructuredText(ctx, a.cwd, a.cwd, strings.NewReplacer(fields...).Replace(t.Prompt), shape, t.Schema, model, settings)
		if err == nil {
			return output, nil
		}
	}
	return nil, &rpcFailure{object{"_tag": "TextGenerationError", "operation": op, "detail": err.Error()}}
}

func (a *gitAction) commitContext(ctx context.Context, paths []string) (string, string, error) {
	dir, err := os.MkdirTemp("", "t3go-git-index-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(dir)
	idx := reviewIndex{path: filepath.Join(dir, "index")}
	opts := idx.options(1 << 20)
	read := func(op string, args ...string) (string, error) {
		o := gitExec(ctx, a.cwd, 30*time.Second, opts, args...)
		if o.code != 0 {
			return "", o.failure("GitVcsDriver.prepareCommitContext."+op, a.cwd, "Git command exited with a non-zero status.", len(args))
		}
		return strings.TrimSpace(o.stdout), nil
	}
	tree := "HEAD"
	if gitRead(ctx, a.cwd, "rev-parse", "--verify", "--quiet", "HEAD") == "" {
		tree = "--empty"
	}
	if _, err = read("readTree", "read-tree", tree); err != nil {
		return "", "", err
	}
	add := []string{"add", "-A"}
	if len(paths) > 0 {
		add = append(append(add, "--"), paths...)
	}
	if _, err = read("stage", add...); err != nil {
		return "", "", err
	}
	diff := []string{"-c", "diff.relative=false", "diff", "--cached", "--no-ext-diff", "--no-textconv"}
	summary, err := read("stagedSummary", append(slices.Clone(diff), "--name-status")...)
	if err != nil || summary == "" {
		return summary, "", err
	}
	if str(a.input, "commitMessage") != "" {
		return summary, "", nil
	}
	patch, err := read("stagedPatch", append(diff, "--no-color", "--minimal")...)
	return summary, patch, err
}

var branchInvalid = regexp.MustCompile("[^a-z0-9/_-]+")
var branchDashes = regexp.MustCompile("-+")
var branchSlashes = regexp.MustCompile("/+")

func (a *gitAction) createFeature(ctx context.Context, preferred string) error {
	name := strings.ToLower(foldLatin(preferred))
	name = strings.NewReplacer("'", "", "`", "", "\"", "").Replace(name)
	name = branchSlashes.ReplaceAllString(branchDashes.ReplaceAllString(branchInvalid.ReplaceAllString(name, "-"), "-"), "/")
	name = strings.Trim(utf16Prefix(strings.Trim(name, "./_-"), 64), "./_-")
	if !strings.Contains(name, "/") {
		name = "feature/" + cmp.Or(name, "update")
	}
	refs := strings.Split(strings.ToLower(gitRead(ctx, a.cwd, "for-each-ref", "--format=%(refname:strip=2)", "refs/heads")), "\n")
	var prefix string
	parts := strings.Split(name, "/")
	for i, part := range parts {
		base := prefix + part
		name = base
		for n := 2; slices.Contains(refs, name) || (i == len(parts)-1 && slices.ContainsFunc(refs, func(r string) bool { return strings.HasPrefix(r, name+"/") })); n++ {
			name = base + "-" + strconv.Itoa(n)
		}
		prefix = name + "/"
	}
	args := []string{"checkout", "-b", name}
	if o := gitRun(ctx, a.cwd, 0, args...); o.code != 0 {
		return o.failure("GitVcsDriver.switchRef", a.cwd, "Git command exited with a non-zero status.", len(args))
	}
	a.branch = name
	return nil
}

func (a *gitAction) commitChanges(ctx context.Context, feature bool, result object) error {
	var paths []string
	for _, value := range arrayField(a.input, "filePaths") {
		paths = append(paths, ":(top,literal)"+value.(string))
	}
	msg := str(a.input, "commitMessage")
	subject, body, _ := strings.Cut(strings.ReplaceAll(msg, "\r\n", "\n"), "\n")
	subject, body = strings.TrimSpace(subject), strings.TrimSpace(body)
	if feature {
		a.start("branch", "Preparing feature branch...")
	} else if msg == "" {
		a.start("commit", "Generating commit message...")
	} else {
		a.start("commit", "Committing...")
	}
	unmerged := gitRead(ctx, a.cwd, "diff", "--name-only", "--diff-filter=U")
	if unmerged != "" {
		return a.managerError("runCommitStep", "Cannot commit with unresolved merge conflicts in "+strings.ReplaceAll(unmerged, "\n", ", ")+". Resolve them, then commit.")
	}
	summary, patch, err := a.commitContext(ctx, paths)
	if err != nil {
		return err
	}
	merging := gitRead(ctx, a.cwd, "rev-parse", "--verify", "--quiet", "MERGE_HEAD") != ""
	if summary == "" && !merging {
		if feature {
			return a.managerError("runFeatureBranchStep", "Cannot create a feature branch because there are no changes to commit.")
		}
		result["commit"] = object{"status": "skipped_no_changes"}
		return nil
	}
	branch := subject
	if msg == "" {
		shape := "GitCommitText"
		if feature {
			shape = "GitBranchCommitText"
		}
		content, err := a.generate(ctx, shape, "generateCommitMessage", "{{branch}}", cmp.Or(a.branch, "(detached)"), "{{summary}}", guidePromptSection(summary, 6000), "{{patch}}", guidePromptSection(patch, 40000))
		if err != nil {
			return err
		}
		subject, _, _ = strings.Cut(str(content, "subject"), "\n")
		subject = cmp.Or(strings.TrimSpace(utf16Prefix(strings.TrimRight(subject, "."), 72)), "Update project files")
		body = str(content, "body")
		branch = cmp.Or(str(content, "branch"), subject)
	}
	if feature {
		if err := a.createFeature(ctx, branch); err != nil {
			return err
		}
		result["branch"] = object{"status": "created", "name": a.branch}
	}
	if feature || msg == "" {
		a.start("commit", "Committing...")
	}
	add := []string{"add", "-A"}
	if len(paths) > 0 {
		sequence := gitRead(ctx, a.cwd, "rev-parse", "--path-format=absolute", "--git-path", "sequencer")
		if _, err := os.Stat(sequence); err == nil {
			return a.managerError("runCommitStep", "Cannot commit selected files during an in-progress Git operation.")
		}
		if merging {
			return a.managerError("runCommitStep", "Cannot commit selected files during a merge.")
		}
		for _, ref := range []string{"CHERRY_PICK_HEAD", "REVERT_HEAD"} {
			if gitRead(ctx, a.cwd, "rev-parse", "--verify", "--quiet", ref) != "" {
				return a.managerError("runCommitStep", "Cannot commit selected files during an in-progress Git operation.")
			}
		}
		if o := gitRun(ctx, a.cwd, 0, "reset", "--quiet"); o.code != 0 {
			return o.failure("GitVcsDriver.commit.reset", a.cwd, "Git command exited with a non-zero status.", 2)
		}
		add = append(append(add, "--"), paths...)
	}
	if o := gitRun(ctx, a.cwd, 0, add...); o.code != 0 {
		return o.failure("GitVcsDriver.commit.add", a.cwd, "Git command exited with a non-zero status.", len(add))
	}
	args := []string{"commit", "-m", subject}
	if body != "" {
		args = append(args, "-m", body)
	}
	output := func(stream string) func(string) {
		return func(line string) {
			if text := strings.TrimSpace(line); text != "" {
				a.emit(object{"kind": "hook_output", "hookName": nil, "stream": stream, "text": strings.TrimRight(utf16Prefix(text, 500), jsWhitespace)})
			}
		}
	}
	o := gitExec(ctx, a.cwd, 2*time.Minute, gitOptions{limit: 1 << 20, worktreeProcess: true, stdoutLine: output("stdout"), stderrLine: output("stderr")}, args...)
	if o.code != 0 {
		return o.failure("GitVcsDriver.commit.commit", a.cwd, "Git command exited with a non-zero status.", len(args))
	}
	result["commit"] = object{"status": "created", "subject": subject, "commitSha": gitRead(ctx, a.cwd, "rev-parse", "HEAD")}
	return nil
}
